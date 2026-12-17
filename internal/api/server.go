package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"

	"github.com/xiaobei206/beixiaoguo-web/internal/imageproxy"
	"github.com/xiaobei206/beixiaoguo-web/internal/media"
	"github.com/xiaobei206/beixiaoguo-web/internal/tv"
	"github.com/xiaobei206/beixiaoguo-web/internal/webui"
)

const (
	apiCacheMaxEntries = 4096
	apiCacheMaxBytes   = 64 << 20
	apiRequestTimeout  = 25 * time.Second
	apiUpstreamSlots   = 4
	apiQueueCapacity        = 24
	apiStaleMaxAge           = 7 * 24 * time.Hour
	foregroundPrefetchLimit  = 2
)

type cacheEntry struct {
	data      []byte
	expiresAt time.Time
	createdAt time.Time
}

type Server struct {
	client  *sdk.Client
	media   *media.Service
	images  *imageproxy.Proxy
	tv      *tv.Service
	version string
	logger  *log.Logger
	slots       chan struct{}
	queue       chan struct{}
	prefetchSem chan struct{}
	seq         atomic.Uint64

	cacheMu    sync.Mutex
	apiCache   map[string]cacheEntry
	cacheBytes int

	settings       *settingsStore
	preheatMu      sync.Mutex
	preheat         preheatStatus
	preheatTrigger chan struct{}
	preheatCancel context.CancelFunc
	preheatStopRequested bool
	preheatRateMu  sync.Mutex
	preheatLastCall time.Time

	diagMu     sync.Mutex
	diagEvents []ServerDiagnosticEvent
}

type contextKey uint8

const requestIDKey contextKey = 1

var errSeriesNotFound = errors.New("series not found")

func New(client *sdk.Client, version string, logger *log.Logger) http.Handler {
	return newHandler(client, version, logger, false)
}

// NewWithPreheater starts the idle preheater. Tests and embedded callers can use New to avoid background network work.
func NewWithPreheater(client *sdk.Client, version string, logger *log.Logger) http.Handler {
	return newHandler(client, version, logger, true)
}

func newHandler(client *sdk.Client, version string, logger *log.Logger, startPreheater bool) http.Handler {
	if logger == nil {
		logger = log.Default()
	}
	s := &Server{
		client:    client,
		media:     media.New(client, logger),
		images:    imageproxy.New(logger),
		tv:        tv.New(logger),
		version:   version,
		logger:    logger,
		slots:       make(chan struct{}, apiUpstreamSlots),
		queue:       make(chan struct{}, apiQueueCapacity),
		prefetchSem: make(chan struct{}, foregroundPrefetchLimit),
		apiCache:  make(map[string]cacheEntry),
		settings:  newSettingsStore(logger),
	}
	s.applySettings()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("GET /api/v1/settings", s.handleSettings)
	mux.HandleFunc("PUT /api/v1/settings", s.handleSettings)
	mux.HandleFunc("POST /api/v1/preheat/run", s.preheatRun)
	mux.HandleFunc("POST /api/v1/preheat/stop", s.preheatStop)
	mux.HandleFunc("POST /api/v1/cache/clear", s.clearCache)
	mux.HandleFunc("POST /api/v1/identity/reset", s.resetAnonymousIdentity)
	mux.HandleFunc("POST /api/v1/playback/activity", s.playbackActivity)
	mux.HandleFunc("GET /api/v1/debug/report", s.debugReport)
	mux.HandleFunc("GET /api/v1/debug/images", s.debugImages)
	mux.HandleFunc("POST /api/v1/debug/clear", s.clearDebug)
	mux.HandleFunc("GET /api/v1/discover", s.discover)
	mux.HandleFunc("GET /api/v1/search", s.search)
	mux.HandleFunc("GET /api/v1/suggest", s.suggest)
	mux.HandleFunc("GET /api/v1/hot-search", s.hotSearch)
	mux.HandleFunc("GET /api/v1/new-releases", s.newReleases)
	mux.HandleFunc("GET /api/v1/rank", s.shortRank)
	mux.HandleFunc("GET /api/v1/series/{id}", s.series)
	mux.HandleFunc("GET /api/v1/series/{id}/detail", s.seriesDetail)
	mux.HandleFunc("GET /api/v1/series/{id}/episodes", s.episodes)
	mux.HandleFunc("GET /api/v1/series/{id}/seasons", s.seasons)
	mux.HandleFunc("GET /api/v1/play/{episodeID}", s.play)
	mux.Handle("GET /api/v1/media/{token}", s.media)
	mux.Handle("GET /api/v1/images/{token}", s.images)
	mux.HandleFunc("GET /api/v1/tv/devices", s.tvDevices)
	mux.HandleFunc("POST /api/v1/tv/handoff", s.tvHandoff)
	mux.Handle("/", webui.Handler())

	handler := s.middleware(mux)
	if startPreheater {
		s.startPreheater()
	}
	return handler
}

func isCrossSiteMutation(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if site == "cross-site" {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return site == "same-site"
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.Opaque != "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return true
	}
	if !strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if r.TLS != nil {
		return !strings.EqualFold(u.Scheme, "https")
	}
	return !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := fmt.Sprintf("bxg-%08d", s.seq.Add(1))
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey, id))

		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: data:; media-src 'self' https: blob:; style-src 'self'; script-src 'self' 'wasm-unsafe-eval'; connect-src 'self' https:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'")

		if isCrossSiteMutation(r) {
			writeError(w, http.StatusForbidden, "CROSS_SITE_FORBIDDEN", "已拒绝跨站修改请求", id)
			return
		}

		started := time.Now()
		var capture *diagnosticResponseWriter
		streaming := strings.HasPrefix(r.URL.Path, "/api/v1/media/") || strings.HasPrefix(r.URL.Path, "/api/v1/images/")
		if s.settings != nil && s.settings.Get().DebugEnabled && !streaming {
			capture = &diagnosticResponseWriter{ResponseWriter: w, status: http.StatusOK}
			w = capture
		}
		next.ServeHTTP(w, r)
		if capture != nil { s.recordHTTPDebug(r, id, started, capture) }
		path := r.URL.Path
		switch {
		case strings.HasPrefix(path, "/api/v1/media/"):
			path = "/api/v1/media/:token"
		case strings.HasPrefix(path, "/api/v1/images/"):
			path = "/api/v1/images/:token"
		}
		s.logger.Printf("http request_id=%s method=%s path=%q duration_ms=%d", id, r.Method, path, time.Since(started).Milliseconds())
	})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, settingsResponse(s))
	case http.MethodPut:
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		var next RuntimeSettings
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&next); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_SETTINGS", "设置格式无效", "")
			return
		}
		updated, err := s.settings.Update(next)
		if err != nil {
			s.logger.Printf("settings save failed error=%v", err)
			writeError(w, http.StatusInternalServerError, "SETTINGS_SAVE_FAILED", "设置保存失败，请检查 /opt 空间", "")
			return
		}
		s.applySettings()
		if !updated.PreheatEnabled {
			s.updatePreheat(func(st *preheatStatus) { if st.Running { st.Phase = "正在停止" } })
		}
		writeJSON(w, http.StatusOK, settingsResponse(s))
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) clearAPICache() (entries int, freedBytes int) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	entries, freedBytes = len(s.apiCache), s.cacheBytes
	s.apiCache = make(map[string]cacheEntry)
	s.cacheBytes = 0
	return entries, freedBytes
}

func (s *Server) clearCache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	var input struct {
		Scope string `json:"scope"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_CACHE_CLEAR", "清理缓存参数无效", "")
		return
	}
	scope := strings.ToLower(strings.TrimSpace(input.Scope))
	switch scope {
	case "images_ram", "images_disk", "images_all", "api", "all":
	default:
		writeError(w, http.StatusBadRequest, "INVALID_CACHE_SCOPE", "不支持的清理范围："+scope, "")
		return
	}

	// Maintenance should not be immediately undone by the idle image preheater.
	if scope != "api" {
		s.stopPreheatForMaintenance()
	}
	result := map[string]any{"scope": scope}
	var clearErr error
	switch scope {
	case "images_ram":
		if s.images != nil {
			result["images"] = s.images.ClearRAM()
		}
	case "images_disk":
		if s.images != nil {
			cleared, err := s.images.ClearDisk()
			result["images"], clearErr = cleared, err
		}
	case "images_all":
		if s.images != nil {
			cleared, err := s.images.ClearAll()
			result["images"], clearErr = cleared, err
		}
	case "api":
		entries, freed := s.clearAPICache()
		result["api_entries"], result["api_bytes"] = entries, freed
	case "all":
		if s.images != nil {
			cleared, err := s.images.ClearAll()
			result["images"], clearErr = cleared, err
		}
		entries, freed := s.clearAPICache()
		result["api_entries"], result["api_bytes"] = entries, freed
	}
	if clearErr != nil {
		result["partial"] = true
		s.recordDebugEvent("cache", "cache.clear-partial", "error", map[string]any{"scope": scope, "error": clearErr.Error()})
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": map[string]any{"code": "CACHE_CLEAR_FAILED", "message": "缓存已部分清理，但有闪存文件无法删除；请检查目录权限"},
			"cleared": result,
		})
		return
	}
	s.recordDebugEvent("cache", "cache.cleared", "info", result)
	response := settingsResponse(s)
	response["cleared"] = result
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) resetAnonymousIdentity(w http.ResponseWriter, r *http.Request) {
	if err := s.client.ResetDevice(r.Context()); err != nil {
		s.logger.Printf("manual anonymous identity reset failed scope=n1-service-process error_type=%T", err)
		writeError(w, http.StatusBadGateway, "IDENTITY_RESET_FAILED",
			"匿名身份更换失败；SDK 已尝试保留原身份，请检查网络后重试。", "")
		return
	}
	s.logger.Print("manual anonymous identity reset succeeded scope=n1-service-process")
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"scope": "n1-service-process",
		"message": "已更换当前 N1 服务进程的匿名身份；连接到此进程的其他浏览器也会使用新身份。",
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	s.cacheMu.Lock()
	apiEntries, apiBytes := len(s.apiCache), s.cacheBytes
	s.cacheMu.Unlock()

	imageStats := imageproxy.CacheStats{}
	if s.images != nil {
		imageStats = s.images.Stats()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"name": "贝小果",
		"version": s.version,
		"runtime": "go",
		"debug_enabled": s.settings.Get().DebugEnabled,
		"cache": map[string]any{
			"api_entries": apiEntries,
			"api_bytes": apiBytes,
			"api_limit_bytes": s.settings.Get().APIRAMMiB << 20,
			"api_limit_entries": s.settings.Get().APIMaxEntries,
			"image_ram_entries": imageStats.RAMEntries,
			"image_ram_bytes": imageStats.RAMBytes,
			"image_ram_limit_bytes": imageStats.RAMLimitBytes,
			"image_disk_entries": imageStats.DiskEntries,
			"image_disk_bytes": imageStats.DiskBytes,
			"image_disk_limit_bytes": imageStats.DiskLimitBytes,
			"image_disk_free_bytes": imageStats.DiskFreeBytes,
			"heic_converter": imageStats.HEICConverter,
		},
		"upstream_queue": map[string]any{
			"active": len(s.slots),
			"queued": len(s.queue),
			"capacity": cap(s.queue),
		},
		"image_queue": map[string]any{
			"active": imageStats.FetchActive,
			"queued": imageStats.FetchQueued,
			"capacity": imageStats.FetchQueueCapacity,
		},
		"preheat": s.preheatSnapshot(),
	})
}

func (s *Server) discover(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.run(w, r, "discover", func(ctx context.Context) (any, error) {
		return s.client.Discover(ctx, sdk.DiscoverOptions{
			Channel: strings.TrimSpace(q.Get("channel")),
			Cursor:  strings.TrimSpace(q.Get("cursor")),
		})
	})
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	filterType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	if q == "" || len([]rune(q)) > 100 {
		writeError(w, http.StatusBadRequest, "INVALID_QUERY", "请输入 1 到 100 个字符的搜索词", "")
		return
	}
	filters, err := searchFiltersForType(filterType)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_FILTER", err.Error(), "")
		return
	}
	s.run(w, r, "search", func(ctx context.Context) (any, error) {
		return s.client.Search(ctx, q, sdk.SearchOptions{
			Cursor: cursor, PageSize: 20, Filters: filters,
		})
	})
}

func searchFiltersForType(kind string) ([]string, error) {
	switch kind {
	case "", "all":
		return nil, nil
	case "short":
		return []string{sdk.SearchFilterShortPlay}, nil
	case "comic":
		return []string{sdk.SearchFilterComic}, nil
	case "ai":
		return []string{sdk.SearchFilterAIComic}, nil
	case "film":
		return []string{sdk.SearchFilterFilm}, nil
	case "unwatched":
		return []string{sdk.SearchFilterUnwatched}, nil
	default:
		return nil, fmt.Errorf("不支持的搜索筛选：%s", kind)
	}
}

func (s *Server) suggest(w http.ResponseWriter, r *http.Request) {
	prefix := strings.TrimSpace(r.URL.Query().Get("q"))
	if prefix == "" || len([]rune(prefix)) > 60 {
		writeError(w, http.StatusBadRequest, "INVALID_QUERY", "请输入搜索前缀", "")
		return
	}
	s.run(w, r, "suggest", func(ctx context.Context) (any, error) {
		return s.client.Suggest(ctx, prefix)
	})
}

func (s *Server) hotSearch(w http.ResponseWriter, r *http.Request) {
	s.run(w, r, "hot-search", func(ctx context.Context) (any, error) {
		return s.client.HotSearch(ctx)
	})
}

func (s *Server) newReleases(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.run(w, r, "new-releases", func(ctx context.Context) (any, error) {
		return s.client.NewReleases(ctx, sdk.NewReleaseQuery{
			Date:   strings.TrimSpace(q.Get("date")),
			Cursor: strings.TrimSpace(q.Get("cursor")),
		})
	})
}

func (s *Server) shortRank(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := sdk.ShortRankQuery{
		Content: strings.TrimSpace(q.Get("content")),
		Board:   strings.TrimSpace(q.Get("board")),
		Cursor:  strings.TrimSpace(q.Get("cursor")),
	}
	s.run(w, r, "short-rank", func(ctx context.Context) (any, error) {
		return s.client.ShortRank(ctx, query)
	})
}

func (s *Server) series(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "缺少短剧 ID", "")
		return
	}
	s.run(w, r, "series", func(ctx context.Context) (any, error) {
		return s.client.GetSeries(ctx, id)
	})
}

func (s *Server) seriesDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "缺少短剧 ID", "")
		return
	}
	s.run(w, r, "series-detail", func(ctx context.Context) (any, error) {
		return loadSeriesDetail(ctx, id, s.client.GetSeries, s.client.ListEpisodes)
	})
}


func loadSeriesDetail(
	ctx context.Context,
	id string,
	getSeries func(context.Context, string) (*model.Series, error),
	listEpisodes func(context.Context, string, sdk.EpisodeOptions) (*sdk.Page[model.Episode], error),
) (map[string]any, error) {
	series, err := getSeries(ctx, id)
	if err != nil {
		return nil, err
	}
	if series == nil {
		return nil, errSeriesNotFound
	}

	var episodes []model.Episode
	page, episodesErr := listEpisodes(ctx, id, sdk.EpisodeOptions{})
	if episodesErr != nil && !errors.Is(episodesErr, sdk.ErrAnonymousLimited) {
		return nil, episodesErr
	}
	if episodesErr == nil && page != nil {
		episodes = page.Items
	}
	if episodes == nil {
		episodes = []model.Episode{}
	}
	return map[string]any{"series": series, "episodes": episodes}, nil
}

func (s *Server) episodes(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "缺少短剧 ID", "")
		return
	}
	s.run(w, r, "episodes", func(ctx context.Context) (any, error) {
		return s.client.ListEpisodes(ctx, id, sdk.EpisodeOptions{})
	})
}

func (s *Server) seasons(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "缺少短剧 ID", "")
		return
	}
	s.run(w, r, "seasons", func(ctx context.Context) (any, error) {
		return s.client.Seasons(ctx, id)
	})
}

func (s *Server) play(w http.ResponseWriter, r *http.Request) {
	episodeID := strings.TrimSpace(r.PathValue("episodeID"))
	quality := strings.TrimSpace(r.URL.Query().Get("quality"))
	transport := strings.TrimSpace(r.URL.Query().Get("transport"))
	prewarm := strings.TrimSpace(r.URL.Query().Get("prewarm")) == "1"
	if episodeID == "" || len(episodeID) > 128 {
		writeError(w, http.StatusBadRequest, "INVALID_EPISODE", "缺少有效的分集 ID", "")
		return
	}
	if transport != "" && transport != "proxy" && transport != "route-b" {
		writeError(w, http.StatusBadRequest, "INVALID_PLAYBACK_TRANSPORT", "不支持的播放路线", "")
		return
	}
	// Playback responses may include expiring upstream URLs; Route B responses
	// additionally include a ClearKey only for the explicit direct-playback request.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	s.run(w, r, "play", func(ctx context.Context) (any, error) {
		var result any
		var err error
		if transport == "route-b" {
			result, err = s.media.PrepareRouteB(ctx, episodeID, quality)
		} else if prewarm {
			result, err = s.media.PrepareProxyPrewarm(ctx, episodeID, quality)
		} else {
			result, err = s.media.Prepare(ctx, episodeID, quality)
		}
		if err != nil {
			s.recordDebugEvent("playback", "play.prepare.failed", "error", map[string]any{"episode_id": episodeID, "quality_requested": quality, "transport": transport, "prewarm": prewarm, "error_type": fmt.Sprintf("%T", err)})
			return nil, err
		}
		detail := map[string]any{"episode_id": episodeID, "quality_requested": quality, "transport": transport, "prewarm": prewarm, "resolved": true}
		if info, ok := result.(*media.PlayInfo); ok && info != nil {
			detail["protected"] = info.Protected
			detail["quality_selected"] = info.Quality
			detail["codec"] = info.Codec
			detail["width"] = info.Width
			detail["height"] = info.Height
			detail["backup_source_count"] = len(info.BackupSources)
			if info.Source != "" {
				detail["source_url"] = "[redacted]"
			}
		}
		s.recordDebugEvent("playback", "play.prepare.ok", "info", detail)
		return result, nil
	})
}

func (s *Server) playbackActivity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	var request struct {
		ClientID string `json:"client_id"`
		Playing  bool   `json:"playing"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || strings.TrimSpace(request.ClientID) == "" || len(request.ClientID) > 96 {
		writeError(w, http.StatusBadRequest, "INVALID_PLAYBACK_ACTIVITY", "播放状态参数无效", "")
		return
	}
	s.media.SetPlaybackState(request.ClientID, request.Playing)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "playing": request.Playing})
}

func (s *Server) tvDevices(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	devices, err := s.tv.Discover(ctx, 3200*time.Millisecond)
	if err != nil {
		id, _ := r.Context().Value(requestIDKey).(string)
		s.logger.Printf("tv discovery request_id=%s error=%v",id,err)
		writeError(w, http.StatusServiceUnavailable, "TV_DISCOVERY_FAILED", "N1 局域网电视搜索失败："+err.Error(), id)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devices})
}

func (s *Server) tvHandoff(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var request tv.HandoffRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_HANDOFF", "投屏参数格式无效", "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 42*time.Second)
	defer cancel()
	result, err := s.tv.Handoff(ctx, request)
	if err != nil {
		writeError(w, http.StatusBadGateway, "TV_HANDOFF_FAILED", err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func acquireRequestQueue(ctx context.Context, queue chan struct{}) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case queue <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	default:
		return false
	}
}

func acquireRequestSlot(ctx context.Context, slots chan struct{}) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) run(w http.ResponseWriter, r *http.Request, operation string, call func(context.Context) (any, error)) {
	cacheKey := operation + ":" + canonicalRequestURI(r.URL)
	var stale []byte
	if ttl := cacheTTL(operation); ttl > 0 {
		if cached, ok := s.getCached(cacheKey); ok {
			s.writePayload(w, cached)
			return
		}
		stale, _ = s.getStaleCached(cacheKey)
	}

	ctx, cancel := context.WithTimeout(r.Context(), apiRequestTimeout)
	defer cancel()

	// Admit only a bounded number of waiters. Cancelled and obsolete browser
	// requests leave the queue immediately instead of accumulating goroutines.
	if !acquireRequestQueue(ctx, s.queue) {
		if r.Context().Err() != nil {
			return
		}
		id, _ := r.Context().Value(requestIDKey).(string)
		w.Header().Set("Retry-After", "2")
		s.logger.Printf("upstream queue full request_id=%s operation=%s", id, operation)
		writeError(w, http.StatusServiceUnavailable, "REQUEST_QUEUE_FULL", "片库请求较多，触发了保护限流，稍后会自动重试", id)
		return
	}

	// Include semaphore wait time in the request deadline. Queue admission is
	// released as soon as a worker slot is acquired.
	if !acquireRequestSlot(ctx, s.slots) {
		<-s.queue
		if r.Context().Err() != nil {
			return
		}
		id, _ := r.Context().Value(requestIDKey).(string)
		s.logger.Printf("upstream queue timeout request_id=%s operation=%s", id, operation)
		writeError(w, http.StatusGatewayTimeout, "REQUEST_QUEUE_TIMEOUT", "目录请求排队超时，请稍后刷新重试", id)
		return
	}
	<-s.queue
	defer func() { <-s.slots }()

	result, err := call(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
			return
		}
		if len(stale) > 0 {
			s.logger.Printf("serving stale API cache operation=%s", operation)
			s.writeOperationPayload(w, operation, stale)
			return
		}
		id, _ := r.Context().Value(requestIDKey).(string)
		status, code, message := http.StatusBadGateway, "UPSTREAM_ERROR", "片库请求失败，请稍后重试"
		switch {
		case errors.Is(err, errSeriesNotFound):
			status, code, message = http.StatusNotFound, "SERIES_NOT_FOUND", "作品不存在或暂不可用"
		case errors.Is(err, context.DeadlineExceeded):
			status, code, message = http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "片库响应超时，请稍后重试"
		case errors.Is(err, media.ErrUnsupportedStream):
			status, code, message = http.StatusNotImplemented, "UNSUPPORTED_STREAM", "当前仅支持单文件 MP4；分段视频暂不支持"
		case strings.Contains(err.Error(), "requested quality"):
			status, code, message = http.StatusBadRequest, "QUALITY_UNAVAILABLE", "该清晰度暂不可用"
		}
		s.logger.Printf("upstream request_id=%s operation=%s error_type=%T error=%v", id, operation, err, err)
		writeError(w, status, code, message, id)
		return
	}

	raw, err := json.Marshal(result)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ENCODE_FAILED", "片库响应无法编码", "")
		return
	}
	if ttl := cacheTTL(operation); ttl > 0 {
		s.storeCached(cacheKey, raw, ttl)
	}
	s.writeOperationPayload(w, operation, raw)
}

func cacheTTL(operation string) time.Duration {
	switch operation {
	case "discover", "new-releases":
		return 70 * time.Minute
	case "rank", "short-rank":
		return 40 * time.Minute
	case "search":
		return 6 * time.Hour
	case "hot-search":
		return 30 * time.Minute
	case "series", "series-detail", "seasons":
		return 24 * time.Hour
	case "episodes":
		return 12 * time.Hour
	case "suggest":
		return 24 * time.Hour
	default:
		return 0
	}
}

func (s *Server) getCached(key string) ([]byte, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	item, ok := s.apiCache[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(item.expiresAt) {
		return nil, false
	}
	return item.data, true
}

func (s *Server) getStaleCached(key string) ([]byte, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	item, ok := s.apiCache[key]
	if !ok || len(item.data) == 0 {
		return nil, false
	}
	if time.Since(item.expiresAt) > apiStaleMaxAge {
		s.cacheBytes -= len(item.data)
		delete(s.apiCache, key)
		if s.cacheBytes < 0 {
			s.cacheBytes = 0
		}
		return nil, false
	}
	return item.data, true
}

func canonicalRequestURI(u *url.URL) string {
	if u == nil {
		return ""
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	encoded := u.Query().Encode()
	if encoded == "" {
		return path
	}
	return path + "?" + encoded
}

func (s *Server) evictOneCacheEntryLocked(now time.Time) bool {
	var expiredKey string
	var oldestExpired time.Time
	var activeKey string
	var oldestActive time.Time
	for existingKey, item := range s.apiCache {
		if now.After(item.expiresAt) {
			if expiredKey == "" || item.createdAt.Before(oldestExpired) {
				expiredKey, oldestExpired = existingKey, item.createdAt
			}
			continue
		}
		if activeKey == "" || item.createdAt.Before(oldestActive) {
			activeKey, oldestActive = existingKey, item.createdAt
		}
	}
	victim := expiredKey
	if victim == "" {
		victim = activeKey
	}
	if victim == "" {
		return false
	}
	s.cacheBytes -= len(s.apiCache[victim].data)
	delete(s.apiCache, victim)
	if s.cacheBytes < 0 {
		s.cacheBytes = 0
	}
	return true
}

func (s *Server) storeCached(key string, data []byte, ttl time.Duration) {
	if len(data) == 0 {
		return
	}
	settings := defaultRuntimeSettings()
	if s.settings != nil {
		settings = s.settings.Get()
	}
	maxBytes := settings.APIRAMMiB << 20
	maxEntries := settings.APIMaxEntries
	if maxBytes <= 0 || maxEntries <= 0 || len(data) > maxBytes/2 {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	now := time.Now()
	// Preserve recent expired values for stale-on-error fallback. Only remove
	// entries after a hard retention cap or when capacity pressure requires it.
	for existingKey, item := range s.apiCache {
		if now.Sub(item.expiresAt) > apiStaleMaxAge {
			s.cacheBytes -= len(item.data)
			delete(s.apiCache, existingKey)
		}
	}
	if previous, ok := s.apiCache[key]; ok {
		s.cacheBytes -= len(previous.data)
		delete(s.apiCache, key)
	}
	for len(s.apiCache) >= maxEntries || s.cacheBytes+len(data) > maxBytes {
		if !s.evictOneCacheEntryLocked(now) {
			break
		}
	}
	if len(s.apiCache) >= maxEntries || s.cacheBytes+len(data) > maxBytes {
		return
	}
	copyOfData := append([]byte(nil), data...)
	s.apiCache[key] = cacheEntry{data: copyOfData, expiresAt: now.Add(ttl), createdAt: now}
	s.cacheBytes += len(copyOfData)
}

func shouldPrefetchForegroundImages(operation string) bool {
	switch operation {
	case "discover", "search", "rank", "short-rank", "new-releases", "hot-search":
		return true
	default:
		return false
	}
}

// writeOperationPayload starts full-speed cover prefetch for user-requested
// catalogue pages. The HTTP response is not delayed by image downloads.
func (s *Server) writeOperationPayload(w http.ResponseWriter, operation string, raw []byte) {
	if s.images != nil && s.prefetchSem != nil && shouldPrefetchForegroundImages(operation) && len(raw) > 0 {
		select {
		case s.prefetchSem <- struct{}{}:
			payload := append([]byte(nil), raw...)
			go func() {
				defer func() { <-s.prefetchSem }()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				total, succeeded, failed := s.images.PrefetchJSON(ctx, payload)
				if total > 0 {
					s.logger.Printf("foreground image prefetch operation=%s total=%d succeeded=%d failed=%d",
						operation, total, succeeded, failed)
				}
			}()
		default:
			// Skip speculative work when another foreground prefetch is active.
		}
	}
	s.writePayload(w, raw)
}

func (s *Server) writePayload(w http.ResponseWriter, raw []byte) {
	if s.images != nil {
		if rewritten, err := s.images.RewriteJSON(raw); err == nil {
			raw = rewritten
		} else {
			s.logger.Printf("image URL rewrite failed: %T", err)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message, requestID string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code": code, "message": message, "request_id": requestID,
		},
	})
}

