package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"

	"github.com/xiaobei206/beixiaoguo-web/internal/cenc"
)

const (
	probeSize          = int64(64 << 10)
	maxSessions        = 12
	sessionLifetime    = 45 * time.Minute
	maxMediaStreams    = 6
	maxRangeChunkBytes = int64(4 << 20)
	streamBuffer       = 64 << 10
)

type PlayInfo struct {
	EpisodeID       string          `json:"episode_id"`
	Source          string          `json:"src"`
	BackupSources   []string        `json:"backup_sources,omitempty"`
	Quality         string          `json:"quality,omitempty"`
	Codec           string          `json:"codec,omitempty"`
	Width           int             `json:"width,omitempty"`
	Height          int             `json:"height,omitempty"`
	DurationSeconds int             `json:"duration_seconds,omitempty"`
	Available       []QualityOption `json:"available_qualities"`
	Protected       bool            `json:"protected"`
	ExpiresAt       time.Time       `json:"expires_at"`
	ClearKeyHex     string          `json:"clear_key_hex,omitempty"`
	ExpiresAtUnix   int64           `json:"expires_at_unix,omitempty"`
}

type QualityOption struct {
	Label  string `json:"label"`
	Codec  string `json:"codec,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

type Service struct {
	client      *sdk.Client
	httpClient  *http.Client
	logger      *log.Logger
	validateURL func(*url.URL) error

	mu                 sync.Mutex
	sessions           map[string]*playbackSession
	streams            chan struct{}
	prewarmSlots       chan struct{}
	playingClients     map[string]time.Time
	activeStreams      int
	lastStreamActivity time.Time
	idleGrace          time.Duration
}

type playbackSession struct {
	episodeID string
	sources   []string
	key       []byte
	protected bool
	quality   string
	expiresAt time.Time

	mu       sync.Mutex
	prepared bool
	size     int64
	layout   *cenc.Layout
}

type resolvedPlayback struct {
	episodeID       string
	sources         []string
	key             []byte
	protected       bool
	quality         string
	codec           string
	width           int
	height          int
	durationSeconds int
	available       []QualityOption
	expiresAt       time.Time
}

type byteRange struct {
	start int64
	end   int64
}

var (
	ErrUnsupportedStream = errors.New("media: only progressive MP4 streams are supported")
	ErrInvalidRange      = errors.New("media: invalid byte range")
	ErrRangeUnsatisfied  = errors.New("media: byte range is not satisfiable")
)

func New(client *sdk.Client, logger *log.Logger) *Service {
	if logger == nil {
		logger = log.Default()
	}
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   6,
		MaxConnsPerHost:       8,
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext:           safeDialContext(&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}),
	}
	return &Service{
		client:      client,
		httpClient:  &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }},
		logger:      logger,
		validateURL: validatePublicURL,
		sessions:       make(map[string]*playbackSession),
		streams:        make(chan struct{}, maxMediaStreams),
		prewarmSlots:   make(chan struct{}, 2),
		playingClients: make(map[string]time.Time),
		idleGrace:      3 * time.Minute,
	}
}

// Prepare resolves an episode's playback model and returns a same-origin media URL.
// CDN URLs and CENC key material remain server-side.
// Prepare resolves playback and keeps the CDN URL and CENC key server-side.
func (s *Service) Prepare(ctx context.Context, episodeID, quality string) (*PlayInfo, error) {
	resolved, err := s.resolvePlayback(ctx, episodeID, quality)
	if err != nil {
		return nil, err
	}
	return s.createProxyPlayback(resolved)
}


// PrepareProxyPrewarm resolves an ordinary proxy session and warms its MP4/CENC
// layout in a bounded background task. It never stores full media bodies.
func (s *Service) PrepareProxyPrewarm(ctx context.Context, episodeID, quality string) (*PlayInfo, error) {
	info, err := s.Prepare(ctx, episodeID, quality)
	if err != nil {
		return nil, err
	}
	token := strings.TrimPrefix(info.Source, "/api/v1/media/")
	if token == "" || token == info.Source || s.prewarmSlots == nil {
		return info, nil
	}
	session := s.session(token)
	if session == nil {
		return info, nil
	}
	select {
	case s.prewarmSlots <- struct{}{}:
		go func() {
			defer func() { <-s.prewarmSlots }()
			prewarmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if prepareErr := session.prepare(prewarmCtx, s); prepareErr != nil {
				s.logger.Printf("media prewarm episode=%s error_type=%T", session.episodeID, prepareErr)
			}
		}()
	default:
		// Prewarming is opportunistic; playback can still prepare on demand.
	}
	return info, nil
}

// PrepareRouteB exposes a validated, short-lived CDN URL and CENC key only
// when the browser explicitly selects the Route B transport.
func (s *Service) PrepareRouteB(ctx context.Context, episodeID, quality string) (*PlayInfo, error) {
	resolved, err := s.resolvePlayback(ctx, episodeID, quality)
	if err != nil {
		return nil, err
	}
	if !resolved.protected {
		// Clear MP4 does not use the CENC/WASM pipeline. Preserve the existing
		// N1 proxy route for unprotected streams.
		return s.createProxyPlayback(resolved)
	}
	if len(resolved.key) != 16 || len(resolved.sources) == 0 {
		clearBytes(resolved.key)
		return nil, fmt.Errorf("Route B requires a validated source and a 16-byte CENC key")
	}
	keyHex := hex.EncodeToString(resolved.key)
	clearBytes(resolved.key)
	var backups []string
	if len(resolved.sources) > 1 {
		backups = append([]string(nil), resolved.sources[1:]...)
	}
	return &PlayInfo{
		EpisodeID:       resolved.episodeID,
		Source:          resolved.sources[0],
		BackupSources:   backups,
		Quality:         resolved.quality,
		Codec:           resolved.codec,
		Width:           resolved.width,
		Height:          resolved.height,
		DurationSeconds: resolved.durationSeconds,
		Available:       resolved.available,
		Protected:       true,
		ExpiresAt:       resolved.expiresAt,
		ClearKeyHex:     keyHex,
		ExpiresAtUnix:   resolved.expiresAt.Unix(),
	}, nil
}

func (s *Service) resolvePlayback(ctx context.Context, episodeID, quality string) (_ *resolvedPlayback, err error) {
	episodeID = strings.TrimSpace(episodeID)
	if episodeID == "" || len(episodeID) > 128 {
		return nil, fmt.Errorf("invalid episode ID")
	}
	pb, err := s.client.ResolvePlayback(ctx, episodeID, sdk.PlaybackOptions{})
	if err != nil && !errors.Is(err, sdk.ErrDRMProtected) {
		return nil, err
	}
	if pb == nil || len(pb.Streams) == 0 {
		return nil, fmt.Errorf("playback model contains no streams")
	}

	stream, available, err := chooseStream(pb.Streams, quality)
	if err != nil {
		return nil, err
	}
	if stream.HLS || stream.Dash || pb.AudioURL != "" {
		return nil, ErrUnsupportedStream
	}
	protected := pb.Protected || stream.Protected
	if protected && stream.Encryption != "" && !strings.EqualFold(stream.Encryption, "cenc-aes-ctr") {
		return nil, fmt.Errorf("%w: unsupported encryption %q", ErrUnsupportedStream, stream.Encryption)
	}

	var key []byte
	defer func() {
		if err != nil {
			clearBytes(key)
		}
	}()
	if protected {
		contentKey, keyErr := sdk.ContentKey(pb)
		if keyErr != nil {
			return nil, fmt.Errorf("derive CENC content key: %w", keyErr)
		}
		key, err = hex.DecodeString(contentKey.Hex)
		if err != nil || len(key) != 16 {
			return nil, fmt.Errorf("SDK returned an invalid CENC content key")
		}
	}

	sources := make([]string, 0, 2)
	for _, raw := range []string{stream.URL, stream.BackupURL} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if _, err := s.parseSourceURL(raw); err != nil {
			continue
		}
		duplicate := false
		for _, old := range sources {
			if old == raw {
				duplicate = true
				break
			}
		}
		if !duplicate {
			sources = append(sources, raw)
		}
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("no permitted HTTPS MP4 source was returned")
	}

	expires := time.Now().Add(sessionLifetime)
	if pb.ExpiresAt > 0 {
		upstreamExpiry := time.Unix(pb.ExpiresAt, 0)
		if upstreamExpiry.Before(expires) {
			expires = upstreamExpiry
		}
	}
	if time.Until(expires) < time.Minute {
		return nil, fmt.Errorf("playback address is too close to expiry; retry playback")
	}

	return &resolvedPlayback{
		episodeID:       episodeID,
		sources:         sources,
		key:             key,
		protected:       protected,
		quality:         streamLabel(stream),
		codec:           stream.Codec,
		width:           stream.Width,
		height:          stream.Height,
		durationSeconds: pb.DurationSeconds,
		available:       available,
		expiresAt:       expires,
	}, nil
}

func (s *Service) createProxyPlayback(resolved *resolvedPlayback) (*PlayInfo, error) {
	tokenBytes := make([]byte, 24)
	if _, err := rand.Read(tokenBytes); err != nil {
		clearBytes(resolved.key)
		return nil, fmt.Errorf("create media session: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)
	session := &playbackSession{
		episodeID: resolved.episodeID,
		sources:   resolved.sources,
		key:       resolved.key,
		protected: resolved.protected,
		quality:   resolved.quality,
		expiresAt: resolved.expiresAt,
	}
	s.storeSession(token, session)

	return &PlayInfo{
		EpisodeID:       resolved.episodeID,
		Source:          "/api/v1/media/" + token,
		Quality:         resolved.quality,
		Codec:           resolved.codec,
		Width:           resolved.width,
		Height:          resolved.height,
		DurationSeconds: resolved.durationSeconds,
		Available:       resolved.available,
		Protected:       resolved.protected,
		ExpiresAt:       resolved.expiresAt,
	}, nil
}

func clearBytes(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

func parseRequestedHeight(requested string) int {
	clean := strings.TrimSpace(strings.ToLower(requested))
	clean = strings.TrimSuffix(clean, "p")
	if clean == "" {
		return 0
	}
	height := 0
	for _, r := range clean {
		if r < '0' || r > '9' {
			return 0
		}
		height = height*10 + int(r-'0')
	}
	return height
}

func chooseStream(streams []model.Stream, requested string) (model.Stream, []QualityOption, error) {
	usable := make([]model.Stream, 0, len(streams))
	for _, stream := range streams {
		if stream.URL == "" || stream.HLS || stream.Dash {
			continue
		}
		usable = append(usable, stream)
	}
	if len(usable) == 0 {
		return model.Stream{}, nil, ErrUnsupportedStream
	}
	sort.SliceStable(usable, func(i, j int) bool {
		hi, hj := streamHeight(usable[i]), streamHeight(usable[j])
		if hi != hj {
			return hi > hj
		}
		return usable[i].Bitrate > usable[j].Bitrate
	})

	available := make([]QualityOption, 0, len(usable))
	for _, stream := range usable {
		label := streamLabel(stream)
		duplicate := false
		for _, old := range available {
			if old.Label == label {
				duplicate = true
				break
			}
		}
		if !duplicate {
			available = append(available, QualityOption{Label: label, Codec: stream.Codec, Width: stream.Width, Height: stream.Height})
		}
	}
	if requested == "" || strings.EqualFold(requested, "best") {
		return usable[0], available, nil
	}
	if strings.EqualFold(requested, "worst") {
		return usable[len(usable)-1], available, nil
	}
	for _, stream := range usable {
		if strings.EqualFold(streamLabel(stream), requested) || strings.EqualFold(stream.Codec, requested) {
			return stream, available, nil
		}
	}
	if target := parseRequestedHeight(requested); target > 0 {
		for _, stream := range usable {
			if streamHeight(stream) <= target {
				return stream, available, nil
			}
		}
		return usable[len(usable)-1], available, nil
	}
	return model.Stream{}, available, fmt.Errorf("requested quality %q is unavailable", requested)
}

func streamHeight(stream model.Stream) int {
	// Portrait short dramas commonly use 720x1280 for the 720p tier.
	// Compare the short edge when both dimensions are known.
	if stream.Width > 0 && stream.Height > 0 {
		if stream.Width < stream.Height {
			return stream.Width
		}
		return stream.Height
	}
	height := 0
	for _, r := range strings.TrimSpace(stream.Definition) {
		if r < '0' || r > '9' {
			break
		}
		height = height*10 + int(r-'0')
	}
	if height > 0 {
		return height
	}
	if stream.Height > 0 {
		return stream.Height
	}
	return stream.Width
}

func streamLabel(stream model.Stream) string {
	switch {
	case stream.Definition != "":
		return stream.Definition
	case stream.Quality != "":
		return stream.Quality
	case stream.Height > 0:
		return strconv.Itoa(stream.Height) + "p"
	default:
		return "自动"
	}
}

func (s *Service) storeSession(token string, session *playbackSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, old := range s.sessions {
		if now.After(old.expiresAt) {
			delete(s.sessions, id)
		}
	}
	if len(s.sessions) >= maxSessions {
		var oldestToken string
		var oldest time.Time
		for id, old := range s.sessions {
			if oldestToken == "" || old.expiresAt.Before(oldest) {
				oldestToken, oldest = id, old.expiresAt
			}
		}
		delete(s.sessions, oldestToken)
	}
	s.sessions[token] = session
}

func (s *Service) session(token string) *playbackSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[token]
	if session != nil && time.Now().After(session.expiresAt) {
		delete(s.sessions, token)
		return nil
	}
	return session
}

// SetPlaybackState records browser player heartbeats. A missed heartbeat expires automatically.
func (s *Service) SetPlaybackState(clientID string, playing bool) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || len(clientID) > 96 {
		return
	}
	s.mu.Lock()
	if s.playingClients == nil {
		s.playingClients = make(map[string]time.Time)
	}
	if playing {
		s.playingClients[clientID] = time.Now()
	} else {
		delete(s.playingClients, clientID)
	}
	s.mu.Unlock()
}

// SetIdleGrace adjusts how long recent TV media traffic prevents background work.
func (s *Service) SetIdleGrace(grace time.Duration) {
	if grace < 30*time.Second {
		grace = 3 * time.Minute
	}
	s.mu.Lock()
	s.idleGrace = grace
	s.mu.Unlock()
}

// PlaybackActive reports active browser playback or recent direct media traffic (including TV handoff).
func (s *Service) PlaybackActive() bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, seen := range s.playingClients {
		if now.Sub(seen) > 45*time.Second {
			delete(s.playingClients, id)
		}
	}
	if s.activeStreams > 0 || len(s.playingClients) > 0 {
		return true
	}
	grace := s.idleGrace
	if grace <= 0 {
		grace = 3 * time.Minute
	}
	return !s.lastStreamActivity.IsZero() && now.Sub(s.lastStreamActivity) < grace
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	session := s.session(r.PathValue("token"))
	if session == nil {
		http.Error(w, "media session expired; resolve playback again", http.StatusGone)
		return
	}
	s.mu.Lock()
	s.activeStreams++
	s.lastStreamActivity = time.Now()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.activeStreams--
		s.lastStreamActivity = time.Now()
		s.mu.Unlock()
	}()
	select {
	case s.streams <- struct{}{}:
		defer func() { <-s.streams }()
	case <-r.Context().Done():
		return
	}

	if err := session.prepare(r.Context(), s); err != nil {
		s.logger.Printf("media prepare episode=%s error_type=%T", session.episodeID, err)
		http.Error(w, "unable to prepare media stream", http.StatusBadGateway)
		return
	}
	requested, partial, err := parseRange(r.Header.Get("Range"), session.size)
	if err != nil {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", session.size))
		http.Error(w, "requested range is not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	// Bound each response so a paused browser cannot hold an upstream stream
	// and one of the small number of media slots indefinitely.
	if partial && requested.end-requested.start+1 > maxRangeChunkBytes {
		requested.end = requested.start + maxRangeChunkBytes - 1
	}

	var upstream *http.Response
	if r.Method == http.MethodGet {
		upstream, err = s.openRange(r.Context(), session, requested.start, requested.end)
		if err != nil {
			s.logger.Printf("media upstream episode=%s range=%d-%d error_type=%T", session.episodeID, requested.start, requested.end, err)
			http.Error(w, "media source did not honor byte range", http.StatusBadGateway)
			return
		}
		defer upstream.Body.Close()
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(requested.end-requested.start+1, 10))
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", requested.start, requested.end, session.size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}

	buffer := make([]byte, streamBuffer)
	position := requested.start
	remaining := requested.end - requested.start + 1
	for remaining > 0 {
		readBuffer := buffer
		if int64(len(readBuffer)) > remaining {
			readBuffer = readBuffer[:int(remaining)]
		}
		n, readErr := upstream.Body.Read(readBuffer)
		if n > 0 {
			chunk := readBuffer[:n]
			if session.layout != nil {
				session.layout.Decrypt(chunk, position)
			}
			written, writeErr := w.Write(chunk)
			position += int64(written)
			remaining -= int64(written)
			if writeErr != nil || written != n {
				return
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				s.logger.Printf("media read episode=%s range=%d-%d error_type=%T", session.episodeID, requested.start, requested.end, readErr)
			} else if remaining > 0 {
				s.logger.Printf("media short upstream body episode=%s expected_remaining=%d", session.episodeID, remaining)
			}
			return
		}
	}
}

func (s *Service) parseSourceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if s.validateURL != nil {
		if err := s.validateURL(u); err != nil {
			return nil, err
		}
	}
	return u, nil
}

func (s *Service) validateSource(raw string) error {
	_, err := s.parseSourceURL(raw)
	return err
}

func (session *playbackSession) prepare(ctx context.Context, service *Service) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.prepared {
		return nil
	}
	if time.Now().After(session.expiresAt) {
		return fmt.Errorf("playback session expired")
	}

	head, total, err := service.fetchBytes(ctx, session, 0, probeSize)
	if err != nil {
		return err
	}
	if total <= 0 || len(head) == 0 {
		return fmt.Errorf("upstream returned an empty media file")
	}
	if session.protected {
		layout, layoutErr := cenc.Open(total, session.key, func(offset, count int64) ([]byte, error) {
			return service.fetchBytesExact(ctx, session, offset, count, total)
		})
		if layoutErr != nil {
			return fmt.Errorf("parse CENC MP4 layout: %w", layoutErr)
		}
		if !layout.IsProtected() {
			return fmt.Errorf("playback was marked protected but MP4 contains no protected samples")
		}
		session.layout = layout
	}
	for i := range session.key {
		session.key[i] = 0
	}
	session.key = nil
	session.size = total
	session.prepared = true
	return nil
}

func (s *Service) fetchBytes(ctx context.Context, session *playbackSession, offset, count int64) ([]byte, int64, error) {
	end := offset + count - 1
	if offset < 0 || count <= 0 || end < offset {
		return nil, 0, fmt.Errorf("invalid upstream byte range")
	}
	var lastErr error
	for _, source := range session.sources {
		if err := s.validateSource(source); err != nil {
			lastErr = err
			continue
		}
		resp, err := s.openRawRange(ctx, source, offset, end)
		if err != nil {
			lastErr = err
			continue
		}
		crStart, crEnd, total, parseErr := parseContentRange(resp.Header.Get("Content-Range"))
		if parseErr != nil || crStart != offset || crEnd > end || total <= crEnd {
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream returned an invalid Content-Range")
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, count+1))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if int64(len(body)) != crEnd-crStart+1 {
			lastErr = fmt.Errorf("upstream range body length did not match Content-Range")
			continue
		}
		return body, total, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no usable media source")
	}
	return nil, 0, lastErr
}

func (s *Service) fetchBytesExact(ctx context.Context, session *playbackSession, offset, count, total int64) ([]byte, error) {
	if offset < 0 || count < 0 || offset > total || count > total-offset {
		return nil, fmt.Errorf("CENC requested an out-of-file auxiliary range")
	}
	body, gotTotal, err := s.fetchBytes(ctx, session, offset, count)
	if err != nil {
		return nil, err
	}
	if gotTotal != total || int64(len(body)) != count {
		return nil, fmt.Errorf("upstream auxiliary range was incomplete")
	}
	return body, nil
}

func (s *Service) openRange(ctx context.Context, session *playbackSession, start, end int64) (*http.Response, error) {
	var lastErr error
	for _, source := range session.sources {
		if err := s.validateSource(source); err != nil {
			lastErr = err
			continue
		}
		resp, err := s.openRawRange(ctx, source, start, end)
		if err != nil {
			lastErr = err
			continue
		}
		crStart, crEnd, total, parseErr := parseContentRange(resp.Header.Get("Content-Range"))
		if parseErr != nil || resp.StatusCode != http.StatusPartialContent ||
			crStart != start || crEnd != end || total != session.size {
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream did not honor the requested byte range")
			continue
		}

		expectedLength := end - start + 1
		if resp.ContentLength >= 0 && resp.ContentLength != expectedLength {
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream range content length mismatch: got=%d want=%d", resp.ContentLength, expectedLength)
			continue
		}

		// Do not commit a 200/206 response to the browser until the CDN has
		// supplied a real first chunk. Some broken edges return valid-looking
		// Content-Range headers with an empty (or truncated) 206 body.
		probeLength := min(expectedLength, probeSize)
		prefix := make([]byte, int(probeLength))
		n, readErr := io.ReadFull(resp.Body, prefix)
		if readErr != nil {
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream range body too short: got=%d want_at_least=%d", n, probeLength)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			continue
		}
		resp.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(prefix), resp.Body),
			Closer: resp.Body,
		}
		return resp, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no media source")
	}
	return nil, lastErr
}

func (s *Service) openRawRange(ctx context.Context, source string, start, end int64) (*http.Response, error) {
	if start < 0 || end < start {
		return nil, fmt.Errorf("invalid byte range")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("Accept", "video/mp4,application/octet-stream;q=0.9,*/*;q=0.1")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, fmt.Errorf("upstream HTTP status %d for byte range", resp.StatusCode)
	}
	return resp, nil
}

func parseRange(header string, size int64) (byteRange, bool, error) {
	if size <= 0 {
		return byteRange{}, false, ErrRangeUnsatisfied
	}
	if strings.TrimSpace(header) == "" {
		return byteRange{start: 0, end: size - 1}, false, nil
	}
	header = strings.TrimSpace(header)
	if len(header) < 6 || !strings.EqualFold(header[:6], "bytes=") {
		return byteRange{}, false, ErrInvalidRange
	}
	value := header[6:]
	if strings.Contains(value, ",") {
		return byteRange{}, false, ErrInvalidRange
	}
	parts := strings.SplitN(value, "-", 2)
	if len(parts) != 2 {
		return byteRange{}, false, ErrInvalidRange
	}
	if parts[0] == "" {
		suffix, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || suffix <= 0 {
			return byteRange{}, false, ErrInvalidRange
		}
		if suffix > size {
			suffix = size
		}
		return byteRange{start: size - suffix, end: size - 1}, true, nil
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= size {
		return byteRange{}, false, ErrRangeUnsatisfied
	}
	end := size - 1
	if parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start {
			return byteRange{}, false, ErrInvalidRange
		}
		if end >= size {
			end = size - 1
		}
	}
	return byteRange{start: start, end: end}, true, nil
}

func parseContentRange(value string) (start, end, total int64, err error) {
	value = strings.TrimSpace(value)
	if len(value) < 7 || !strings.EqualFold(value[:6], "bytes ") {
		return 0, 0, 0, fmt.Errorf("missing bytes unit")
	}
	parts := strings.SplitN(strings.TrimSpace(value[6:]), "/", 2)
	if len(parts) != 2 || parts[1] == "*" {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range")
	}
	rangeParts := strings.SplitN(parts[0], "-", 2)
	if len(rangeParts) != 2 {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range")
	}
	start, err = strconv.ParseInt(rangeParts[0], 10, 64)
	if err != nil {
		return 0, 0, 0, err
	}
	end, err = strconv.ParseInt(rangeParts[1], 10, 64)
	if err != nil {
		return 0, 0, 0, err
	}
	total, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil || start < 0 || end < start || total <= end {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range bounds")
	}
	return start, end, total, nil
}

func validatePublicURL(u *url.URL) error {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("media source must be an HTTPS URL without credentials")
	}
	if port := u.Port(); port != "" && port != "443" {
		return fmt.Errorf("media source uses a disallowed port")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return fmt.Errorf("media source host is not public")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !isPublicIP(ip) {
		return fmt.Errorf("media source resolves to a non-public IP")
	}
	return nil
}

func isPublicIP(ip netip.Addr) bool {
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() ||
		ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	sharedCarrier := netip.MustParsePrefix("100.64.0.0/10")
	return !sharedCarrier.Contains(ip)
}

func safeDialContext(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if net.ParseIP(host) != nil {
			ip, _ := netip.ParseAddr(host)
			ip = ip.Unmap()
			if !isPublicIP(ip) {
				return nil, fmt.Errorf("blocked connection to non-public IP")
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("media source host has no IP addresses")
		}
		for _, candidate := range ips {
			ip, ok := netip.AddrFromSlice(candidate.IP)
			if !ok {
				return nil, fmt.Errorf("invalid DNS response address")
			}
			ip = ip.Unmap()
			if !isPublicIP(ip) {
				return nil, fmt.Errorf("blocked DNS response containing a non-public IP")
			}
		}
		var lastErr error
		for _, candidate := range ips {
			ip, _ := netip.AddrFromSlice(candidate.IP)
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}
