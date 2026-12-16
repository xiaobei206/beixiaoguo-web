package imageproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gen2brain/h265/heic"
)

func TestRewriteJSONReplacesCoverURLsWithStableSameOriginURLs(t *testing.T) {
	p:=New()
	input:=[]byte("{\"items\":[{\"cover_url\":\"https://cdn.example/a.jpg?token=one\",\"title\":\"A\"},{\"avatar_url\":\"https://cdn.example/b.jpg?token=x\"}]}")
	first,err:=p.RewriteJSON(input)
	if err!=nil {t.Fatal(err)}
	second,err:=p.RewriteJSON([]byte("{\"items\":[{\"cover_url\":\"https://cdn.example/a.jpg?token=two\",\"title\":\"A\"}]}"))
	if err!=nil {t.Fatal(err)}
	var a,b map[string]any
	_ = json.Unmarshal(first,&a)
	_ = json.Unmarshal(second,&b)
	urlA:=a["items"].([]any)[0].(map[string]any)["cover_url"].(string)
	urlB:=b["items"].([]any)[0].(map[string]any)["cover_url"].(string)
	if urlA!=urlB || !strings.HasPrefix(urlA,"/api/v1/images/") {t.Fatalf("unstable cover URL %q %q",urlA,urlB)}
}

func TestServeHTTPCachesAndRevalidatesFromRAM(t *testing.T) {
	var calls int
	upstream:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
		calls++
		w.Header().Set("Content-Type","image/jpeg")
		_,_=w.Write([]byte("jpeg-test-content"))
	}))
	defer upstream.Close()
	p:=New()
	p.client=upstream.Client()
	p.validate=func(*url.URL)error{return nil}
	tokenURL:=p.Register("https://cdn.example/poster.jpg?token=one")
	u,_:=url.Parse(tokenURL)
	token:=strings.TrimPrefix(u.Path,"/api/v1/images/")
	item:=p.byToken[token]
	p.mu.Lock()
	item.sourceURL=upstream.URL
	p.mu.Unlock()

	for i:=0;i<2;i++ {
		req:=httptest.NewRequest(http.MethodGet,tokenURL,nil)
		req.SetPathValue("token",token)
		rec:=httptest.NewRecorder()
		p.ServeHTTP(rec,req)
		if rec.Code!=http.StatusOK || rec.Body.String()!="jpeg-test-content" {t.Fatalf("response %d: %s",rec.Code,rec.Body.String())}
		if !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=604800") {
			t.Fatalf("image browser cache lifetime was not extended: %q", rec.Header().Get("Cache-Control"))
		}
	}
	if calls!=1 {t.Fatalf("upstream calls=%d, want 1",calls)}
}

func TestEvictLockedSkipsEmptyEntries(t *testing.T) {
	p := New()
	p.ramLimitBytes = 1
	now := time.Now()
	p.byToken = map[string]*entry{
		"empty": {token: "empty", lastUsed: now.Add(-3 * time.Hour)},
		"victim": {token: "victim", body: []byte("v"), lastUsed: now.Add(-2 * time.Hour)},
		"keep": {token: "keep", body: []byte("k"), lastUsed: now},
	}
	p.cacheBytes = 2

	p.mu.Lock()
	p.evictLocked("keep")
	p.mu.Unlock()

	if p.cacheBytes != 1 {
		t.Fatalf("cacheBytes=%d, want 1 after evicting one real body", p.cacheBytes)
	}
	if len(p.byToken["victim"].body) != 0 {
		t.Fatal("least-recently-used non-empty body was not evicted")
	}
	if p.byToken["empty"].body != nil {
		t.Fatal("empty entry unexpectedly acquired a body")
	}
	if string(p.byToken["keep"].body) != "k" {
		t.Fatal("keep entry was evicted")
	}
}


func TestValidateURL(t *testing.T) {
	for _,raw:=range []string{"file:///etc/passwd","http://127.0.0.1/image","https://192.168.1.2/a","https://example.com:8443/a"} {
		u,_:=url.Parse(raw)
		if validateURL(u)==nil {t.Errorf("accepted %s",raw)}
	}
	u,_:=url.Parse("https://cdn.example.com/poster.jpg")
	if err:=validateURL(u);err!=nil {t.Fatal(err)}
}

func TestRegisterConcurrent(t *testing.T) {
	p:=New()
	var wg sync.WaitGroup
	results:=make(chan string,20)
	for i:=0;i<20;i++ {
		wg.Add(1)
		go func(i int){defer wg.Done();results<-p.Register("https://cdn.example/a.jpg?sig="+string(rune('a'+i)))}(i)
	}
	wg.Wait()
	close(results)
	for value:=range results {if value=="" {t.Fatal("empty registration")}}
}

func TestRewriteJSONPreservesLargeIntegers(t *testing.T) {
	p:=New()
	input:=[]byte(`{"play_count":9007199254740993,"cover_url":"https://cdn.example/a.jpg?token=one","nested":{"count":9223372036854775807}}`)
	got,err:=p.RewriteJSON(input)
	if err!=nil {t.Fatal(err)}
	text:=string(got)
	if !strings.Contains(text,"9007199254740993") || !strings.Contains(text,"9223372036854775807") {
		t.Fatalf("large integer changed during rewrite: %s",text)
	}
}


func TestServeHTTPFollowsValidatedCDNRedirects(t *testing.T) {
	var finalCalls int
	final:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request) {
		finalCalls++
		w.Header().Set("Content-Type","image/jpeg")
		_,_=w.Write([]byte("jpeg-after-redirect"))
	}))
	defer final.Close()
	redirect:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request) {
		http.Redirect(w,r,final.URL+"/poster.jpg",http.StatusFound)
	}))
	defer redirect.Close()

	p:=New()
	transport,ok:=p.client.Transport.(*http.Transport)
	if !ok {t.Fatal("unexpected HTTP transport")}
	// Local test servers stand in for public CDN hosts; production still uses
	// safeDialContext and validateURL on every redirect target.
	transport.DialContext=(&net.Dialer{}).DialContext
	p.validate=func(*url.URL)error{return nil}
	tokenURL:=p.Register("https://cdn.example/poster.jpg?signature=one")
	token:=strings.TrimPrefix(tokenURL,"/api/v1/images/")
	p.mu.Lock()
	p.byToken[token].sourceURL=redirect.URL
	p.mu.Unlock()

	req:=httptest.NewRequest(http.MethodGet,tokenURL,nil)
	req.SetPathValue("token",token)
	rec:=httptest.NewRecorder()
	p.ServeHTTP(rec,req)
	if rec.Code!=http.StatusOK || rec.Body.String()!="jpeg-after-redirect" {
		t.Fatalf("redirect response status=%d body=%q",rec.Code,rec.Body.String())
	}
	if finalCalls!=1 {t.Fatalf("final CDN calls=%d, want 1",finalCalls)}
}


type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func imageResponse(req *http.Request, status int, contentType string, body []byte) *http.Response {
	header := make(http.Header)
	header.Set("Content-Type", contentType)
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(string(body))),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

func TestOfficialJPEGVariantURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{
			name: "known byteimg HEIC object",
			raw:  "https://p3-fqnovelpic.byteimg.com/novel-pic/2026/cover.heic~tplv-w640.heic?signature=discarded",
			want: "https://p3-novel.byteimg.com/novel-pic/2026/cover.heic~tplv-shrink:640:0.image",
			ok:   true,
		},
		{
			name: "known fqnovelpic host",
			raw:  "https://static.fqnovelpic.com/novel-pic/cover.heic~tplv-existing.heic",
			want: "https://p3-novel.byteimg.com/novel-pic/cover.heic~tplv-shrink:640:0.image",
			ok:   true,
		},
		{
			name: "ordinary jpeg",
			raw:  "https://p3-novel.byteimg.com/novel-pic/cover.jpg~tplv-cover.jpg",
			ok:   false,
		},
		{
			name: "untrusted domain",
			raw:  "https://notbyteimg.com/novel-pic/cover.heic~tplv-cover.heic",
			ok:   false,
		},
		{
			name: "different path",
			raw:  "https://p3-novel.byteimg.com/other/cover.heic~tplv-cover.heic",
			ok:   false,
		},
		{
			name: "no transformation marker",
			raw:  "https://p3-novel.byteimg.com/novel-pic/cover.heic",
			ok:   false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := officialJPEGVariant(test.raw)
			if ok != test.ok {
				t.Fatalf("ok=%t, want %t; URL=%q", ok, test.ok, got)
			}
			if got != test.want {
				t.Fatalf("URL=%q, want %q", got, test.want)
			}
		})
	}
}

func TestServeHTTPUsesOfficialJPEGVariant(t *testing.T) {
	source := "https://p3-fqnovelpic.byteimg.com/novel-pic/cover.heic~tplv-existing.heic?signature=one"
	p := New()
	tokenURL := p.Register(source)
	if tokenURL == "" {
		t.Fatal("Register rejected eligible image URL")
	}
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	p.validate = func(*url.URL) error { return nil }

	var requested []string
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requested = append(requested, req.URL.String())
		if req.URL.Host != "p3-novel.byteimg.com" {
			t.Fatalf("expected the official JPEG variant first, requested %s", req.URL)
		}
		return imageResponse(req, http.StatusOK, "image/jpeg", jpeg), nil
	})}

	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	wantURL := "https://p3-novel.byteimg.com/novel-pic/cover.heic~tplv-shrink:640:0.image"
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("Content-Type=%q, want image/jpeg", got)
	}
	if rec.Body.String() != string(jpeg) {
		t.Fatalf("body=%v, want JPEG bytes %v", rec.Body.Bytes(), jpeg)
	}
	if len(requested) != 1 || requested[0] != wantURL {
		t.Fatalf("requested URLs=%v, want [%q]", requested, wantURL)
	}
}

func TestServeHTTPTranscodesRealHEICWithBuiltinDecoder(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 241, G: 106, B: 138, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := heic.Encode(&encoded, img, heic.EncodeOptions{Quality: 70}); err != nil {
		t.Fatalf("encode HEIC fixture: %v", err)
	}
	realHEIC := append([]byte(nil), encoded.Bytes()...)
	if cfg, err := heic.DecodeConfig(bytes.NewReader(realHEIC)); err != nil || cfg.Width != 32 || cfg.Height != 32 {
		t.Fatalf("invalid HEIC fixture config=%+v err=%v", cfg, err)
	}

	source := "https://p3-reading-sign.fqnovelpic.com/novel-pic/private.heic?x-signature=redacted"
	p := New()
	tokenURL := p.Register(source)
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	p.validate = func(*url.URL) error { return nil }
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "p3-reading-sign.fqnovelpic.com" {
			return imageResponse(req, http.StatusOK, "image/heic", realHEIC), nil
		}
		return imageResponse(req, http.StatusForbidden, "text/plain", []byte("rendition unavailable")), nil
	})}

	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q; built-in decoder should return JPEG", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("Content-Type=%q, want image/jpeg", got)
	}
	if !hasJPEGSignature(rec.Body.Bytes()) {
		t.Fatal("body does not have a JPEG signature")
	}
	if _, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes())); err != nil {
		t.Fatalf("returned JPEG cannot be decoded: %v", err)
	}
	stats := p.Stats()
	if !stats.HEICConverter.Available || stats.HEICConverter.Tool != "builtin-go-h265" {
		t.Fatalf("built-in HEIC decoder was not reported as ready: %+v", stats.HEICConverter)
	}
}

func TestUnsupportedHEICFailureIsCachedAndClearedWithRAM(t *testing.T) {
	source := "https://p3-reading-sign.fqnovelpic.com/novel-pic/cover~tplv-640.image?signature=one"
	p := New()
	p.validate = func(*url.URL) error { return nil }
	p.heicConverter = func(context.Context, []byte) ([]byte, error) {
		return nil, errors.New("conversion intentionally disabled")
	}
	tokenURL := p.Register(source)
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	item := p.byToken[token]
	calls := 0
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host == "p3-reading-sign.fqnovelpic.com" {
			return imageResponse(req, http.StatusOK, "image/heic", []byte("0000ftypheic")), nil
		}
		return imageResponse(req, http.StatusForbidden, "text/plain", []byte("rendition unavailable")), nil
	})}

	_, _, _, firstErr := p.fetch(context.Background(), item, source)
	if firstErr == nil || !strings.Contains(firstErr.Error(), "browser-compatible") {
		t.Fatalf("first fetch error=%v, want unsupported HEIC failure", firstErr)
	}
	callsAfterFirst := calls
	if callsAfterFirst == 0 {
		t.Fatal("test did not reach the upstream")
	}

	_, _, _, secondErr := p.fetch(context.Background(), item, source)
	if secondErr == nil || secondErr.Error() != firstErr.Error() {
		t.Fatalf("second fetch error=%v, want same cached failure %v", secondErr, firstErr)
	}
	if calls != callsAfterFirst {
		t.Fatalf("negative cache did not suppress repeated CDN requests: calls %d -> %d", callsAfterFirst, calls)
	}

	p.ClearRAM()
	_, _, _, thirdErr := p.fetch(context.Background(), item, source)
	if thirdErr == nil || calls <= callsAfterFirst {
		t.Fatalf("ClearRAM should invalidate negative cache and retry: error=%v calls=%d first_calls=%d", thirdErr, calls, callsAfterFirst)
	}
}

func TestServeHTTPDoesNotReturnUndecodableHEIC(t *testing.T) {
	source := "https://p3-fqnovelpic.byteimg.com/novel-pic/cover.heic~tplv-existing.heic?signature=one"
	p := New()
	p.heicConverter = func(context.Context, []byte) ([]byte, error) {
		return nil, errors.New("conversion intentionally disabled in this test")
	}
	tokenURL := p.Register(source)
	if tokenURL == "" {
		t.Fatal("Register rejected eligible image URL")
	}
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	p.validate = func(*url.URL) error { return nil }

	var requested []string
	originalBytes := []byte("original-heic-bytes")
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requested = append(requested, req.URL.String())
		if req.URL.Host == "p3-novel.byteimg.com" {
			return imageResponse(req, http.StatusOK, "image/jpeg", []byte("not-a-jpeg")), nil
		}
		return imageResponse(req, http.StatusOK, "image/heic", originalBytes), nil
	})}

	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%q, want HTTP 502 instead of an undecodable image", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-BXG-Image-Error"); got != "UNSUPPORTED_FORMAT" {
		t.Fatalf("X-BXG-Image-Error=%q, want UNSUPPORTED_FORMAT", got)
	}
	if len(requested) != 7 ||
		!strings.Contains(requested[0], "p3-novel.byteimg.com") ||
		!strings.Contains(requested[4], "p3-fqnovelpic.byteimg.com") ||
		!strings.Contains(requested[5], "p6-novel.byteimg.com") ||
		!strings.Contains(requested[6], "p9-novel.byteimg.com") {
		t.Fatalf("expected official rendition, alternate suffixes, original fallback, then p6/p9 rescue hosts; got %v", requested)
	}
	if rec.Body.String() == string(originalBytes) {
		t.Fatal("raw HEIC bytes must not be reported as a successful browser image")
	}
}

func TestSniffImageMIMERecognizesHEICAndAVIF(t *testing.T) {
	if got := sniffImageMIME([]byte("0000ftypheic")); got != "image/heic" {
		t.Fatalf("HEIC MIME=%q, want image/heic", got)
	}
	if got := sniffImageMIME([]byte("0000ftypavif")); got != "image/avif" {
		t.Fatalf("AVIF MIME=%q, want image/avif", got)
	}
}

func TestJPEGVariantCandidatesKeepSignedQuery(t *testing.T) {
	candidates := browserImageVariantCandidates("https://static.fqnovelpic.com/novel-pic/cover.heic?signature=keep")
	if len(candidates) != 3 {
		t.Fatalf("candidate count=%d, want 3; got %v", len(candidates), candidates)
	}
	for _, candidate := range candidates {
		u, err := url.Parse(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if u.Query().Get("signature") != "keep" {
			t.Fatalf("candidate dropped signed query: %q", candidate)
		}
	}
}


func TestImageFetchQueueIsBoundedAndCancelable(t *testing.T) {
	p := &Proxy{
		fetchSlots: make(chan struct{}, 1),
		fetchQueue: make(chan struct{}, 1),
	}
	release, err := p.acquireFetchSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	waiting := make(chan error, 1)
	go func() {
		_, err := p.acquireFetchSlot(ctx)
		waiting <- err
	}()
	deadline := time.Now().Add(time.Second)
	for len(p.fetchQueue) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(p.fetchQueue) != 1 {
		t.Fatal("second image request did not enter the bounded wait queue")
	}
	if _, err := p.acquireFetchSlot(context.Background()); !errors.Is(err, errImageQueueFull) {
		t.Fatalf("overflow error = %v, want image queue full", err)
	}
	if err := <-waiting; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled queue waiter error = %v", err)
	}
	if len(p.fetchQueue) != 0 {
		t.Fatal("timed-out image request left a queue token behind")
	}
}

func TestServeHTTPRefetchesLegacyHEICCacheAsJPEG(t *testing.T) {
	for _, cacheKind := range []string{"ram", "disk"} {
		t.Run(cacheKind, func(t *testing.T) {
			p := New()
			p.validate = func(*url.URL) error { return nil }
			source := "https://p3-fqnovelpic.byteimg.com/novel-pic/2026/cover.heic~tplv-w640.heic?signature=legacy"
			tokenURL := p.Register(source)
			token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
			item := p.byToken[token]
			if item == nil {
				t.Fatal("registered image entry is missing")
			}

			legacyHEIC := []byte("0000ftypheic")
			jpeg := []byte{0xff, 0xd8, 0xff, 0xd9, 0x01}
			switch cacheKind {
			case "ram":
				p.cacheRAM(item, legacyHEIC, "image/heic")
			case "disk":
				disk, err := newDiskCache(t.TempDir(), 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				disk.minFree = 0
				p.disk = disk
				if err := disk.store(item.sourceKey, "image/heic", legacyHEIC); err != nil {
					t.Fatal(err)
				}
			}

			var requested []string
			p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requested = append(requested, req.URL.String())
				if req.URL.Host != "p3-novel.byteimg.com" {
					return imageResponse(req, http.StatusOK, "image/heic", legacyHEIC), nil
				}
				return imageResponse(req, http.StatusOK, "image/jpeg", jpeg), nil
			})}

			req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
			req.SetPathValue("token", token)
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%q; old HEIC cache should be refreshed", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
				t.Fatalf("Content-Type=%q, want image/jpeg", got)
			}
			if !bytes.Equal(rec.Body.Bytes(), jpeg) {
				t.Fatalf("body=%v, want JPEG bytes %v", rec.Body.Bytes(), jpeg)
			}
			if len(requested) != 1 || !strings.Contains(requested[0], "p3-novel.byteimg.com") {
				t.Fatalf("requests=%v, want one official JPEG rendition request", requested)
			}
		})
	}
}

func TestBrowserDecodableImageDataRejectsMislabeledHEIC(t *testing.T) {
	body := []byte("0000ftypheic")
	if isBrowserDecodableImageData(body, "image/jpeg") {
		t.Fatal("HEIC file signature must not be trusted when MIME incorrectly says image/jpeg")
	}
}

func TestDiskCacheClearRemovesOnlyManagedFiles(t *testing.T) {
	dir := t.TempDir()
	cache, err := newDiskCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	cache.minFree = 0
	key := strings.Repeat("a", 64)
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
	if err := cache.store(key, "image/jpeg", jpeg); err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(dir, ".image-leftover.tmp")
	if err := os.WriteFile(tempPath, []byte("temporary"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(dir, "keep-me.txt")
	if err := os.WriteFile(unrelated, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, freed, err := cache.clear()
	if err != nil {
		t.Fatal(err)
	}
	if entries != 1 || freed <= 0 {
		t.Fatalf("clear result entries=%d bytes=%d, want one nonempty managed cache entry", entries, freed)
	}
	if bytes, count := cache.stats(); bytes != 0 || count != 0 {
		t.Fatalf("stats after clear = (%d, %d), want (0, 0)", bytes, count)
	}
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatalf("managed temp file still exists or stat error is unexpected: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file was removed: %v", err)
	}
}

func TestClearAllInvalidatesLateFetchCacheWrites(t *testing.T) {
	p := New()
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
	item := &entry{token: "clear-test", sourceKey: strings.Repeat("b", 64), sourceURL: "https://cdn.example/cover.jpg"}
	p.mu.Lock()
	p.byToken[item.token] = item
	generation := p.cacheGeneration
	p.mu.Unlock()
	p.cacheRAM(item, jpeg, "image/jpeg")
	cleared, err := p.ClearAll()
	if err != nil {
		t.Fatal(err)
	}
	if cleared.RAMEntries != 1 || cleared.RAMBytes != int64(len(jpeg)) {
		t.Fatalf("clear result = %+v", cleared)
	}
	if _, _, _, err := p.cacheFetched(item, jpeg, "image/jpeg", generation); err != nil {
		t.Fatal(err)
	}
	stats := p.Stats()
	if stats.RAMEntries != 0 || stats.RAMBytes != 0 {
		t.Fatalf("late fetch repopulated RAM after clear: %+v", stats)
	}
}

func TestSanitizeImageErrorRedactsSignedURL(t *testing.T) {
	input := errors.New("conversion failed for https://p9-reading-sign.fqnovelpic.com/cover.heic?signature=super-secret: no HEIC decoder")
	got := sanitizeImageError(input)
	if strings.Contains(got, "super-secret") || strings.Contains(got, "p9-reading-sign") {
		t.Fatalf("sanitized error leaked signed URL details: %q", got)
	}
	if !strings.Contains(got, "no HEIC decoder") || !strings.Contains(got, "upstream-url-redacted") {
		t.Fatalf("sanitized error lost useful failure detail: %q", got)
	}
}

func TestServeHTTPRecoversHEICFromP9Mirror(t *testing.T) {
	source := "https://p9-reading-sign.fqnovelpic.com/novel-pic/2026/cover.heic~tplv-w640.heic?signature=source-secret"
	p := New()
	p.validate = func(*url.URL) error { return nil }
	p.heicConverter = func(context.Context, []byte) ([]byte, error) {
		return nil, errors.New("p9 mirror should avoid local conversion")
	}
	tokenURL := p.Register(source)
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9, 0x01}
	var requestedHosts []string
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestedHosts = append(requestedHosts, req.URL.Host)
		switch req.URL.Host {
		case "p9-novel.byteimg.com":
			return imageResponse(req, http.StatusOK, "image/jpeg", jpeg), nil
		case "p3-novel.byteimg.com", "p6-novel.byteimg.com":
			return imageResponse(req, http.StatusForbidden, "text/plain", []byte("signed rendition unavailable")), nil
		default:
			return imageResponse(req, http.StatusOK, "image/heic", []byte("0000ftypheic")), nil
		}
	})}
	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("status=%d type=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), jpeg) {
		t.Fatalf("body=%v, want JPEG %v", rec.Body.Bytes(), jpeg)
	}
	if !containsString(requestedHosts, "p9-novel.byteimg.com") {
		t.Fatalf("p9 mirror was not attempted: hosts=%v", requestedHosts)
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestOfficialJPEGVariantSupportsP9Mirror(t *testing.T) {
	raw := "https://p9-reading-sign.fqnovelpic.com/novel-pic/2026/cover~tplv-w640.heic?signature=redacted"
	got, ok := officialJPEGVariantForHost(raw, "p9-novel.byteimg.com", true)
	if !ok {
		t.Fatal("expected p9 official mirror candidate")
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "p9-novel.byteimg.com" || u.RawQuery != "" {
		t.Fatalf("unexpected p9 rendition URL: %q", got)
	}
}

func TestOfficialJPEGVariantSupportsSuffixlessHEICRescue(t *testing.T) {
	raw := "https://p3-reading-sign.fqnovelpic.com/novel-pic/2026/cover~tplv-w640.image?x-signature=secret"
	got, ok := officialJPEGVariantForHost(raw, "p6-novel.byteimg.com", true)
	if !ok {
		t.Fatal("expected suffix-independent HEIC rescue candidate")
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "p6-novel.byteimg.com" {
		t.Fatalf("host=%q, want secondary official host", u.Host)
	}
	if u.RawQuery != "" || strings.Contains(got, "secret") {
		t.Fatalf("rescue URL leaked original signature: %q", got)
	}
	if u.Path != "/novel-pic/2026/cover~tplv-shrink:640:0.image" {
		t.Fatalf("path=%q", u.Path)
	}
}

func TestServeHTTPRecoversSuffixlessHEICFromSecondaryCDN(t *testing.T) {
	source := "https://p3-reading-sign.fqnovelpic.com/novel-pic/2026/cover~tplv-w640.image?x-signature=secret"
	p := New()
	p.validate = func(*url.URL) error { return nil }
	p.heicConverter = func(context.Context, []byte) ([]byte, error) {
		return nil, errors.New("converter should not be reached when CDN rescue works")
	}
	tokenURL := p.Register(source)
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9, 0x01}
	var requested []string
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requested = append(requested, req.URL.String())
		switch req.URL.Host {
		case "p3-reading-sign.fqnovelpic.com":
			return imageResponse(req, http.StatusOK, "image/heic", []byte("0000ftypheic")), nil
		case "p3-novel.byteimg.com":
			return imageResponse(req, http.StatusForbidden, "text/plain", []byte("signed rendition unavailable")), nil
		case "p6-novel.byteimg.com":
			return imageResponse(req, http.StatusOK, "image/jpeg", jpeg), nil
		default:
			return imageResponse(req, http.StatusNotFound, "text/plain", []byte("not found")), nil
		}
	})}

	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("status=%d type=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), jpeg) {
		t.Fatalf("body=%v, want JPEG %v", rec.Body.Bytes(), jpeg)
	}
	if len(requested) != 3 || !strings.Contains(requested[1], "p3-novel.byteimg.com") ||
		!strings.Contains(requested[2], "p6-novel.byteimg.com") {
		t.Fatalf("requests=%v, want original then p3 and p6 rendition attempts", requested)
	}
}

func TestServeHTTPUsesOptionalHEICConverterAfterRenditionsFail(t *testing.T) {
	source := "https://p3-reading-sign.fqnovelpic.com/novel-pic/2026/cover~tplv-w640.image?x-signature=secret"
	p := New()
	p.validate = func(*url.URL) error { return nil }
	p.heicConverter = func(_ context.Context, input []byte) ([]byte, error) {
		if string(input) != "0000ftypheic" {
			t.Fatalf("converter input=%q, want original HEIC body", input)
		}
		return []byte{0xff, 0xd8, 0xff, 0xd9, 0x01}, nil
	}
	tokenURL := p.Register(source)
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9, 0x01}
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "p3-reading-sign.fqnovelpic.com" {
			return imageResponse(req, http.StatusOK, "image/heic", []byte("0000ftypheic")), nil
		}
		return imageResponse(req, http.StatusForbidden, "text/plain", []byte("rendition unavailable")), nil
	})}
	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" ||
		!bytes.Equal(rec.Body.Bytes(), jpeg) {
		t.Fatalf("status=%d type=%q body=%v", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes())
	}
}

func TestBrowserDecodableImageRejectsAVIFForLegacyBrowserCompatibility(t *testing.T) {
	if isBrowserDecodableImage("image/avif") {
		t.Fatal("AVIF must not be returned from the shared cache to older browsers")
	}
	if isBrowserDecodableImageData([]byte("0000ftypavif"), "image/jpeg") {
		t.Fatal("AVIF file signature must not be accepted under a misleading JPEG MIME type")
	}
}

func TestServeHTTPKeepsRAMImageFreshUntilIdleEviction(t *testing.T) {
	p := New()
	p.validate = func(*url.URL) error { return nil }
	tokenURL := p.Register("https://cdn.example/poster.jpg")
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	item := p.byToken[token]
	cached := []byte("previously-cached-image")
	p.cacheRAM(item, cached, "image/jpeg")
	p.mu.Lock()
	item.cachedAt = time.Now().Add(-48 * time.Hour)
	p.mu.Unlock()
	p.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("RAM hit must not contact CDN")
	})}

	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(cached) {
		t.Fatalf("RAM response status=%d body=%q", rec.Code, rec.Body.String())
	}
}


func TestServeHTTPPromotesPersistentImageAfterRAMIdleEviction(t *testing.T) {
	p := New()
	p.validate = func(*url.URL) error { return nil }
	disk, err := newDiskCache(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	p.disk = disk
	disk.minFree = 0
	tokenURL := p.Register("https://cdn.example/poster.jpg")
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	item := p.byToken[token]

	stale := []byte("old-ram-image")
	p.cacheRAM(item, stale, "image/jpeg")
	p.mu.Lock()
	item.lastUsed = time.Now().Add(-8 * 24 * time.Hour)
	// The production cache scans this map periodically rather than on every
	// request; simulate that the idle-prune interval has elapsed.
	p.lastRAMPrune = time.Time{}
	p.mu.Unlock()

	persistent := []byte("disk-cached-image")
	if err := disk.store(item.sourceKey, "image/jpeg", persistent); err != nil {
		t.Fatal(err)
	}
	p.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("CDN should not be contacted while the persistent image is valid")
		return nil, errors.New("unexpected CDN request")
	})}

	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(persistent) {
		t.Fatalf("persistent cache response status=%d body=%q", rec.Code, rec.Body.String())
	}
}


func TestStableImageTokenLoadsPersistentCacheAfterRestart(t *testing.T) {
	dir := t.TempDir()
	disk, err := newDiskCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	disk.minFree = 0
	p := New()
	p.validate = func(*url.URL) error { return nil }
	p.disk = disk
	tokenURL := p.Register("https://cdn.example/poster.jpg?signature=one")
	token := strings.TrimPrefix(tokenURL, "/api/v1/images/")
	item := p.byToken[token]
	if item == nil || token != item.sourceKey[:32] {
		t.Fatalf("token=%q must equal the stable source-key prefix", token)
	}
	want := []byte("persistent-after-restart")
	if err := disk.store(item.sourceKey, "image/jpeg", want); err != nil {
		t.Fatal(err)
	}

	reopened, err := newDiskCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	reopened.minFree = 0
	restarted := New()
	restarted.disk = reopened
	req := httptest.NewRequest(http.MethodGet, tokenURL, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	restarted.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(want) {
		t.Fatalf("restarted response status=%d body=%q", rec.Code, rec.Body.String())
	}
}


func TestPrefetchJSONDownloadsEveryUniqueCoverAndRetriesOnce(t *testing.T) {
	p := New()
	p.validate = func(*url.URL) error { return nil }

	var mu sync.Mutex
	calls := map[string]int{}
	p.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		calls[req.URL.Path]++
		call := calls[req.URL.Path]
		mu.Unlock()
		if req.URL.Path == "/a.jpg" && call == 1 {
			return nil, errors.New("temporary CDN failure")
		}
		return imageResponse(req, http.StatusOK, "image/jpeg", []byte{0xff, 0xd8, 0xff, 0xd9}), nil
	})}

	raw := []byte(`{"items":[{"cover_url":"https://cdn.example/a.jpg?signature=one"},{"cover_url":"https://cdn.example/a.jpg?signature=two"},{"nested":{"thumb_url":"https://cdn.example/b.jpg"}}]}`)
	total, succeeded, failed := p.PrefetchJSON(context.Background(), raw)
	if total != 2 || succeeded != 2 || failed != 0 {
		t.Fatalf("prefetch totals = %d/%d/%d, want 2/2/0", total, succeeded, failed)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls["/a.jpg"] != 2 || calls["/b.jpg"] != 1 {
		t.Fatalf("CDN calls = %#v, want one retry for a.jpg and one fetch for b.jpg", calls)
	}
	stats := p.Stats()
	if stats.RAMEntries != 2 {
		t.Fatalf("RAM cache entries = %d, want 2", stats.RAMEntries)
	}
}
