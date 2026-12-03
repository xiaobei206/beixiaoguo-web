package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

func TestAPICacheStoresExpiresAndEvicts(t *testing.T) {
	s:=&Server{apiCache:make(map[string]cacheEntry)}
	s.storeCached("one",[]byte("first"),time.Minute)
	if got,ok:=s.getCached("one");!ok || string(got)!="first" {t.Fatalf("cache hit=%v value=%q",ok,got)}
	s.cacheMu.Lock()
	item:=s.apiCache["one"]
	item.expiresAt=time.Now().Add(-time.Second)
	s.apiCache["one"]=item
	s.cacheMu.Unlock()
	if _,ok:=s.getCached("one");ok {t.Fatal("expired cache entry was served as fresh")}
	if stale,ok:=s.getStaleCached("one");!ok || string(stale)!="first" {t.Fatalf("stale entry was not retained: %q %v",stale,ok)}
	if len(s.apiCache)!=1 {t.Fatal("expired entry was removed before refresh could use it")}
}

func TestCacheTTLByOperation(t *testing.T) {
	if cacheTTL("discover")!=70*time.Minute {t.Fatal("discover TTL changed")}
	if cacheTTL("new-releases")!=70*time.Minute {t.Fatal("new release TTL changed")}
	if cacheTTL("rank")!=40*time.Minute || cacheTTL("short-rank")!=40*time.Minute {t.Fatal("rank TTL changed")}
	if cacheTTL("search")!=6*time.Hour {t.Fatal("search TTL changed")}
	if cacheTTL("hot-search")!=30*time.Minute {t.Fatal("hot-search TTL changed")}
	if cacheTTL("series")!=24*time.Hour {t.Fatal("series TTL changed")}
	if cacheTTL("series-detail")!=24*time.Hour {t.Fatal("combined series-detail TTL changed")}
	if cacheTTL("seasons")!=24*time.Hour {t.Fatal("seasons TTL changed")}
	if cacheTTL("episodes")!=12*time.Hour {t.Fatal("episodes TTL changed")}
	if cacheTTL("suggest")!=24*time.Hour {t.Fatal("suggest TTL changed")}
	if cacheTTL("play")!=0 {t.Fatal("playback must not be cached")}
}


func TestSearchFiltersForType(t *testing.T) {
	tests := []struct {
		kind string
		want string
		bad  bool
	}{
		{kind: "", want: ""},
		{kind: "all", want: ""},
		{kind: "short", want: "content_type_short_play"},
		{kind: "comic", want: "content_type_dynamic_comic"},
		{kind: "ai", want: "content_type_ai_dynamic_comic"},
		{kind: "film", want: "content_type_long_video"},
		{kind: "unwatched", want: "search_range_unread"},
		{kind: "unknown", bad: true},
	}
	for _, test := range tests {
		t.Run(test.kind, func(t *testing.T) {
			got, err := searchFiltersForType(test.kind)
			if test.bad {
				if err == nil {
					t.Fatal("expected unsupported filter to fail")
				}
				return
			}
			if err != nil {
				t.Fatalf("searchFiltersForType returned error: %v", err)
			}
			if test.want == "" {
				if len(got) != 0 {
					t.Fatalf("got %v, want no filters", got)
				}
				return
			}
			if len(got) != 1 || got[0] != test.want {
				t.Fatalf("got %v, want [%s]", got, test.want)
			}
		})
	}
}


func TestAcquireRequestSlotHonorsDeadline(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	started := time.Now()
	if acquireRequestSlot(ctx, slots) {
		t.Fatal("acquired a busy slot after the context deadline")
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("slot wait exceeded context deadline: %s", elapsed)
	}
	if len(slots) != 1 {
		t.Fatal("timed-out waiter modified the occupied slot")
	}
}

func TestAcquireRequestSlotSucceedsImmediately(t *testing.T) {
	slots := make(chan struct{}, 1)
	if !acquireRequestSlot(context.Background(), slots) {
		t.Fatal("available slot was not acquired")
	}
	if len(slots) != 1 {
		t.Fatal("slot token was not recorded")
	}
}

func TestAcquireRequestQueueIsBounded(t *testing.T) {
	queue := make(chan struct{}, 1)
	if !acquireRequestQueue(context.Background(), queue) {
		t.Fatal("first request was not admitted")
	}
	if acquireRequestQueue(context.Background(), queue) {
		t.Fatal("queue admitted a request beyond its capacity")
	}
	if len(queue) != 1 {
		t.Fatalf("queued=%d, want 1", len(queue))
	}
	<-queue
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if acquireRequestQueue(ctx, queue) {
		t.Fatal("cancelled request entered the queue")
	}
}


func TestStaleAPICacheSurvivesExpiryForFallback(t *testing.T) {
	s := &Server{apiCache: make(map[string]cacheEntry)}
	s.storeCached("discover:/api/v1/discover?channel=推荐", []byte("old-list"), time.Minute)
	s.cacheMu.Lock()
	item := s.apiCache["discover:/api/v1/discover?channel=推荐"]
	item.expiresAt = time.Now().Add(-time.Second)
	s.apiCache["discover:/api/v1/discover?channel=推荐"] = item
	s.cacheMu.Unlock()

	if _, ok := s.getCached("discover:/api/v1/discover?channel=推荐"); ok {
		t.Fatal("expired API data was treated as fresh")
	}
	if got, ok := s.getStaleCached("discover:/api/v1/discover?channel=推荐"); !ok || string(got) != "old-list" {
		t.Fatalf("stale fallback = %q, %v", got, ok)
	}
}

func TestLoadSeriesDetailUsesNativeGetSeriesAndListEpisodes(t *testing.T) {
	calls := []string{}
	wantSeries := &model.Series{}
	wantEpisodes := []model.Episode{{}}
	result, err := loadSeriesDetail(
		context.Background(), "series-1",
		func(_ context.Context, id string) (*model.Series, error) {
			calls = append(calls, "getSeries:"+id)
			return wantSeries, nil
		},
		func(_ context.Context, id string, opts sdk.EpisodeOptions) (*sdk.Page[model.Episode], error) {
			calls = append(calls, "listEpisodes:"+id)
			if opts != (sdk.EpisodeOptions{}) {
				t.Fatalf("episode options = %+v, want zero-value options", opts)
			}
			return &sdk.Page[model.Episode]{Items: wantEpisodes}, nil
		},
	)
	if err != nil {
		t.Fatalf("loadSeriesDetail returned error: %v", err)
	}
	if len(calls) != 2 || calls[0] != "getSeries:series-1" || calls[1] != "listEpisodes:series-1" {
		t.Fatalf("call order = %v", calls)
	}
	if result["series"] != wantSeries {
		t.Fatal("series result was not preserved")
	}
	episodes, ok := result["episodes"].([]model.Episode)
	if !ok || len(episodes) != 1 {
		t.Fatalf("episodes = %#v", result["episodes"])
	}
}

func TestLoadSeriesDetailKeepsSeriesWhenAnonymousEpisodesAreLimited(t *testing.T) {
	wantSeries := &model.Series{}
	result, err := loadSeriesDetail(
		context.Background(), "series-1",
		func(context.Context, string) (*model.Series, error) { return wantSeries, nil },
		func(context.Context, string, sdk.EpisodeOptions) (*sdk.Page[model.Episode], error) {
			return nil, sdk.ErrAnonymousLimited
		},
	)
	if err != nil {
		t.Fatalf("anonymous-limited episodes should not fail series detail: %v", err)
	}
	if result["series"] != wantSeries {
		t.Fatal("series should remain available")
	}
	episodes, ok := result["episodes"].([]model.Episode)
	if !ok || len(episodes) != 0 {
		t.Fatalf("episodes = %#v, want empty array", result["episodes"])
	}
}

func TestLoadSeriesDetailPropagatesOtherEpisodeErrors(t *testing.T) {
	wantErr := errors.New("episode transport failed")
	_, err := loadSeriesDetail(
		context.Background(), "series-1",
		func(context.Context, string) (*model.Series, error) { return &model.Series{}, nil },
		func(context.Context, string, sdk.EpisodeOptions) (*sdk.Page[model.Episode], error) {
			return nil, wantErr
		},
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want %v", err, wantErr)
	}
}

func TestLoadSeriesDetailStopsWhenSeriesIsMissing(t *testing.T) {
	episodeCalled := false
	_, err := loadSeriesDetail(
		context.Background(), "series-1",
		func(context.Context, string) (*model.Series, error) { return nil, nil },
		func(context.Context, string, sdk.EpisodeOptions) (*sdk.Page[model.Episode], error) {
			episodeCalled = true
			return nil, nil
		},
	)
	if !errors.Is(err, errSeriesNotFound) {
		t.Fatalf("error = %v, want errSeriesNotFound", err)
	}
	if episodeCalled {
		t.Fatal("episodes were requested for a missing series")
	}
}
