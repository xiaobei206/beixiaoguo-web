package imageproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxImageBytes            = 8 << 20
	defaultImageRAMBytes     = int64(224 << 20)
	defaultImageRAMIdle      = 7 * 24 * time.Hour
	entryLifetime            = 45 * 24 * time.Hour
	failedImageCacheTTL       = 60 * time.Second
	defaultDiskCacheBytes    = int64(4 << 30)
	imageFetchConcurrency    = 8
	imagePrefetchConcurrency  = 4
	imageFetchQueueCapacity   = 64
	ramPruneInterval          = 30 * time.Second
	entryPruneInterval        = 5 * time.Minute
)

type Proxy struct {
	client      *http.Client
	logger      *log.Logger
	validate    func(*url.URL) error
	disk        *diskCache
	fetchSlots  chan struct{}
	prefetchSlots chan struct{}
	heicConverter func(context.Context, []byte) ([]byte, error)
	fetchQueue  chan struct{}
	mu          sync.Mutex
	cacheWriteMu sync.RWMutex
	cacheGeneration uint64
	byToken     map[string]*entry
	bySource    map[string]string
	cacheBytes     int64
	ramLimitBytes int64
	ramIdle        time.Duration
	lastRAMPrune   time.Time
	lastEntryPrune time.Time

	diagMu       sync.Mutex
	debugEnabled bool
	diagnostics  []ImageDiagnostic
}

type entry struct {
	token string
	sourceKey string
	sourceURL string
	expiresAt time.Time
	fetchMu sync.Mutex
	body []byte
	contentType string
	etag string
	cachedAt time.Time
	lastUsed time.Time
	failedUntil time.Time
	failedErr error
}

func New(loggers ...*log.Logger) *Proxy {
	logger := log.Default()
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	}

	diskDir := strings.TrimSpace(os.Getenv("BEIXIAOGUO_IMAGE_CACHE_DIR"))
	disk, diskErr := newDiskCache(diskDir, defaultDiskCacheBytes)
	if diskErr != nil {
		logger.Printf("image disk cache disabled error_type=%T", diskErr)
		disk = nil
	} else if disk != nil {
		diskBytes, diskEntries := disk.stats()
		logger.Printf("image disk cache ready bytes=%d entries=%d max_bytes=%d", diskBytes, diskEntries, defaultDiskCacheBytes)
	}

	transport := &http.Transport{
		Proxy:                 nil,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		MaxConnsPerHost:       8,
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: safeDialContext(&net.Dialer{
			Timeout:   8 * time.Second,
			KeepAlive: 30 * time.Second,
		}),
	}
	p := &Proxy{
		logger:     logger,
		validate:   validateURL,
		disk:       disk,
		fetchSlots:    make(chan struct{}, imageFetchConcurrency),
		prefetchSlots: make(chan struct{}, imagePrefetchConcurrency),
		heicConverter: convertHEICToJPEG,
		fetchQueue: make(chan struct{}, imageFetchQueueCapacity),
		byToken:    make(map[string]*entry),
		ramLimitBytes: defaultImageRAMBytes,
		ramIdle: defaultImageRAMIdle,
		bySource:  make(map[string]string),
	}
	p.client = &http.Client{
		Transport: transport,
		Timeout:   25 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many image CDN redirects")
			}
			if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("image CDN redirect attempted HTTPS downgrade")
			}
			if err := p.validate(req.URL); err != nil {
				return fmt.Errorf("unsafe image CDN redirect: %w", err)
			}
			return nil
		},
	}
	return p
}

type ImageDiagnostic struct {
	At          time.Time `json:"at"`
	Method      string    `json:"method"`
	Path        string    `json:"path"`
	Status      int       `json:"status"`
	Stage       string    `json:"stage"`
	SourceHost  string    `json:"source_host,omitempty"`
	PathHint    string    `json:"path_hint,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	Bytes       int       `json:"bytes"`
	DurationMS  int64     `json:"duration_ms"`
	Error       string    `json:"error,omitempty"`
	Detail      string    `json:"detail,omitempty"`
}

const imageDiagnosticCapacity = 300

type imageDiagnosticResponseWriter struct {
	http.ResponseWriter
	status int
	bytes int
	wrote bool
}

func (w *imageDiagnosticResponseWriter) WriteHeader(status int) {
	if w.wrote { return }
	w.status = status
	w.wrote = true
	w.ResponseWriter.WriteHeader(status)
}
func (w *imageDiagnosticResponseWriter) Write(data []byte) (int, error) {
	if !w.wrote { w.WriteHeader(http.StatusOK) }
	n, err := w.ResponseWriter.Write(data)
	w.bytes += n
	return n, err
}
func (p *Proxy) SetDebugEnabled(enabled bool) {
	p.diagMu.Lock()
	p.debugEnabled = enabled
	if !enabled { p.diagnostics = nil }
	p.diagMu.Unlock()
}
func (p *Proxy) recordDiagnostic(item ImageDiagnostic) {
	p.diagMu.Lock()
	defer p.diagMu.Unlock()
	if !p.debugEnabled { return }
	if item.At.IsZero() { item.At = time.Now() }
	if len(p.diagnostics) >= imageDiagnosticCapacity {
		copy(p.diagnostics, p.diagnostics[1:])
		p.diagnostics[len(p.diagnostics)-1] = item
		return
	}
	p.diagnostics = append(p.diagnostics, item)
}
func (p *Proxy) RecentDiagnostics(limit int) []ImageDiagnostic {
	p.diagMu.Lock()
	defer p.diagMu.Unlock()
	if limit <= 0 || limit > len(p.diagnostics) { limit = len(p.diagnostics) }
	start := len(p.diagnostics) - limit
	out := append([]ImageDiagnostic(nil), p.diagnostics[start:]...)
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return out
}
func (p *Proxy) ClearDiagnostics() {
	p.diagMu.Lock()
	p.diagnostics = nil
	p.diagMu.Unlock()
}

func (p *Proxy) Register(raw string) string {
	u,err:=url.Parse(strings.TrimSpace(raw))
	if err!=nil {
		p.logger.Printf("image source rejected reason=url_parse_error")
		return ""
	}
	if validationErr:=p.validate(u);validationErr!=nil {
		p.logger.Printf("image source rejected host=%q reason=%v",u.Hostname(),validationErr)
		return ""
	}
	canonical:=strings.ToLower(u.Scheme)+"://"+strings.ToLower(u.Host)+u.EscapedPath()
	if canonical=="" {return ""}
	sum:=sha256.Sum256([]byte(canonical))
	sourceKey:=hex.EncodeToString(sum[:])

	p.mu.Lock()
	defer p.mu.Unlock()
	now:=time.Now()
	p.pruneLocked(now)
	p.pruneRAMLocked(now, false)
	if token:=p.bySource[sourceKey]; token!="" {
		if old:=p.byToken[token]; old!=nil {
			if old.sourceURL != raw {
				old.failedUntil = time.Time{}
				old.failedErr = nil
			}
			old.sourceURL=raw
			old.expiresAt=now.Add(entryLifetime)
			old.lastUsed=now
			return "/api/v1/images/"+token
		}
	}
	// The token is derived from the canonical source key so persisted cover URLs
	// remain stable across N1 restarts. The query string is intentionally excluded
	// from the source key because CDN signatures can rotate.
	token:=sourceKey[:32]
	p.byToken[token]=&entry{token:token,sourceKey:sourceKey,sourceURL:raw,expiresAt:now.Add(entryLifetime),lastUsed:now}
	p.bySource[sourceKey]=token
	return "/api/v1/images/"+token
}

func (p *Proxy) RewriteJSON(raw []byte) ([]byte,error) {
	rewritten,err:=rewriteJSON(raw,p)
	if err!=nil {return nil,err}
	return rewritten,nil
}

// rewriteJSON walks raw JSON values so rewriting an image URL never converts
// large integer fields through float64 and never changes their exact value.
func rewriteJSON(raw json.RawMessage,p *Proxy) (json.RawMessage,error) {
	trimmed:=bytes.TrimSpace(raw)
	if len(trimmed)==0 {return nil,fmt.Errorf("empty JSON value")}
	switch trimmed[0] {
	case '{':
		var object map[string]json.RawMessage
		if err:=json.Unmarshal(trimmed,&object);err!=nil {return nil,err}
		for key,value:=range object {
			if isImageField(key) {
				var source string
				if err:=json.Unmarshal(value,&source);err==nil && strings.TrimSpace(source)!="" {
					if local:=p.Register(source);local!="" {
						encoded,_:=json.Marshal(local)
						object[key]=encoded
						continue
					}
				}
			}
			rewritten,err:=rewriteJSON(value,p)
			if err!=nil {return nil,err}
			object[key]=rewritten
		}
		return json.Marshal(object)
	case '[':
		var items []json.RawMessage
		if err:=json.Unmarshal(trimmed,&items);err!=nil {return nil,err}
		for index,value:=range items {
			rewritten,err:=rewriteJSON(value,p)
			if err!=nil {return nil,err}
			items[index]=rewritten
		}
		return json.Marshal(items)
	default:
		return append(json.RawMessage(nil),trimmed...),nil
	}
}

func isImageField(key string) bool {
	switch strings.ToLower(strings.ReplaceAll(key,"-","_")) {
	case "cover_url","avatar_url","image_url","poster_url","banner_url","thumb_url","thumbnail_url","background_url","head_url","picture_url":
		return true
	default:
		return false
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	capture := &imageDiagnosticResponseWriter{ResponseWriter:w, status:http.StatusOK}
	w = capture
	stage, sourceHost, pathHint, errorCode, errorDetail := "token-lookup", "", "", "", ""
	defer func() {
		p.recordDiagnostic(ImageDiagnostic{
			At: time.Now(), Method:r.Method, Path:"/api/v1/images/:token",
			Status:capture.status, Stage:stage, SourceHost:sourceHost, PathHint:pathHint,
			ContentType:capture.Header().Get("Content-Type"), Bytes:capture.bytes,
			DurationMS:time.Since(started).Milliseconds(), Error:errorCode, Detail:errorDetail,
		})
	}()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		stage, errorCode = "method-rejected", "METHOD_NOT_ALLOWED"
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := r.PathValue("token")
	p.mu.Lock()
	p.pruneRAMLocked(time.Now(), false)
	item := p.byToken[token]
	if item != nil && time.Now().After(item.expiresAt) {
		p.removeLocked(token)
		item = nil
	}
	if item == nil {
		p.mu.Unlock()
		stage = "disk-token-recovery"
		if p.disk != nil {
			if cached, contentType, ok := p.disk.loadByPrefix(token); ok {
				etag := p.cacheDiskRecovered(token, cached, contentType)
				writeImageResponse(w, r, cached, contentType, etag)
				return
			}
		}
		stage, errorCode = "token-not-found", "TOKEN_NOT_FOUND"
		w.Header().Set("X-BXG-Image-Error", errorCode)
		http.NotFound(w, r)
		return
	}
	item.lastUsed = time.Now()
	body, contentType, etag := item.body, item.contentType, item.etag
	fresh := len(body) > 0 && isBrowserDecodableImageData(body, contentType)
	if len(body) > 0 && !fresh {
		// Older versions may have left a browser-incompatible HEIC body in RAM.
		// Never use it as either a fresh hit or a stale fallback.
		body, contentType, etag = nil, "", ""
	}
	source := item.sourceURL
	if parsed, err := url.Parse(source); err == nil {
		sourceHost = parsed.Hostname()
		pathHint = summarizePathHint(source)
	}
	p.mu.Unlock()
	if !fresh && source == "" && p.disk != nil {
		if cached, recoveredType, ok := p.disk.loadByPrefix(token); ok {
			etag := p.cacheDiskRecovered(token, cached, recoveredType)
			writeImageResponse(w, r, cached, recoveredType, etag)
			return
		}
	}
	if fresh {
		stage = "ram-hit"
	} else {
		stage = "cache-miss"
		staleBody, staleType, staleETag := body, contentType, etag
		fetchedBody, fetchedType, fetchedETag, err := p.fetch(r.Context(), item, source)
		if err != nil {
			if len(staleBody) > 0 {
				stage = "stale-cache"
				body, contentType, etag = staleBody, staleType, staleETag
			} else {
				status := http.StatusBadGateway
				if errors.Is(err, errImageQueueFull) {
					status = http.StatusServiceUnavailable
					errorCode = "QUEUE_FULL"
					w.Header().Set("Retry-After", "2")
				} else if strings.Contains(strings.ToLower(err.Error()), "browser-compatible") {
					errorCode = "UNSUPPORTED_FORMAT"
				} else { errorCode = "UPSTREAM_ERROR" }
				stage = "fetch-failed"
				errorDetail = sanitizeImageError(err)
				w.Header().Set("X-BXG-Image-Error", errorCode)
				p.logger.Printf("image proxy failed source_host=%q error_code=%q error_type=%T", sourceHost, errorCode, err)
				http.Error(w, "cover image temporarily unavailable", status)
				return
			}
		} else {
			stage = "fetch-success"
			body, contentType, etag = fetchedBody, fetchedType, fetchedETag
		}
	}
	writeImageResponse(w, r, body, contentType, etag)
}

// sanitizeImageError keeps useful converter/upstream details but never includes a signed URL.
func sanitizeImageError(err error) string {
	if err == nil {
		return ""
	}
	detail := strings.Join(strings.Fields(err.Error()), " ")
	for _, scheme := range []string{"https://", "http://"} {
		for {
			lower := strings.ToLower(detail)
			start := strings.Index(lower, scheme)
			if start < 0 {
				break
			}
			end := start
			for end < len(detail) && !strings.ContainsRune(" \t\r\n\\\"'<>", rune(detail[end])) {
				end++
			}
			if end <= start {
				break
			}
			detail = detail[:start] + "[upstream-url-redacted]" + detail[end:]
		}
	}
	if len(detail) > 220 {
		detail = detail[:220] + "…"
	}
	return detail
}

func writeImageResponse(w http.ResponseWriter, r *http.Request, body []byte, contentType, etag string) {
	if etag == "" {
		sum := sha256.Sum256(body)
		etag = "\"" + hex.EncodeToString(sum[:]) + "\""
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=604800, stale-while-revalidate=2592000, stale-if-error=2592000")
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Accept")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}


// officialJPEGVariantForHost returns a browser-compatible JPEG rendition from
// a known Red Fruit image CDN. When forceAnyExt is true it is only called after
// the original response has independently been identified as HEIC/HEIF.
func officialJPEGVariantForHost(raw, targetHost string, forceAnyExt bool) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	knownCDN := host == "fqnovelpic.com" ||
		strings.HasSuffix(host, ".fqnovelpic.com") ||
		host == "byteimg.com" ||
		strings.HasSuffix(host, ".byteimg.com")
	targetHost = strings.ToLower(strings.TrimSpace(targetHost))
	if !knownCDN || !strings.HasPrefix(u.Path, "/novel-pic/") ||
		(targetHost != "p3-novel.byteimg.com" && targetHost != "p6-novel.byteimg.com" && targetHost != "p9-novel.byteimg.com") {
		return "", false
	}
	lowerPath := strings.ToLower(u.Path)
	if !forceAnyExt && (!strings.Contains(u.Path, "~") ||
		(!strings.HasSuffix(lowerPath, ".heic") && !strings.HasSuffix(lowerPath, ".heif"))) {
		return "", false
	}

	// CDN image renditions use a transformation suffix on the canonical
	// object path. Do not forward the source signature/query to another host.
	basePath := strings.SplitN(u.Path, "~", 2)[0]
	u.Scheme = "https"
	u.Host = targetHost
	u.Path = basePath + "~tplv-shrink:640:0.image"
	u.RawPath = ""
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String(), true
}

func officialJPEGVariant(raw string) (string, bool) {
	return officialJPEGVariantForHost(raw, "p3-novel.byteimg.com", false)
}

func browserImageVariantCandidates(raw string) []string {
	candidates := make([]string, 0, 4)
	appendUnique := func(candidate string) {
		for _, existing := range candidates {
			if existing == candidate {
				return
			}
		}
		candidates = append(candidates, candidate)
	}
	if official, ok := officialJPEGVariant(raw); ok {
		appendUnique(official)
	}

	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return candidates
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	knownCDN := host == "fqnovelpic.com" || strings.HasSuffix(host, ".fqnovelpic.com") ||
		host == "byteimg.com" || strings.HasSuffix(host, ".byteimg.com") ||
		host == "douyinpic.com" || strings.HasSuffix(host, ".douyinpic.com") ||
		host == "pstatp.com" || strings.HasSuffix(host, ".pstatp.com")
	if !knownCDN {
		return candidates
	}
	lowerPath := strings.ToLower(u.Path)
	extIndex := strings.LastIndex(u.Path, ".")
	if extIndex < 0 {
		return candidates
	}
	ext := lowerPath[extIndex:]
	if ext != ".heic" && ext != ".heif" && ext != ".avif" {
		return candidates
	}
	// Keep the original signed query for CDNs that authorize each rendition URL.
	for _, replacement := range []string{".jpeg", ".jpg", ".webp"} {
		clone := *u
		clone.Path = u.Path[:extIndex] + replacement
		clone.RawPath = ""
		appendUnique(clone.String())
	}
	return candidates
}

func isBrowserDecodableImage(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err == nil {
		contentType = mediaType
	}
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	if !strings.HasPrefix(contentType, "image/") {
		return false
	}
	return contentType != "image/heic" && contentType != "image/heif" &&
		contentType != "image/heic-sequence" && contentType != "image/heif-sequence" &&
		contentType != "image/avif" && contentType != "image/avif-sequence"
}

// isBrowserDecodableImageData validates both the declared MIME type and the
// file signature. This is important for old caches whose MIME may be missing or
// mislabeled even when their body is still HEIC/HEIF.
func isBrowserDecodableImageData(body []byte, contentType string) bool {
	if len(body) == 0 || !isBrowserDecodableImage(contentType) {
		return false
	}
	switch sniffImageMIME(body) {
	case "image/heic", "image/heif", "image/heic-sequence", "image/heif-sequence",
		"image/avif", "image/avif-sequence":
		return false
	default:
		return true
	}
}



// isHEICImage determines whether the upstream body is HEIC/HEIF even when its
// URL suffix or declared Content-Type does not identify the format.
func isHEICImage(body []byte, contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err == nil {
		contentType = mediaType
	}
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	if contentType == "image/heic" || contentType == "image/heif" ||
		contentType == "image/heic-sequence" || contentType == "image/heif-sequence" {
		return true
	}
	switch sniffImageMIME(body) {
	case "image/heic", "image/heif", "image/heic-sequence", "image/heif-sequence":
		return true
	default:
		return false
	}
}

// summarizePathHint retains only a broad path shape for troubleshooting. It
// deliberately excludes object names, nested identifiers, and query signatures.
func summarizePathHint(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Path == "" {
		return ""
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" {
		return ""
	}
	first := strings.SplitN(trimmed, "/", 2)[0]
	if first == "" {
		first = "root"
	}
	ext := ""
	base := strings.ToLower(u.Path)
	if dot := strings.LastIndex(base, "."); dot >= 0 && len(base)-dot <= 8 {
		ext = base[dot:]
	}
	if strings.Contains(u.Path, "~") {
		return "/" + first + "/*~*" + ext
	}
	return "/" + first + "/*" + ext
}

var heicConvertSlots = make(chan struct{}, 2)

type boundedImageBuffer struct {
	buffer   bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedImageBuffer) Write(data []byte) (int, error) {
	available := b.limit - b.buffer.Len()
	if available <= 0 {
		b.overflow = b.overflow || len(data) > 0
		return len(data), nil
	}
	if len(data) > available {
		_, _ = b.buffer.Write(data[:available])
		b.overflow = true
		return len(data), nil
	}
	_, err := b.buffer.Write(data)
	return len(data), err
}

func resolveHEICExecutable(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return ""
	}
	path, err := exec.LookPath(candidate)
	if err != nil {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return ""
	}
	return path
}

func heicToolName(path string) string {
	switch strings.ToLower(filepath.Base(path)) {
	case "heif-convert":
		return "heif-convert"
	case "ffmpeg":
		return "ffmpeg"
	case "magick":
		return "magick"
	case "convert":
		return "convert"
	default:
		return ""
	}
}

func availableHEICConverters() []HEICConverterInfo {
	result := make([]HEICConverterInfo, 0, 8)
	seen := make(map[string]struct{})
	appendCandidate := func(candidate, toolHint string) {
		path := resolveHEICExecutable(candidate)
		if path == "" {
			return
		}
		tool := strings.ToLower(strings.TrimSpace(toolHint))
		if tool == "" {
			tool = heicToolName(path)
		}
		switch tool {
		case "heif-convert", "ffmpeg", "magick", "convert":
		default:
			return
		}
		if _, exists := seen[path]; exists {
			return
		}
		seen[path] = struct{}{}
		result = append(result, HEICConverterInfo{Available: true, Tool: tool, Path: path})
	}
	if custom := strings.TrimSpace(os.Getenv("BEIXIAOGUO_HEIC_CONVERTER")); custom != "" {
		appendCandidate(custom, "")
	}
	if custom := strings.TrimSpace(os.Getenv("BEIXIAOGUO_FFMPEG_BIN")); custom != "" {
		appendCandidate(custom, "ffmpeg")
	}
	for _, tool := range []string{"heif-convert", "ffmpeg", "magick", "convert"} {
		appendCandidate(filepath.Join("/opt/beixiaoguo/bin", tool), tool)
		appendCandidate(tool, tool)
	}
	return result
}

// DetectHEICConverter reports an executable candidate. Presence alone does not
// prove that a minimized build includes HEVC/HEIF decoding support.
func DetectHEICConverter() HEICConverterInfo {
	// HEIC decoding is bundled into the static executable. External tools are
	// optional fallbacks for unusual or currently unsupported HEIC profiles.
	return HEICConverterInfo{Available: true, Tool: "builtin-go-h265", Path: "embedded"}
}

func runHEICConverter(ctx context.Context, converter HEICConverterInfo, inputPath string) ([]byte, error) {
	stderr := &boundedImageBuffer{limit: 4 << 10}
	var jpegBytes []byte
	switch converter.Tool {
	case "heif-convert":
		outputPath := inputPath + ".jpg"
		defer os.Remove(outputPath)
		cmd := exec.CommandContext(ctx, converter.Path, "-q", "85", inputPath, outputPath)
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("heif-convert failed: %v (%s)", err, strings.TrimSpace(stderr.buffer.String()))
		}
		info, err := os.Stat(outputPath)
		if err != nil {
			return nil, err
		}
		if info.Size() <= 0 || info.Size() > maxImageBytes {
			return nil, fmt.Errorf("heif-convert output exceeded image size limit")
		}
		jpegBytes, err = os.ReadFile(outputPath)
		if err != nil {
			return nil, err
		}
	case "ffmpeg":
		out := &boundedImageBuffer{limit: maxImageBytes}
		cmd := exec.CommandContext(ctx, converter.Path,
			"-hide_banner", "-loglevel", "error", "-nostdin",
			"-i", inputPath, "-frames:v", "1", "-an", "-sn", "-dn",
			"-c:v", "mjpeg", "-q:v", "4", "-f", "image2pipe", "pipe:1")
		cmd.Stdout = out
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("ffmpeg failed: %v (%s)", err, strings.TrimSpace(stderr.buffer.String()))
		}
		if out.overflow {
			return nil, fmt.Errorf("ffmpeg output exceeded image size limit")
		}
		jpegBytes = append([]byte(nil), out.buffer.Bytes()...)
	case "magick", "convert":
		out := &boundedImageBuffer{limit: maxImageBytes}
		cmd := exec.CommandContext(ctx, converter.Path, inputPath, "-quality", "85", "jpeg:-")
		cmd.Stdout = out
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("%s failed: %v (%s)", converter.Tool, err, strings.TrimSpace(stderr.buffer.String()))
		}
		if out.overflow {
			return nil, fmt.Errorf("%s output exceeded image size limit", converter.Tool)
		}
		jpegBytes = append([]byte(nil), out.buffer.Bytes()...)
	default:
		return nil, fmt.Errorf("unsupported HEIC converter")
	}
	if !hasJPEGSignature(jpegBytes) || len(jpegBytes) > maxImageBytes {
		return nil, fmt.Errorf("%s did not produce a valid JPEG", converter.Tool)
	}
	return append([]byte(nil), jpegBytes...), nil
}

// convertHEICToJPEG tries installed converters in priority order. Input/output
// size, concurrency and wall-clock time are bounded to protect the small N1.
func convertHEICToJPEG(ctx context.Context, heicBytes []byte) ([]byte, error) {
	if len(heicBytes) == 0 || len(heicBytes) > maxImageBytes {
		return nil, fmt.Errorf("HEIC input size is invalid")
	}
	select {
	case heicConvertSlots <- struct{}{}:
		defer func() { <-heicConvertSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// Keep both the pure-Go decoder and any external fallback inside the same
	// bounded conversion budget. The built-in decoder is the normal path.
	convCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	jpegBytes, builtinErr := decodeHEICToJPEGBuiltin(convCtx, heicBytes)
	if builtinErr == nil {
		return jpegBytes, nil
	}
	if convCtx.Err() != nil {
		return nil, fmt.Errorf("built-in HEIC decoder failed: %v; conversion budget ended: %w", builtinErr, convCtx.Err())
	}

	externalBytes, externalErr := convertHEICExternal(convCtx, heicBytes)
	if externalErr == nil {
		return externalBytes, nil
	}
	return nil, fmt.Errorf("built-in HEIC decoder failed: %v; external fallback failed: %w", builtinErr, externalErr)
}

// convertHEICExternal is a compatibility fallback for HEIC variants not yet
// handled by the embedded decoder. The caller already owns a conversion slot
// and supplies a bounded context.
func convertHEICExternal(ctx context.Context, heicBytes []byte) ([]byte, error) {
	converters := availableHEICConverters()
	if len(converters) == 0 {
		return nil, fmt.Errorf("no HEIC converter executable found (heif-convert, ffmpeg, magick, convert)")
	}
	tmp, err := os.CreateTemp("", "bxg-heic-*.heic")
	if err != nil {
		return nil, err
	}
	inputPath := tmp.Name()
	defer os.Remove(inputPath)
	if _, err := tmp.Write(heicBytes); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}

	failures := make([]string, 0, len(converters))
	for _, converter := range converters {
		jpegBytes, conversionErr := runHEICConverter(ctx, converter, inputPath)
		if conversionErr == nil {
			return jpegBytes, nil
		}
		failures = append(failures, converter.Tool+": "+conversionErr.Error())
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("all detected HEIC converters failed: %s", strings.Join(failures, "; "))
}

var errImageQueueFull = errors.New("image proxy request queue is full")

func (p *Proxy) fetch(ctx context.Context, item *entry, raw string) ([]byte, string, string, error) {
	item.fetchMu.Lock()
	defer item.fetchMu.Unlock()

	p.mu.Lock()
	generation := p.cacheGeneration
	if len(item.body) > 0 {
		if isBrowserDecodableImageData(item.body, item.contentType) {
			body, contentType, etag := item.body, item.contentType, item.etag
			p.mu.Unlock()
			return body, contentType, etag, nil
		}
		// Invalidate incompatible entries written by old builds.
		p.cacheBytes -= int64(len(item.body))
		if p.cacheBytes < 0 {
			p.cacheBytes = 0
		}
		item.body = nil
		item.contentType = ""
		item.etag = ""
		item.cachedAt = time.Time{}
	}
	if item.failedErr != nil {
		if time.Now().Before(item.failedUntil) {
			cachedErr := item.failedErr
			p.mu.Unlock()
			return nil, "", "", cachedErr
		}
		item.failedUntil = time.Time{}
		item.failedErr = nil
	}
	raw = item.sourceURL
	p.mu.Unlock()

	// A persistent entry may have been written by an older version; load()
	// automatically removes HEIC/HEIF/AVIF data before the source is requested.
	if p.disk != nil {
		p.cacheWriteMu.RLock()
		body, contentType, ok := p.disk.load(item.sourceKey)
		if ok {
			// Clearing waits for the read lock, so this hit cannot race a manual clear.
			etag := p.cacheRAM(item, body, contentType)
			p.cacheWriteMu.RUnlock()
			return body, contentType, etag, nil
		}
		p.cacheWriteMu.RUnlock()
	}

	sourceURL, err := url.Parse(raw)
	if err != nil || p.validate(sourceURL) != nil {
		return nil, "", "", fmt.Errorf("invalid cover source")
	}

	officialURL, hasOfficialURL := officialJPEGVariant(raw)
	attemptedVariants := make(map[string]struct{}, 5)
	for _, variantURL := range browserImageVariantCandidates(raw) {
		attemptedVariants[variantURL] = struct{}{}
		requireJPEG := hasOfficialURL && variantURL == officialURL
		body, contentType, variantErr := p.fetchSource(ctx, raw, variantURL, requireJPEG)
		if variantErr == nil && isBrowserDecodableImageData(body, contentType) {
			return p.cacheFetched(item, body, contentType, generation)
		}
		if variantErr == nil {
			variantErr = fmt.Errorf("image variant is not browser-compatible")
		}
		if ctx.Err() != nil {
			return nil, "", "", ctx.Err()
		}
		if errors.Is(variantErr, errImageQueueFull) {
			return nil, "", "", variantErr
		}
		p.logger.Printf("image proxy rendition failed source_host=%q error_type=%T", sourceURL.Hostname(), variantErr)
	}

	body, contentType, err := p.fetchSource(ctx, raw, raw, false)
	if err != nil {
		return nil, "", "", err
	}
	if isBrowserDecodableImageData(body, contentType) {
		return p.cacheFetched(item, body, contentType, generation)
	}

	if isHEICImage(body, contentType) {
		// Some signed CDN URLs end in ".image" (or have no extension), so the
		// initial suffix-based candidates cannot know to request a JPEG rendition.
		// Only after the bytes are confirmed HEIC/HEIF do we try these two known
		// official hosts, and we never forward the original query signature.
		for _, targetHost := range []string{"p3-novel.byteimg.com", "p6-novel.byteimg.com", "p9-novel.byteimg.com"} {
			rescueURL, ok := officialJPEGVariantForHost(raw, targetHost, true)
			if !ok {
				continue
			}
			if _, tried := attemptedVariants[rescueURL]; tried {
				continue
			}
			attemptedVariants[rescueURL] = struct{}{}
			rescueBody, rescueType, rescueErr := p.fetchSource(ctx, raw, rescueURL, true)
			if rescueErr == nil && isBrowserDecodableImageData(rescueBody, rescueType) {
				p.logger.Printf("image proxy recovered HEIC cover as JPEG source_host=%q rendition_host=%q bytes=%d",
					sourceURL.Hostname(), targetHost, len(rescueBody))
				return p.cacheFetched(item, rescueBody, rescueType, generation)
			}
			if rescueErr != nil {
				p.logger.Printf("image proxy HEIC rendition failed source_host=%q rendition_host=%q error_type=%T",
					sourceURL.Hostname(), targetHost, rescueErr)
			}
		}
		converter := p.heicConverter
		if converter == nil {
			converter = convertHEICToJPEG
		}
		jpegBytes, convertErr := converter(ctx, body)
		if convertErr == nil && hasJPEGSignature(jpegBytes) && isBrowserDecodableImageData(jpegBytes, "image/jpeg") {
			p.logger.Printf("image proxy transcoded HEIC to JPEG source_host=%q bytes=%d->%d",
				sourceURL.Hostname(), len(body), len(jpegBytes))
			return p.cacheFetched(item, jpegBytes, "image/jpeg", generation)
		}
		if ctx.Err() != nil {
			return nil, "", "", ctx.Err()
		}
		var unsupportedErr error
		if convertErr != nil {
			unsupportedErr = fmt.Errorf("cover image format is not browser-compatible (%s, path=%s); HEIC conversion failed: %w",
				contentType, summarizePathHint(raw), convertErr)
		} else {
			unsupportedErr = fmt.Errorf("cover image format is not browser-compatible (%s, path=%s) and converter did not produce a valid JPEG",
				contentType, summarizePathHint(raw))
		}
		p.rememberUnsupportedImageFailure(ctx, item, generation, unsupportedErr)
		return nil, "", "", unsupportedErr
	}

	return nil, "", "", fmt.Errorf("cover image format is not browser-compatible (%s, path=%s)",
		contentType, summarizePathHint(raw))
}

func (p *Proxy) rememberUnsupportedImageFailure(ctx context.Context, item *entry, generation uint64, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	if p.cacheGeneration == generation {
		item.failedUntil = time.Now().Add(failedImageCacheTTL)
		item.failedErr = err
	}
	p.mu.Unlock()
}

func (p *Proxy) acquireFetchSlot(ctx context.Context) (func(), error) {
	select {
	case p.fetchQueue <- struct{}{}:
	default:
		return nil, errImageQueueFull
	}
	select {
	case p.fetchSlots <- struct{}{}:
		<-p.fetchQueue
		return func() { <-p.fetchSlots }, nil
	case <-ctx.Done():
		<-p.fetchQueue
		return nil, ctx.Err()
	}
}

func (p *Proxy) fetchSource(ctx context.Context, sourceRaw, requestRaw string, requireJPEG bool) ([]byte, string, error) {
	sourceURL, err := url.Parse(sourceRaw)
	if err != nil {
		return nil, "", fmt.Errorf("invalid cover source URL")
	}
	requestURL, err := url.Parse(requestRaw)
	if err != nil || p.validate(requestURL) != nil {
		return nil, "", fmt.Errorf("invalid cover request URL")
	}
	release, err := p.acquireFetchSlot(ctx)
	if err != nil {
		return nil, "", err
	}
	defer release()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestRaw, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "image/jpeg,image/png,image/webp;q=0.95,*/*;q=0.1")
	req.Header.Set("User-Agent", "Beixiaoguo/image-proxy")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	finalHost := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalHost = resp.Request.URL.Hostname()
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("cover server returned HTTP %d after redirect (final_host=%q)", resp.StatusCode, finalHost)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) == 0 || len(body) > maxImageBytes {
		return nil, "", fmt.Errorf("cover image size is invalid")
	}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if requireJPEG {
		if !hasJPEGSignature(body) {
			return nil, "", fmt.Errorf("official cover variant did not return JPEG bytes")
		}
		// The file signature is authoritative for this known JPEG endpoint.
		contentType = "image/jpeg"
	} else {
		sniffed := sniffImageMIME(body)
		if sniffed != "" && !strings.EqualFold(contentType, sniffed) {
			// File signature wins over a misleading or stale upstream MIME header.
			contentType = sniffed
		} else if contentType == "" || strings.EqualFold(contentType, "application/octet-stream") {
			contentType = http.DetectContentType(body)
		}
		if !strings.HasPrefix(strings.ToLower(contentType), "image/") {
			return nil, "", fmt.Errorf("upstream response is not an image")
		}
	}
	p.logger.Printf("image proxy fetched source_host=%q final_host=%q content_type=%q bytes=%d official_jpeg_variant=%t",
		sourceURL.Hostname(), finalHost, contentType, len(body), requireJPEG)
	return body, contentType, nil
}

func hasJPEGSignature(body []byte) bool {
	return len(body) >= 3 && body[0] == 0xff && body[1] == 0xd8 && body[2] == 0xff
}

func sniffImageMIME(body []byte) string {
	if hasJPEGSignature(body) {
		return "image/jpeg"
	}
	if len(body) >= 8 && bytes.Equal(body[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		return "image/png"
	}
	if len(body) >= 12 && string(body[:4]) == "RIFF" && string(body[8:12]) == "WEBP" {
		return "image/webp"
	}
	if len(body) >= 12 && string(body[4:8]) == "ftyp" {
		brand := strings.ToLower(string(body[8:12]))
		switch brand {
		case "heic", "heix", "hevc", "hevx", "heim", "heis":
			return "image/heic"
		case "mif1", "msf1", "heif":
			return "image/heif"
		case "avif", "avis":
			return "image/avif"
		}
	}
	detected := http.DetectContentType(body)
	if strings.HasPrefix(strings.ToLower(detected), "image/") {
		return detected
	}
	return ""
}


func (p *Proxy) cacheRAM(item *entry, body []byte, contentType string) string {
	sum := sha256.Sum256(body)
	etag := "\"" + hex.EncodeToString(sum[:]) + "\""

	p.mu.Lock()
	delta := int64(len(body)) - int64(len(item.body))
	item.body = body
	item.contentType = contentType
	item.etag = etag
	item.cachedAt = time.Now()
	item.lastUsed = time.Now()
	item.failedUntil = time.Time{}
	item.failedErr = nil
	p.cacheBytes += delta
	p.evictLocked(item.token)
	p.mu.Unlock()
	return etag
}

func imageETag(body []byte) string {
	sum := sha256.Sum256(body)
	return "\"" + hex.EncodeToString(sum[:]) + "\""
}

func (p *Proxy) cacheDiskRecovered(token string, body []byte, contentType string) string {
	etag := imageETag(body)
	if !isBrowserDecodableImageData(body, contentType) { return etag }
	now := time.Now()
	p.mu.Lock()
	item := p.byToken[token]
	if item == nil {
		item = &entry{token: token, expiresAt: now.Add(entryLifetime)}
		p.byToken[token] = item
	}
	if item.expiresAt.Before(now) { item.expiresAt = now.Add(entryLifetime) }
	delta := int64(len(body)) - int64(len(item.body))
	item.body, item.contentType, item.etag = body, contentType, etag
	item.cachedAt, item.lastUsed = now, now
	item.failedUntil, item.failedErr = time.Time{}, nil
	p.cacheBytes += delta
	p.evictLocked(item.token)
	p.mu.Unlock()
	return etag
}

func (p *Proxy) cacheFetched(item *entry, body []byte, contentType string, generation uint64) ([]byte, string, string, error) {
	if !isBrowserDecodableImageData(body, contentType) {
		return nil, "", "", fmt.Errorf("refusing to cache a browser-incompatible image")
	}
	// A fetch begun before manual cache maintenance may still complete for its
	// caller, but it cannot refill RAM or flash after maintenance completes.
	p.cacheWriteMu.RLock()
	defer p.cacheWriteMu.RUnlock()
	p.mu.Lock()
	generationCurrent := p.cacheGeneration == generation
	p.mu.Unlock()
	if !generationCurrent {
		return body, contentType, imageETag(body), nil
	}
	etag := p.cacheRAM(item, body, contentType)
	if p.disk != nil {
		if err := p.disk.store(item.sourceKey, contentType, body); err != nil {
			p.logger.Printf("image disk cache write failed error_type=%T", err)
		}
	}
	return body, contentType, etag, nil
}

type HEICConverterInfo struct {
	Available bool   `json:"available"`
	Tool      string `json:"tool,omitempty"`
	Path      string `json:"path,omitempty"`
}

type ClearCacheResult struct {
	RAMEntries  int   `json:"ram_entries"`
	RAMBytes    int64 `json:"ram_bytes"`
	DiskEntries int   `json:"disk_entries"`
	DiskBytes   int64 `json:"disk_bytes"`
}

type CacheStats struct {
	RAMBytes           int64            `json:"ram_bytes"`
	RAMLimitBytes      int64            `json:"ram_limit_bytes"`
	RAMEntries         int              `json:"ram_entries"`
	DiskBytes          int64            `json:"disk_bytes"`
	DiskLimitBytes     int64            `json:"disk_limit_bytes"`
	DiskEntries        int              `json:"disk_entries"`
	DiskFreeBytes      int64            `json:"disk_free_bytes"`
	HEICConverter      HEICConverterInfo `json:"heic_converter"`
	FetchActive        int              `json:"fetch_active"`
	FetchQueued        int              `json:"fetch_queued"`
	FetchQueueCapacity int              `json:"fetch_queue_capacity"`
}

func (p *Proxy) Stats() CacheStats {
	p.mu.Lock()
	p.pruneRAMLocked(time.Now(), true)
	ramLimit := p.ramLimitBytes
	p.mu.Unlock()
	stats := CacheStats{
		RAMLimitBytes:      ramLimit,
		FetchActive:        len(p.fetchSlots),
		FetchQueued:        len(p.fetchQueue),
		FetchQueueCapacity: cap(p.fetchQueue),
	}
	p.mu.Lock()
	stats.RAMBytes = p.cacheBytes
	for _, item := range p.byToken {
		if len(item.body) > 0 {
			stats.RAMEntries++
		}
	}
	p.mu.Unlock()
	if p.disk != nil {
		stats.DiskBytes, stats.DiskEntries = p.disk.stats()
		stats.DiskLimitBytes = p.disk.limitBytes()
		stats.DiskFreeBytes = p.disk.freeSpaceBytes()
	}
	stats.HEICConverter = DetectHEICConverter()
	return stats
}

// ClearRAM removes all in-memory image bodies and retains persistent copies.
// It excludes cache writers and advances the generation to invalidate older fetches.
func (p *Proxy) ClearRAM() ClearCacheResult {
	p.cacheWriteMu.Lock()
	defer p.cacheWriteMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cacheGeneration++
	var result ClearCacheResult
	for _, item := range p.byToken {
		item.failedUntil = time.Time{}
		item.failedErr = nil
		if len(item.body) == 0 {
			continue
		}
		result.RAMEntries++
		result.RAMBytes += int64(len(item.body))
		item.body = nil
		item.contentType = ""
		item.etag = ""
		item.cachedAt = time.Time{}
	}
	p.cacheBytes = 0
	return result
}

// ClearDisk removes managed persistent image entries and never touches unrelated files.
func (p *Proxy) ClearDisk() (ClearCacheResult, error) {
	p.cacheWriteMu.Lock()
	defer p.cacheWriteMu.Unlock()
	p.mu.Lock()
	p.cacheGeneration++
	p.mu.Unlock()
	var result ClearCacheResult
	if p.disk == nil {
		return result, nil
	}
	entries, bytes, err := p.disk.clear()
	result.DiskEntries, result.DiskBytes = entries, bytes
	return result, err
}

// ClearAll atomically clears RAM and persistent image caches.
func (p *Proxy) ClearAll() (ClearCacheResult, error) {
	p.cacheWriteMu.Lock()
	defer p.cacheWriteMu.Unlock()
	p.mu.Lock()
	p.cacheGeneration++
	var result ClearCacheResult
	for _, item := range p.byToken {
		item.failedUntil = time.Time{}
		item.failedErr = nil
		if len(item.body) == 0 {
			continue
		}
		result.RAMEntries++
		result.RAMBytes += int64(len(item.body))
		item.body = nil
		item.contentType = ""
		item.etag = ""
		item.cachedAt = time.Time{}
	}
	p.cacheBytes = 0
	p.mu.Unlock()
	if p.disk != nil {
		entries, bytes, err := p.disk.clear()
		result.DiskEntries, result.DiskBytes = entries, bytes
		return result, err
	}
	return result, nil
}

// Configure applies runtime cache limits without restarting the service.
func (p *Proxy) Configure(ramLimitBytes int64, ramIdle time.Duration, diskLimitBytes int64, diskLifetime time.Duration) {
	if ramLimitBytes < 1 {
		ramLimitBytes = defaultImageRAMBytes
	}
	if ramIdle < time.Hour {
		ramIdle = defaultImageRAMIdle
	}
	p.mu.Lock()
	p.ramLimitBytes = ramLimitBytes
	p.ramIdle = ramIdle
	p.pruneRAMLocked(time.Now(), true)
	p.evictLocked("")
	p.mu.Unlock()
	if p.disk != nil {
		p.disk.SetLimits(diskLimitBytes, diskLifetime)
	}
}

// Prefetch downloads an image into the normal RAM/disk caches without an HTTP client request.
func (p *Proxy) Prefetch(ctx context.Context, raw string) error {
	if p.prefetchSlots != nil {
		select {
		case p.prefetchSlots <- struct{}{}:
			defer func() { <-p.prefetchSlots }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	local := p.Register(raw)
	if local == "" {
		return fmt.Errorf("image URL rejected")
	}
	token := strings.TrimPrefix(local, "/api/v1/images/")
	p.mu.Lock()
	item := p.byToken[token]
	p.mu.Unlock()
	if item == nil {
		return fmt.Errorf("image entry disappeared")
	}
	_, _, _, err := p.fetch(ctx, item, raw)
	return err
}

// PrefetchJSON downloads every image URL found in a catalogue/API JSON response.
// It uses the foreground concurrency budget and retries each failed image once.
func (p *Proxy) PrefetchJSON(ctx context.Context, raw []byte) (total, succeeded, failed int) {
	urls := make([]string, 0, 32)
	collectImageURLs(json.RawMessage(raw), &urls)
	urls = uniqueImageURLs(urls)
	total = len(urls)
	if total == 0 {
		return 0, 0, 0
	}

	workerCount := min(imagePrefetchConcurrency, total)
	jobs := make(chan string)
	var workers sync.WaitGroup
	var resultMu sync.Mutex
	for i := 0; i < workerCount; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for source := range jobs {
				err := p.prefetchWithRetry(ctx, source)
				if err != nil {
					if u, parseErr := url.Parse(source); parseErr == nil {
						p.logger.Printf("foreground image prefetch failed source_host=%q error_type=%T", u.Hostname(), err)
					} else {
						p.logger.Printf("foreground image prefetch failed error_type=%T", err)
					}
				}
				resultMu.Lock()
				if err == nil {
					succeeded++
				}
				resultMu.Unlock()
			}
		}()
	}

sendLoop:
	for _, source := range urls {
		select {
		case <-ctx.Done():
			break sendLoop
		case jobs <- source:
		}
	}
	close(jobs)
	workers.Wait()
	failed = total - succeeded
	return total, succeeded, failed
}

func (p *Proxy) prefetchWithRetry(ctx context.Context, source string) error {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		imageCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		lastErr = p.Prefetch(imageCtx, source)
		cancel()
		if lastErr == nil || ctx.Err() != nil {
			return lastErr
		}
		if attempt == 0 {
			timer := time.NewTimer(350 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return lastErr
}

func collectImageURLs(raw json.RawMessage, output *[]string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return
	}
	switch raw[0] {
	case '{':
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return
		}
		for key, value := range fields {
			if isImageField(key) {
				var source string
				if json.Unmarshal(value, &source) == nil {
					if strings.TrimSpace(source) != "" {
						*output = append(*output, strings.TrimSpace(source))
					}
					continue
				}
			}
			collectImageURLs(value, output)
		}
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return
		}
		for _, item := range items {
			collectImageURLs(item, output)
		}
	}
}

func uniqueImageURLs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		key := raw
		if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
			key = strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + u.EscapedPath()
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, raw)
	}
	return out
}

func (p *Proxy) pruneRAMLocked(now time.Time, force bool) {
	if !force && !p.lastRAMPrune.IsZero() && now.Sub(p.lastRAMPrune) < ramPruneInterval {
		return
	}
	p.lastRAMPrune = now
	for _, item := range p.byToken {
		if len(item.body) == 0 || p.ramIdle <= 0 || now.Sub(item.lastUsed) <= p.ramIdle {
			continue
		}
		p.cacheBytes -= int64(len(item.body))
		item.body = nil
		item.contentType = ""
		item.etag = ""
		item.cachedAt = time.Time{}
	}
	if p.cacheBytes < 0 {
		p.cacheBytes = 0
	}
}

func (p *Proxy) pruneLocked(now time.Time) {
	if !p.lastEntryPrune.IsZero() && now.Sub(p.lastEntryPrune) < entryPruneInterval {
		return
	}
	p.lastEntryPrune = now
	for token,item:=range p.byToken {
		if now.After(item.expiresAt) {p.removeLocked(token)}
	}
}

func (p *Proxy) removeLocked(token string) {
	item:=p.byToken[token]
	if item==nil{return}
	p.cacheBytes-=int64(len(item.body))
	item.body=nil
	delete(p.byToken,token)
	delete(p.bySource,item.sourceKey)
}

func (p *Proxy) evictLocked(keep string) {
	for p.cacheBytes > p.ramLimitBytes {
		var victim *entry
		for token, item := range p.byToken {
			// An empty entry frees no bytes; selecting it repeatedly can spin forever
			// while this global mutex is held.
			if token == keep || len(item.body) == 0 {
				continue
			}
			if victim == nil || item.lastUsed.Before(victim.lastUsed) {
				victim = item
			}
		}
		if victim == nil {
			// Repair accounting if it drifted, then leave any oversized kept item
			// cached rather than looping indefinitely.
			var actual int64
			for _, item := range p.byToken {
				actual += int64(len(item.body))
			}
			p.cacheBytes = actual
			break
		}
		p.cacheBytes -= int64(len(victim.body))
		victim.body = nil
		victim.contentType = ""
		victim.etag = ""
		victim.cachedAt = time.Time{}
	}
}

func validateURL(u *url.URL) error {
	if u==nil || u.Hostname()=="" || u.User!=nil || (u.Scheme!="https" && u.Scheme!="http") {return fmt.Errorf("invalid image URL")}
	port:=u.Port()
	if port!="" && !((u.Scheme=="https" && port=="443") || (u.Scheme=="http" && port=="80")) {return fmt.Errorf("invalid image port")}
	host:=strings.TrimSuffix(strings.ToLower(u.Hostname()),".")
	if host=="localhost" || strings.HasSuffix(host,".localhost") || strings.HasSuffix(host,".local") {return fmt.Errorf("local image host is blocked")}
	if ip,err:=netip.ParseAddr(host);err==nil && !isPublic(ip.Unmap()) {return fmt.Errorf("private image IP is blocked")}
	return nil
}

func isPublic(ip netip.Addr) bool {
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	return !netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
}

func safeDialContext(dialer *net.Dialer) func(context.Context,string,string)(net.Conn,error) {
	return func(ctx context.Context,network,address string)(net.Conn,error) {
		host,port,err:=net.SplitHostPort(address)
		if err!=nil{return nil,err}
		if net.ParseIP(host)!=nil {
			ip,err:=netip.ParseAddr(host)
			if err!=nil || !isPublic(ip.Unmap()) {return nil,fmt.Errorf("blocked image destination IP")}
			return dialer.DialContext(ctx,network,net.JoinHostPort(ip.Unmap().String(),port))
		}
		ips,err:=net.DefaultResolver.LookupIPAddr(ctx,host)
		if err!=nil{return nil,err}
		if len(ips)==0{return nil,fmt.Errorf("image host has no DNS addresses")}
		for _,candidate:=range ips {
			ip,ok:=netip.AddrFromSlice(candidate.IP)
			if !ok || !isPublic(ip.Unmap()) {return nil,fmt.Errorf("DNS returned a non-public image address")}
		}
		var last error
		for _,candidate:=range ips {
			ip,_:=netip.AddrFromSlice(candidate.IP)
			conn,dialErr:=dialer.DialContext(ctx,network,net.JoinHostPort(ip.Unmap().String(),port))
			if dialErr==nil{return conn,nil}
			last=dialErr
		}
		return nil,last
	}
}
