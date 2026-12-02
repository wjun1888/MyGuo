package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"myguo/internal/hgapi"
	"myguo/internal/hgapi/adapters"
	"myguo/internal/hgapi/adapters/memstore"
	"myguo/internal/hgapi/model"
)

func TestPlaybackAccessLimitClassification(t *testing.T) {
	t.Setenv("MYGUO_TEST_NO_LEGACY_IMPORT", "1")
	for _, tc := range []struct {
		name             string
		status           int
		retryAfter       string
		minRetryAfter    time.Duration
		dropConnection   bool
		accessLimited    bool
		anonymousLimited bool
		rateLimited      bool
		transportFailure bool
		wantPostCalls    int32
		wantTabCalls     int32
	}{
		{name: "empty success response", status: http.StatusOK, anonymousLimited: true, wantPostCalls: 1, wantTabCalls: 1},
		{name: "rate limited", status: http.StatusTooManyRequests, retryAfter: "30", minRetryAfter: 25 * time.Second, accessLimited: true, rateLimited: true, wantPostCalls: 1},
		{name: "upstream failure", status: http.StatusServiceUnavailable, wantPostCalls: 1, wantTabCalls: 1},
		{name: "network failure", dropConnection: true, transportFailure: true, wantPostCalls: 1, wantTabCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MYGUO_DATA_ROOT", t.TempDir())
			var postCalls, tabCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "device_register") {
					_, _ = w.Write([]byte(`{"device_id_str":"710000000000001","install_id_str":"710000000000002","new_user":1}`))
					return
				}
				if strings.Contains(r.URL.Path, "video_model") {
					if r.Method == http.MethodGet && r.URL.Path == hgapi.VideoTabPath {
						tabCalls.Add(1)
					} else {
						postCalls.Add(1)
					}
					if tc.dropConnection {
						hijacker, ok := w.(http.Hijacker)
						if !ok {
							t.Error("test server does not support connection hijacking")
							return
						}
						conn, _, err := hijacker.Hijack()
						if err != nil {
							t.Errorf("hijack playback request: %v", err)
							return
						}
						_ = conn.Close()
						return
					}
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					return
				}
				_, _ = w.Write([]byte(`{"code":0,"data":{"video_data":{"series_id_str":"710000000000010","series_title":"测试剧","episode_cnt":1,"video_list":[{"vid":"710000000000101","vid_index":0,"series_id":"710000000000010","disable_play":false}]}}}`))
			}))
			defer server.Close()

			zero := 0
			client, err := adapters.NewClient("", hgapi.Options{
				ProfileStore: memstore.New(), APIOrigin: server.URL, RegisterOrigin: server.URL,
				RetryAttempts: 1, DeviceResets: &zero,
			})
			if err != nil {
				t.Fatal(err)
			}
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			media, err := NewMediaServer(client)
			if err != nil {
				t.Fatal(err)
			}
			defer media.Close()
			service := &HongguoService{store: store, media: media, client: client}
			dto, err := service.PlayEpisode(context.Background(), "710000000000010", "", 1, "1080p", true)
			if dto != nil || err == nil {
				t.Fatalf("failed playback returned dto=%v error=%v", dto != nil, err)
			}
			if got := errors.Is(err, ErrPlaybackAccessLimited); got != tc.accessLimited {
				t.Fatalf("access-limited classification = %t, want %t: %v", got, tc.accessLimited, err)
			}
			if got := errors.Is(err, hgapi.ErrAnonymousLimited); got != tc.anonymousLimited {
				t.Fatalf("empty-response cause = %t, want %t: %v", got, tc.anonymousLimited, err)
			}
			if got := errors.Is(err, hgapi.ErrRateLimited); got != tc.rateLimited {
				t.Fatalf("rate-limit cause = %t, want %t: %v", got, tc.rateLimited, err)
			}
			if got := errors.Is(err, hgapi.ErrTransport); got != tc.transportFailure {
				t.Fatalf("transport cause = %t, want %t: %v", got, tc.transportFailure, err)
			}
			if tc.rateLimited {
				var delayed interface{ PlaybackRetryAfter() time.Duration }
				if !errors.As(err, &delayed) {
					t.Fatalf("rate-limit retry delay was lost: %v", err)
				}
				if got := delayed.PlaybackRetryAfter(); got < tc.minRetryAfter {
					t.Fatalf("rate-limit retry delay = %v, want at least %v: %v", got, tc.minRetryAfter, err)
				}
			}
			if postCalls.Load() != tc.wantPostCalls || tabCalls.Load() != tc.wantTabCalls {
				t.Fatalf("playback routes POST=%d GET=%d, want %d/%d", postCalls.Load(), tabCalls.Load(), tc.wantPostCalls, tc.wantTabCalls)
			}
		})
	}
}

func TestForegroundPlaybackStartsBeforeSpeculativeModelLookahead(t *testing.T) {
	t.Setenv("MYGUO_TEST_NO_LEGACY_IMPORT", "1")
	t.Setenv("MYGUO_DATA_ROOT", t.TempDir())
	const (
		seriesID    = "710000000000010"
		currentID   = "710000000000101"
		nextID      = "710000000000102"
		followingID = "710000000000103"
	)
	foregroundStarted := make(chan struct{})
	lookaheadStarted := make(chan struct{}, 1)
	releaseForeground := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hgapi.PlaybackPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			IDs map[string][]string `json:"mixed_video_id_map"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		ids := request.IDs["1004"]
		if len(ids) == 1 && ids[0] == currentID {
			close(foregroundStarted)
			<-releaseForeground
		} else {
			select {
			case lookaheadStarted <- struct{}{}:
			default:
			}
		}
		data := make(map[string]any, len(ids))
		for _, id := range ids {
			data[id] = map[string]any{"video_model": map[string]any{
				"video_id": "opaque-media-id", "video_duration": 136.2,
				"video_list": map[string]any{"v1": map[string]any{
					"main_url":   "https://media.invalid/" + id + ".mp4",
					"video_meta": map[string]any{"codec_type": "h264", "definition": "720p"},
				}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
	}))
	defer server.Close()

	profiles := memstore.New()
	if err := profiles.Save(context.Background(), &hgapi.DeviceProfile{DeviceID: "710000000000001", InstallID: "710000000000002"}); err != nil {
		t.Fatal(err)
	}
	client, err := adapters.NewClient("", hgapi.Options{
		ProfileStore: profiles, APIOrigin: server.URL, RegisterOrigin: server.URL,
		RetryAttempts: 1, DeviceResets: hgapi.Int(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	media, err := NewMediaServer(client)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	page := &hgapi.Page[model.Episode]{Items: []model.Episode{
		{ID: currentID, Number: 1, Playable: true},
		{ID: nextID, Number: 2, Playable: true},
		{ID: followingID, Number: 3, Playable: true},
	}}
	service := &HongguoService{
		client: client, store: state, media: media,
		episodeCache: map[string]episodeCacheEntry{seriesID: {page: page, expiresAt: time.Now().Add(time.Minute)}},
	}
	playbackDone := make(chan error, 1)
	go func() {
		dto, err := service.PlayEpisode(context.Background(), seriesID, "", 1, "720p", true)
		if err == nil && (dto == nil || dto.EpisodeID != currentID) {
			err = errors.New("foreground playback did not resolve the selected episode")
		}
		playbackDone <- err
	}()
	select {
	case <-foregroundStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("foreground model request did not start")
	}
	select {
	case <-lookaheadStarted:
		t.Fatal("speculative lookahead started while foreground playback was waiting")
	case <-time.After(250 * time.Millisecond):
	}
	close(releaseForeground)
	select {
	case err := <-playbackDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("foreground playback did not finish")
	}
	select {
	case <-lookaheadStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("lookahead did not start after foreground model resolution")
	}
}
