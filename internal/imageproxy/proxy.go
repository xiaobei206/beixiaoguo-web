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
	fetchQueue  chan struct{}
	mu          sync.Mutex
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
	ContentType string    `json:"content_type,omitempty"`
	Bytes       int       `json:"bytes"`
	DurationMS  int64     `json:"duration_ms"`
	Error       string    `json:"error,omitempty"`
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
	stage, sourceHost, errorCode := "token-lookup", "", ""
	defer func() {
		p.recordDiagnostic(ImageDiagnostic{
			At: time.Now(), Method:r.Method, Path:"/api/v1/images/:token",
			Status:capture.status, Stage:stage, SourceHost:sourceHost,
			ContentType:capture.Header().Get("Content-Type"), Bytes:capture.bytes,
			DurationMS:time.Since(started).Milliseconds(), Error:errorCode,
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
				writeImageResponse(w, r, cached, contentType, "")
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
	fresh := len(body) > 0
	source := item.sourceURL
	if parsed, err := url.Parse(source); err == nil { sourceHost = parsed.Hostname() }
	p.mu.Unlock()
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
	if r.Method!=http.MethodGet && r.Method!=http.MethodHead {
		w.Header().Set("Allow","GET, HEAD")
		http.Error(w,"method not allowed",http.StatusMethodNotAllowed)
		return
	}
	token:=r.PathValue("token")
	p.mu.Lock()
	p.pruneRAMLocked(time.Now(), false)
	item:=p.byToken[token]
	if item!=nil && time.Now().After(item.expiresAt) {
		p.removeLocked(token)
		item=nil
	}
	if item==nil {
		p.mu.Unlock()
		// Stable tokens can outlive the in-memory registry. If the image is still
		// present in the persistent cache, serve it without requiring the old URL.
		if p.disk != nil {
			if cached, contentType, ok := p.disk.loadByPrefix(token); ok {
				writeImageResponse(w, r, cached, contentType, "")
				return
			}
		}
		w.Header().Set("X-BXG-Image-Error", "TOKEN_NOT_FOUND")
		http.NotFound(w,r)
		return
	}
	item.lastUsed=time.Now()
	body:=item.body
	contentType:=item.contentType
	etag:=item.etag
	fresh:=len(body)>0
	source:=item.sourceURL
	p.mu.Unlock()

	if !fresh {
		staleBody, staleType, staleETag := body, contentType, etag
		fetchedBody, fetchedType, fetchedETag, err := p.fetch(r.Context(), item, source)
		if err != nil {
			host := ""
			if u, parseErr := url.Parse(source); parseErr == nil {
				host = u.Hostname()
			}
			if len(staleBody) > 0 {
				p.logger.Printf("image proxy serving stale cache source_host=%q reason=%q", host, err.Error())
				body, contentType, etag = staleBody, staleType, staleETag
			} else {
				status := http.StatusBadGateway
				if errors.Is(err, errImageQueueFull) {
					status = http.StatusServiceUnavailable
					w.Header().Set("Retry-After", "2")
					w.Header().Set("X-BXG-Image-Error", "QUEUE_FULL")
				} else if strings.Contains(strings.ToLower(err.Error()), "browser-compatible") {
					w.Header().Set("X-BXG-Image-Error", "UNSUPPORTED_FORMAT")
				} else {
					w.Header().Set("X-BXG-Image-Error", "UPSTREAM_ERROR")
				}
				p.logger.Printf("image proxy failed source_host=%q error=%q", host, err.Error())
				http.Error(w, "cover image temporarily unavailable", status)
				return
			}
		} else {
			body, contentType, etag = fetchedBody, fetchedType, fetchedETag
		}
	}

	writeImageResponse(w, r, body, contentType, etag)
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


// officialJPEGVariant returns the browser-compatible JPEG rendition published by
// the official image CDN for eligible Red Fruit HEIC covers. It is deliberately
// limited to the known CDN domains and /novel-pic/ object path.
func officialJPEGVariant(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	knownCDN := host == "fqnovelpic.com" ||
		strings.HasSuffix(host, ".fqnovelpic.com") ||
		host == "byteimg.com" ||
		strings.HasSuffix(host, ".byteimg.com")
	path := u.Path
	if !knownCDN ||
		!strings.HasPrefix(path, "/novel-pic/") ||
		!strings.Contains(path, "~") ||
		!strings.HasSuffix(strings.ToLower(path), ".heic") {
		return "", false
	}

	// The CDN variant changes the representation, not the underlying image
	// object. Do not carry the original signature/query into the rendition URL.
	basePath := strings.SplitN(path, "~", 2)[0]
	u.Scheme = "https"
	u.Host = "p3-novel.byteimg.com"
	u.Path = basePath + "~tplv-shrink:640:0.image"
	u.RawPath = ""
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String(), true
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
	if ext != ".heic" && ext != ".heif" {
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
		contentType != "image/heic-sequence" && contentType != "image/heif-sequence"
}


var errImageQueueFull = errors.New("image proxy request queue is full")

func (p *Proxy) fetch(ctx context.Context, item *entry, raw string) ([]byte, string, string, error) {
	item.fetchMu.Lock()
	defer item.fetchMu.Unlock()

	p.mu.Lock()
	if len(item.body) > 0 {
		body, contentType, etag := item.body, item.contentType, item.etag
		p.mu.Unlock()
		return body, contentType, etag, nil
	}
	raw = item.sourceURL
	p.mu.Unlock()

	// RAM entries are evicted after the configured idle period. The persistent
	// image cache may still contain this source, so consult disk before the CDN.
	if p.disk != nil {
		if body, contentType, ok := p.disk.load(item.sourceKey); ok {
			etag := p.cacheRAM(item, body, contentType)
			return body, contentType, etag, nil
		}
	}

	sourceURL, err := url.Parse(raw)
	if err != nil || p.validate(sourceURL) != nil {
		return nil, "", "", fmt.Errorf("invalid cover source")
	}

	officialURL, hasOfficialURL := officialJPEGVariant(raw)
	for _, variantURL := range browserImageVariantCandidates(raw) {
		requireJPEG := hasOfficialURL && variantURL == officialURL
		body, contentType, variantErr := p.fetchSource(ctx, raw, variantURL, requireJPEG)
		if variantErr == nil && isBrowserDecodableImage(contentType) {
			return p.cacheFetched(item, body, contentType)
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
		p.logger.Printf("image proxy rendition failed source_host=%q error=%q", sourceURL.Hostname(), variantErr.Error())
	}

	body, contentType, err := p.fetchSource(ctx, raw, raw, false)
	if err != nil {
		return nil, "", "", err
	}
	if !isBrowserDecodableImage(contentType) {
		return nil, "", "", fmt.Errorf("cover image format is not browser-compatible and no compatible rendition was available")
	}
	return p.cacheFetched(item, body, contentType)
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
	req.Header.Set("Accept", "image/jpeg,image/png,image/webp;q=0.95,image/avif;q=0.85,*/*;q=0.2")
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
		lowerContentType := strings.ToLower(contentType)
		sniffed := sniffImageMIME(body)
		if sniffed != "" && (contentType == "" ||
			strings.EqualFold(contentType, "application/octet-stream") ||
			strings.Contains(lowerContentType, "heic") ||
			strings.Contains(lowerContentType, "heif") ||
			!strings.HasPrefix(lowerContentType, "image/")) {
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
	p.cacheBytes += delta
	p.evictLocked(item.token)
	p.mu.Unlock()
	return etag
}

func (p *Proxy) cacheFetched(item *entry, body []byte, contentType string) ([]byte, string, string, error) {
	etag := p.cacheRAM(item, body, contentType)
	if p.disk != nil {
		if err := p.disk.store(item.sourceKey, contentType, body); err != nil {
			p.logger.Printf("image disk cache write failed error_type=%T", err)
		}
	}
	return body, contentType, etag, nil
}

type CacheStats struct {
	RAMBytes           int64
	RAMLimitBytes      int64
	RAMEntries         int
	DiskBytes          int64
	DiskLimitBytes     int64
	DiskEntries        int
	FetchActive        int
	FetchQueued        int
	FetchQueueCapacity int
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
	}
	return stats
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
