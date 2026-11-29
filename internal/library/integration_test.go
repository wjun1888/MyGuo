package library

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"myguo/internal/hgapi/model"
	userstore "myguo/internal/store"
)

type capturedRequest struct {
	path string
	body []byte
}

type handlerTransport struct{ handler http.Handler }

func (transport handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	transport.handler.ServeHTTP(recorder, request)
	return recorder.Result(), nil
}

type requestLog struct {
	mu      sync.Mutex
	request []capturedRequest
}

func (log *requestLog) add(request capturedRequest) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.request = append(log.request, request)
}

func (log *requestLog) matching(suffix string) []capturedRequest {
	log.mu.Lock()
	defer log.mu.Unlock()
	var matching []capturedRequest
	for _, request := range log.request {
		if strings.Contains(request.path, suffix) {
			matching = append(matching, request)
		}
	}
	return matching
}

func newSyncTestService(t *testing.T, handler http.Handler) (*Service, *userstore.Store) {
	t.Helper()
	t.Setenv("MYGUO_TEST_NO_LEGACY_IMPORT", "1")
	store, err := userstore.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("userstore.NewStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service := NewService(Dependencies{
		Store:       store,
		Credentials: func() (string, string) { return "sessionid=account", "token" },
		DeviceIdentity: func() (string, string, string, string) {
			return "7100000000000001", "7100000000000002", "test-cdid", "test-openudid"
		},
		Runtime:    func() (string, string) { return "test-agent", "cn-gd" },
		HTTPClient: &http.Client{Transport: handlerTransport{handler: handler}},
	})
	t.Cleanup(service.Close)
	return service, store
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func decodeGZIP(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip.NewReader() error = %v", err)
	}
	defer reader.Close()
	var payload map[string]any
	if err := json.NewDecoder(reader).Decode(&payload); err != nil {
		t.Fatalf("decode sync payload error = %v", err)
	}
	return payload
}

func TestRemoteHistorySyncUpdatesNewerLocalRow(t *testing.T) {
	const seriesID = "710000000000001"
	updatedAt := time.Now().Add(-time.Hour).Unix()
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(capturedRequest{path: r.URL.Path})
		writeJSON(w, map[string]any{
			"data": map[string]any{
				"data_list": []map[string]any{{
					"series_id":         seriesID,
					"vid_index":         2,
					"current_play_time": 22_000,
					"last_watch_time":   time.Now().UnixMilli(),
					"episode_cnt":       10,
				}},
				"has_more": false,
			},
		})
	}))
	if err := store.SaveHistory(HistoryItem{
		SeriesID:      seriesID,
		Title:         "Account Sync",
		CoverURL:      "https://media.invalid/cover.jpg",
		EpisodeNum:    2,
		EpisodeTitle:  "第2集",
		PositionSec:   10,
		DurationSec:   100,
		TotalEpisodes: 10,
		UpdatedAt:     updatedAt,
	}); err != nil {
		t.Fatalf("SaveHistory() error = %v", err)
	}

	service.syncRemoteHistory(context.Background(), service.currentHistoryGeneration())

	items, err := store.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory() error = %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("history len = %d, want 1", len(items))
	}
	item := items[0]
	if item.EpisodeNum != 3 || item.EpisodeTitle != "第3集" || item.PositionSec != 22 || item.Title != "Account Sync" {
		t.Fatalf("unexpected synced history: %+v", item)
	}
	if item.UpdatedAt <= updatedAt {
		t.Fatalf("updated_at = %d, want newer than %d", item.UpdatedAt, updatedAt)
	}
	if len(log.matching("read_progress/list")) != 1 {
		t.Fatalf("remote history calls = %d, want 1", len(log.matching("read_progress/list")))
	}
}

func TestCompleteRemoteHistorySnapshotDeletesRemoteRemovedRow(t *testing.T) {
	const keptID, deletedID = "710000000000001", "710000000000002"
	seed := []HistoryItem{
		{SeriesID: keptID, Title: "Kept", CoverURL: "https://media.invalid/kept.jpg", EpisodeNum: 1, TotalEpisodes: 10, UpdatedAt: 100},
		{SeriesID: deletedID, Title: "Deleted remotely", CoverURL: "https://media.invalid/deleted.jpg", EpisodeNum: 1, TotalEpisodes: 10, UpdatedAt: 100},
	}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"data": map[string]any{
				"data_list": []map[string]any{{
					"series_id":         keptID,
					"vid_index":         1,
					"current_play_time": 10_000,
					"last_watch_time":   time.Now().UnixMilli(),
				}},
				"has_more": false,
			},
		})
	}))
	for _, item := range seed {
		if err := store.SaveHistory(item); err != nil {
			t.Fatalf("SaveHistory() error = %v", err)
		}
	}

	if err := service.syncRemoteHistory(context.Background(), service.currentHistoryGeneration()); err != nil {
		t.Fatalf("syncRemoteHistory() error = %v", err)
	}

	items, err := store.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory() error = %v", err)
	}
	if len(items) != 1 || items[0].SeriesID != keptID {
		t.Fatalf("complete snapshot = %+v, want only %s", items, keptID)
	}
}

func TestRecentHistoryMutationBlocksAuthoritativeRemoteSnapshot(t *testing.T) {
	const keptID, recentID = "710000000000001", "710000000000002"
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"data": map[string]any{
				"data_list": []map[string]any{{
					"series_id":         keptID,
					"vid_index":         1,
					"current_play_time": 10_000,
					"last_watch_time":   time.Now().UnixMilli(),
				}},
				"has_more": false,
			},
		})
	}))
	for _, item := range []HistoryItem{
		{SeriesID: keptID, Title: "Kept", CoverURL: "https://media.invalid/kept.jpg", EpisodeNum: 1, TotalEpisodes: 10, UpdatedAt: 100},
		{SeriesID: recentID, Title: "Recent upload", CoverURL: "https://media.invalid/recent.jpg", EpisodeNum: 1, TotalEpisodes: 10, UpdatedAt: time.Now().Unix()},
	} {
		if err := store.SaveHistory(item); err != nil {
			t.Fatalf("SaveHistory() error = %v", err)
		}
	}
	service.touchHistoryMutation()

	if err := service.syncRemoteHistory(context.Background(), service.currentHistoryGeneration()); err != nil {
		t.Fatalf("first syncRemoteHistory() error = %v", err)
	}
	items, err := store.GetHistory()
	if err != nil || len(items) != 2 {
		t.Fatalf("recent upload removed by unsettled snapshot = %v, %v", items, err)
	}

	service.historyMu.Lock()
	service.historyMutationAt = time.Now().Add(-time.Minute)
	service.historyMu.Unlock()
	if err := service.syncRemoteHistory(context.Background(), service.currentHistoryGeneration()); err != nil {
		t.Fatalf("settled syncRemoteHistory() error = %v", err)
	}
	items, err = store.GetHistory()
	if err != nil || len(items) != 1 || items[0].SeriesID != keptID {
		t.Fatalf("settled snapshot = %v, %v", items, err)
	}
}

func TestIncompleteRemoteHistorySnapshotKeepsLocalRows(t *testing.T) {
	const keptID, absentID = "710000000000001", "710000000000002"
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"data": map[string]any{
				"data_list": []map[string]any{{
					"series_id":         keptID,
					"vid_index":         1,
					"current_play_time": 10_000,
					"last_watch_time":   time.Now().UnixMilli(),
				}},
				"has_more": true,
			},
		})
	}))
	for _, item := range []HistoryItem{
		{SeriesID: keptID, Title: "Kept", CoverURL: "https://media.invalid/kept.jpg", EpisodeNum: 1, TotalEpisodes: 10, UpdatedAt: 100},
		{SeriesID: absentID, Title: "Local", CoverURL: "https://media.invalid/local.jpg", EpisodeNum: 1, TotalEpisodes: 10, UpdatedAt: 100},
	} {
		if err := store.SaveHistory(item); err != nil {
			t.Fatalf("SaveHistory() error = %v", err)
		}
	}

	if err := service.syncRemoteHistory(context.Background(), service.currentHistoryGeneration()); err == nil {
		t.Fatal("incomplete snapshot with a stalled cursor was accepted")
	}

	items, err := store.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory() error = %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("incomplete snapshot = %+v, want both local rows", items)
	}
}

func TestPendingHistoryUploadUsesProgressEndpoint(t *testing.T) {
	const seriesID = "710000000000001"
	const episodeID = "710000000000101"
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		log.add(capturedRequest{path: r.URL.Path, body: body})
		writeJSON(w, map[string]any{"code": 0})
	}))
	item := HistoryItem{
		SeriesID:      seriesID,
		Title:         "Pending",
		CoverURL:      "https://media.invalid/cover.jpg",
		EpisodeNum:    3,
		EpisodeTitle:  "第3集",
		PositionSec:   12.5,
		DurationSec:   100,
		TotalEpisodes: 10,
		UpdatedAt:     time.Now().Unix(),
	}
	if err := store.SaveHistory(item); err != nil {
		t.Fatalf("SaveHistory() error = %v", err)
	}
	if err := store.QueueHistoryUpload(item, episodeID); err != nil {
		t.Fatalf("QueueHistoryUpload() error = %v", err)
	}

	_, _ = service.syncPendingHistoryMutations()

	pending, err := store.PendingHistoryUploads(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending uploads = %#v, err = %v", pending, err)
	}
	progressCalls := log.matching("read_progress/upload")
	if len(progressCalls) != 1 || len(log.matching("read_history/update")) != 0 {
		t.Fatalf("history/progress calls = %d/%d, want 0/1", len(log.matching("read_history/update")), len(progressCalls))
	}
	progressPayload := decodeGZIP(t, progressCalls[0].body)
	if _, ok := progressPayload["books"]; !ok {
		t.Fatalf("progress payload missing books: %#v", progressPayload)
	}
}

func TestHistoryMutationBatchesSplitAfterUpstreamLimit(t *testing.T) {
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var count int
		if strings.Contains(r.URL.Path, "read_progress/upload") {
			payload := decodeGZIP(t, raw)
			count = len(payload["books"].([]any))
		} else {
			payload := decodeGZIP(t, raw)
			count = len(payload["update_datas"].([]any))
		}
		log.add(capturedRequest{path: r.URL.Path, body: []byte(strconv.Itoa(count))})
		if count > 1 {
			writeJSON(w, map[string]any{"code": 100103, "message": "PARAM_INVALID"})
			return
		}
		writeJSON(w, map[string]any{"code": 0})
	}))
	for i, episodeID := range []string{"710000000000101", "710000000000102"} {
		item := HistoryItem{
			SeriesID:   fmt.Sprintf("71000000000000%d", i+1),
			EpisodeNum: 1,
			UpdatedAt:  100 + int64(i),
		}
		if err := store.SaveHistory(item); err != nil {
			t.Fatalf("SaveHistory() error = %v", err)
		}
		if err := store.QueueHistoryUpload(item, episodeID); err != nil {
			t.Fatalf("QueueHistoryUpload() error = %v", err)
		}
	}

	uploaded, err := service.processPendingHistoryUploads()
	if err != nil {
		t.Fatalf("processPendingHistoryUploads() error = %v", err)
	}
	if uploaded != 2 {
		t.Fatalf("uploaded = %d, want 2", uploaded)
	}
	if pending, err := store.PendingHistoryUploads(10); err != nil || len(pending) != 0 {
		t.Fatalf("pending uploads = %v, %v", pending, err)
	}
	if historyCalls := log.matching("read_history/update"); len(historyCalls) != 0 {
		t.Fatalf("progress upload called the history-update endpoint: %v", historyCalls)
	}
	progressCalls := log.matching("read_progress/upload")
	if len(progressCalls) != 3 || string(progressCalls[0].body) != "2" || string(progressCalls[1].body) != "1" || string(progressCalls[2].body) != "1" {
		t.Fatalf("progress calls = %v; want rejected batch 2 then single-item calls 1, 1", progressCalls)
	}
}

func TestPendingPlaybackUploadAcknowledgesOnlySuccess(t *testing.T) {
	for _, test := range []struct {
		name, progressCode string
		wantAck            bool
	}{
		{"progress accepted", "0", true},
		{"progress rejected", "100103", false},
		{"progress fast-rejected", "100", false},
		{"account rejected", "401", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			progressCalls, historyCalls := 0, 0
			service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "read_progress/upload") {
					progressCalls++
					fmt.Fprintf(w, `{"code":%s}`, test.progressCode)
					return
				}
				if strings.Contains(r.URL.Path, "read_history/update") {
					historyCalls++
				}
				writeJSON(w, map[string]any{"code": 0})
			}))
			item := HistoryItem{SeriesID: "710000000000001", EpisodeNum: 3, PositionSec: 12.5, UpdatedAt: 100}
			if err := store.SaveHistory(item); err != nil {
				t.Fatal(err)
			}
			if err := store.QueueHistoryUpload(item, "710000000000101"); err != nil {
				t.Fatal(err)
			}
			uploaded, err := service.processPendingHistoryUploads()
			if (err == nil) != test.wantAck || (uploaded == 1) != test.wantAck {
				t.Fatalf("upload = %d, %v; want acknowledgment=%t", uploaded, err, test.wantAck)
			}
			if progressCalls != 1 || historyCalls != 0 {
				t.Fatalf("progress/history calls = %d/%d, want 1/0", progressCalls, historyCalls)
			}
			pending, err := store.PendingHistoryUploads(10)
			if err != nil || (len(pending) == 0) != test.wantAck {
				t.Fatalf("pending count = %d, %v; want acknowledgment=%t", len(pending), err, test.wantAck)
			}
		})
	}
}

func TestFastRejectedProgressUploadUsesRateLimitBackoff(t *testing.T) {
	var requests atomic.Int32
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeJSON(w, map[string]any{"code": 100, "message": "FAST_REJECT"})
	}))
	seed := historyRefreshTestItem()
	if err := store.SaveHistory(seed); err != nil {
		t.Fatal(err)
	}
	if err := store.QueueHistoryUpload(seed, "710000000000103"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.processPendingHistoryUploads(); err == nil {
		t.Fatal("fast-rejected upload unexpectedly succeeded")
	}
	if processed, err := service.processPendingHistoryUploads(); err != nil || processed != 0 {
		t.Fatalf("backoff retry = %d, %v; want no request", processed, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("fast-rejected upload requests = %d, want one during cooldown", requests.Load())
	}
	pending, err := store.PendingHistoryUploads(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("fast-rejected intent = %+v, %v; want retained", pending, err)
	}
}

func TestHistoryDeleteBatchesSplitAfterUpstreamLimit(t *testing.T) {
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		payload := decodeGZIP(t, raw)
		count := len(payload["update_datas"].([]any))
		log.add(capturedRequest{path: r.URL.Path, body: []byte(strconv.Itoa(count))})
		if count > 1 {
			writeJSON(w, map[string]any{"code": 100103, "message": "PARAM_INVALID"})
			return
		}
		writeJSON(w, map[string]any{"code": 0})
	}))
	for i, episodeID := range []string{"710000000000101", "710000000000102"} {
		seriesID := fmt.Sprintf("71000000000000%d", i+1)
		item := HistoryItem{SeriesID: seriesID, EpisodeNum: 1, UpdatedAt: 100}
		if err := store.SaveHistory(item); err != nil {
			t.Fatalf("SaveHistory() error = %v", err)
		}
		if err := store.RememberEpisode(seriesID, episodeID, 1, "720p"); err != nil {
			t.Fatalf("RememberEpisode() error = %v", err)
		}
		if err := store.DeleteHistory(seriesID); err != nil {
			t.Fatalf("DeleteHistory() error = %v", err)
		}
	}

	deleted, err := service.processPendingHistoryDeletes()
	if err != nil {
		t.Fatalf("processPendingHistoryDeletes() error = %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	if pending, err := store.PendingHistoryDeletes(10); err != nil || len(pending) != 0 {
		t.Fatalf("pending deletes = %v, %v", pending, err)
	}
	calls := log.matching("read_history/update")
	if len(calls) != 3 {
		t.Fatalf("delete calls = %d, want a rejected batch followed by single-item calls", len(calls))
	}
	if string(calls[0].body) != "2" || string(calls[1].body) != "1" || string(calls[2].body) != "1" {
		t.Fatalf("delete batch sizes = %s, %s, %s; want 2, 1, 1", calls[0].body, calls[1].body, calls[2].body)
	}
}

func TestHistoryMutationKeepsBatchWhenUpstreamAcceptsIt(t *testing.T) {
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		payload := decodeGZIP(t, raw)
		var count int
		if strings.Contains(r.URL.Path, "read_progress/upload") {
			count = len(payload["books"].([]any))
		} else {
			count = len(payload["update_datas"].([]any))
		}
		log.add(capturedRequest{path: r.URL.Path, body: []byte(strconv.Itoa(count))})
		writeJSON(w, map[string]any{"code": 0})
	}))
	for i, episodeID := range []string{"710000000000101", "710000000000102"} {
		item := HistoryItem{SeriesID: fmt.Sprintf("71000000000000%d", i+1), EpisodeNum: 1, UpdatedAt: 100 + int64(i)}
		if err := store.SaveHistory(item); err != nil {
			t.Fatalf("SaveHistory() error = %v", err)
		}
		if err := store.QueueHistoryUpload(item, episodeID); err != nil {
			t.Fatalf("QueueHistoryUpload() error = %v", err)
		}
	}

	if uploaded, err := service.processPendingHistoryUploads(); err != nil || uploaded != 2 {
		t.Fatalf("processPendingHistoryUploads() = %d, %v; want 2, nil", uploaded, err)
	}
	if calls := log.matching("read_history/update"); len(calls) != 0 {
		t.Fatalf("progress upload called the history-update endpoint: %v", calls)
	}
	if calls := log.matching("read_progress/upload"); len(calls) != 1 || string(calls[0].body) != "2" {
		t.Fatalf("progress calls = %v; want one two-item batch", calls)
	}
}

func TestFavoritePendingOperationFlushesBeforeRemoteShelfSync(t *testing.T) {
	const seriesID = "710000000000001"
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		log.add(capturedRequest{path: r.URL.Path, body: body})
		if strings.HasSuffix(r.URL.Path, "bookshelf/video/update/v") {
			writeJSON(w, map[string]any{"code": 0})
			return
		}
		writeJSON(w, map[string]any{"data": map[string]any{"video_shelf_info": []map[string]any{{
			"series_id":   seriesID,
			"modify_time": time.Now().UnixMilli(),
		}}}})
	}))
	if _, err := store.ToggleFavorite(FavoriteItem{
		SeriesID:      seriesID,
		Title:         "Favorite",
		CoverURL:      "https://media.invalid/cover.jpg",
		TotalEpisodes: 10,
	}); err != nil {
		t.Fatalf("ToggleFavorite() error = %v", err)
	}
	if err := store.QueueFavoriteOp(seriesID, true); err != nil {
		t.Fatalf("QueueFavoriteOp() error = %v", err)
	}

	service.syncRemoteFavorites(context.Background(), service.currentFavoriteGeneration())

	mutationCalls := log.matching("bookshelf/video/update")
	shelfCalls := log.matching("bookshelf/video/list")
	if len(mutationCalls) != 1 || len(shelfCalls) != 1 {
		t.Fatalf("mutation/shelf calls = %d/%d, want 1/1", len(mutationCalls), len(shelfCalls))
	}
	ops, err := store.PendingFavoriteOps(10)
	if err != nil || len(ops) != 0 {
		t.Fatalf("pending favorites = %#v, err = %v", ops, err)
	}
	favorites, err := store.GetFavorites()
	if err != nil || len(favorites) != 1 || favorites[0].SeriesID != seriesID {
		t.Fatalf("favorites = %#v, err = %v", favorites, err)
	}
}

func TestFavoriteUploadFailureDoesNotBlockCloudPullAndRemainsRetryable(t *testing.T) {
	const pendingID = "710000000000001"
	const cloudID = "710000000000002"
	var updateCalls atomic.Int32
	var shelfCalls atomic.Int32
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "bookshelf/video/update/v"):
			if updateCalls.Add(1) == 1 {
				writeJSON(w, map[string]any{"code": 100103, "message": "PARAM_INVALID"})
				return
			}
			writeJSON(w, map[string]any{"code": 0})
		case strings.HasSuffix(r.URL.Path, "bookshelf/video/list/v"):
			call := shelfCalls.Add(1)
			items := []map[string]any{{"series_id": cloudID, "modify_time": time.Now().UnixMilli()}}
			if call > 1 {
				items = append(items, map[string]any{"series_id": pendingID, "modify_time": time.Now().UnixMilli()})
			}
			writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"video_shelf_info": items}})
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			writeJSON(w, map[string]any{"code": 0})
		}
	}))
	for _, item := range []FavoriteItem{
		{SeriesID: pendingID, Title: "Pending", CoverURL: "https://media.invalid/pending.jpg"},
		{SeriesID: cloudID, Title: "Cloud", CoverURL: "https://media.invalid/cloud.jpg"},
		{SeriesID: "710000000000003", Title: "Local only", CoverURL: "https://media.invalid/local.jpg"},
	} {
		if _, err := store.ToggleFavorite(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.QueueFavoriteOp(pendingID, true); err != nil {
		t.Fatal(err)
	}
	service.favMu.Lock()
	service.favMutationAt = time.Now().Add(-remoteSnapshotSettleDelay - time.Second)
	service.favMu.Unlock()

	if err := service.syncRemoteFavorites(context.Background(), service.currentFavoriteGeneration()); err != nil {
		t.Fatalf("syncRemoteFavorites() after pending code 100103 = %v; cloud pull should still succeed", err)
	}
	if got := shelfCalls.Load(); got != 1 {
		t.Fatalf("cloud shelf calls after failed upload = %d, want 1", got)
	}
	items, err := store.GetFavorites()
	gotFavorites := map[string]bool{}
	for _, item := range items {
		gotFavorites[item.SeriesID] = true
	}
	if err != nil || len(items) != 2 || !gotFavorites[cloudID] || !gotFavorites[pendingID] || gotFavorites["710000000000003"] {
		t.Fatalf("favorites after cloud pull = %#v, %v; want cloud favorite applied, failed pending add preserved, and unrelated local-only favorite reconciled", items, err)
	}
	ops, err := store.PendingFavoriteOps(10, service.currentSyncSession().scope)
	if err != nil || len(ops) != 1 || ops[0].SeriesID != pendingID {
		t.Fatalf("failed pending operation = %#v, %v; want retained for retry", ops, err)
	}

	if err := service.syncRemoteFavorites(context.Background(), service.currentFavoriteGeneration()); err != nil {
		t.Fatalf("syncRemoteFavorites() retry = %v", err)
	}
	ops, err = store.PendingFavoriteOps(10, service.currentSyncSession().scope)
	if err != nil || len(ops) != 0 {
		t.Fatalf("pending operation after successful retry = %#v, %v; want queue drained", ops, err)
	}
	items, err = store.GetFavorites()
	gotFavorites = map[string]bool{}
	for _, item := range items {
		gotFavorites[item.SeriesID] = true
	}
	if err != nil || len(items) != 2 || !gotFavorites[cloudID] || !gotFavorites[pendingID] {
		t.Fatalf("favorites after successful retry = %#v, %v; want both cloud favorites", items, err)
	}
	if updateCalls.Load() != 2 || shelfCalls.Load() != 2 {
		t.Fatalf("update/shelf calls = %d/%d; want failed+successful update and two pulls", updateCalls.Load(), shelfCalls.Load())
	}
}

func TestStartFavoriteSyncFetchesAuthenticatedShelf(t *testing.T) {
	log := &requestLog{}
	service, _ := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(capturedRequest{path: r.URL.Path})
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"video_shelf_info": []map[string]any{}}})
	}))

	service.StartFavoriteSync()
	service.WaitForBackgroundSync()
	if calls := log.matching("bookshelf/video/list"); len(calls) != 1 {
		t.Fatalf("bookshelf/video/list calls = %d, want one account refresh", len(calls))
	}
}

func TestFavoriteSyncFollowsPagesAndUsesShelfMetadata(t *testing.T) {
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		log.add(capturedRequest{path: r.URL.Path, body: []byte(strconv.Itoa(offset))})
		if offset == 0 {
			writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
				"has_more": true, "next_offset": 25,
				"video_shelf_info": []map[string]any{{"video_data": map[string]any{"series_id": 710000000000001, "episode_cnt": 8}, "series_title": "第一页收藏", "series_cover_url": "https://media.invalid/one.jpg"}},
			}})
			return
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"has_more":         false,
			"video_shelf_info": []map[string]any{{"series_id": "710000000000002", "modify_time": time.Now().UnixMilli(), "series_title": "第二页收藏", "series_cover_url": "https://media.invalid/two.jpg"}},
		}})
	}))

	if err := service.syncRemoteFavorites(context.Background(), service.currentFavoriteGeneration()); err != nil {
		t.Fatalf("syncRemoteFavorites() = %v", err)
	}
	items, err := store.GetFavorites()
	if err != nil || len(items) != 2 {
		t.Fatalf("synced favorites = %#v, %v; want both pages", items, err)
	}
	got := map[string]string{}
	for _, item := range items {
		got[item.SeriesID] = item.Title
	}
	if got["710000000000001"] != "第一页收藏" || got["710000000000002"] != "第二页收藏" {
		t.Fatalf("favorites from page metadata = %#v", got)
	}
	calls := log.matching("bookshelf/video/list")
	if len(calls) != 2 || string(calls[0].body) != "0" || string(calls[1].body) != "25" {
		t.Fatalf("favorite offsets = %v, want 0 then 25", calls)
	}
}

func TestFavoriteSyncKeepsIDOnlyShelfWhenOptionalDetailsFail(t *testing.T) {
	const seriesID = "710000000000009"
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "bookshelf/video/list/v") {
			t.Errorf("unexpected request path %q", r.URL.Path)
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"video_shelf_info": []map[string]any{{"series_id": seriesID, "modify_time": time.Now().UnixMilli()}},
		}})
	}))
	service.seriesBatch = func(context.Context, []string) ([]model.SeriesDetail, error) {
		return nil, errors.New("optional metadata service unavailable")
	}
	if err := service.syncRemoteFavorites(context.Background(), service.currentFavoriteGeneration()); err != nil {
		t.Fatalf("ID-only shelf should sync even when optional detail lookup fails: %v", err)
	}
	items, err := store.GetFavorites()
	if err != nil || len(items) != 1 || items[0].SeriesID != seriesID || items[0].Title != unknownFavoriteTitle {
		t.Fatalf("ID-only favorite fallback = %#v, %v", items, err)
	}
}

func TestPartialFavoriteShelfMergesWithoutDeletingLocalFavorites(t *testing.T) {
	const remoteID = "710000000000001"
	const localOnlyID = "710000000000002"
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"data": map[string]any{
			"has_more":         true,
			"video_shelf_info": []map[string]any{{"series_id": remoteID, "modify_time": time.Now().UnixMilli()}},
		}})
	}))
	if err := store.SaveFavoriteBatch([]FavoriteItem{
		{SeriesID: remoteID, Title: "已缓存收藏", CoverURL: "https://media.invalid/remote.jpg"},
		{SeriesID: localOnlyID, Title: "仅本地收藏", CoverURL: "https://media.invalid/local.jpg"},
	}); err != nil {
		t.Fatalf("SaveFavoriteBatch() error = %v", err)
	}

	items, err := service.RefreshFavorites(context.Background())
	if err == nil {
		t.Fatal("RefreshFavorites() error = nil for an incomplete shelf")
	}
	if len(items) != 2 {
		t.Fatalf("partial favorite snapshot = %#v, want both local and returned rows", items)
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		seen[item.SeriesID] = true
	}
	if !seen[remoteID] || !seen[localOnlyID] {
		t.Fatalf("partial favorite IDs = %#v, want %s and %s", seen, remoteID, localOnlyID)
	}
}

func TestShelfTimeoutDegradesToLocalFavoriteSnapshot(t *testing.T) {
	const seriesID = "710000000000001"
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(capturedRequest{path: r.URL.Path})
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusBadGateway)
	}))
	if err := store.SaveFavoriteBatch([]FavoriteItem{{
		SeriesID:      seriesID,
		Title:         "本地收藏",
		CoverURL:      "https://media.invalid/cover.jpg",
		TotalEpisodes: 12,
	}}); err != nil {
		t.Fatalf("SaveFavoriteBatch() error = %v", err)
	}

	items, err := service.RefreshFavorites(context.Background())
	if err == nil {
		t.Fatal("RefreshFavorites() error = nil for a failed remote refresh")
	}
	if len(items) != 1 || items[0].SeriesID != seriesID || items[0].Title != "本地收藏" {
		t.Fatalf("degraded favorites = %#v, want the authentic local snapshot", items)
	}
	if calls := log.matching("bookshelf/video/list"); len(calls) != 2 {
		t.Fatalf("bookshelf/video/list calls = %d, want bounded retry count 2", len(calls))
	}
}

func TestRemoteLikesReplaceLocalSet(t *testing.T) {
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(capturedRequest{path: r.URL.Path})
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"mixed_data_list": []map[string]any{{
			"series_id":        "710000000000001",
			"series_title":     "Liked Series",
			"series_cover_url": "https://media.invalid/cover.jpg",
			"video_data": map[string]any{
				"vid":                    "710000000000101",
				"title":                  "Episode",
				"episode_cnt":            10,
				"user_digg_timestamp_ms": time.Now().UnixMilli(),
			},
		}}}})
	}))
	if _, err := store.ToggleLike(LikeItem{SeriesID: "710000000000002", EpisodeID: "old"}); err != nil {
		t.Fatalf("seed local like error = %v", err)
	}

	if err := service.syncRemoteLikes(context.Background(), service.currentLikeGeneration()); err != nil {
		t.Fatalf("syncRemoteLikes() error = %v", err)
	}

	likes, err := store.GetLikes()
	if err != nil {
		t.Fatalf("GetLikes() error = %v", err)
	}
	if len(likes) != 1 || likes[0].SeriesID != "710000000000001" || likes[0].EpisodeID != "710000000000101" {
		t.Fatalf("remote likes = %+v", likes)
	}
	if len(log.matching("ugc/action/mget")) != 1 {
		t.Fatalf("remote like calls = %d, want 1", len(log.matching("ugc/action/mget")))
	}
}

func TestRemoteLikesAcceptNumericNestedIDsAndSeriesMetadata(t *testing.T) {
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"mixed_data_list": []map[string]any{{
			"video_data": map[string]any{
				"series_id":    int64(710000000000001),
				"vid":          int64(710000000000101),
				"episode_cnt":  10,
				"video_detail": map[string]any{"series_title": "内嵌系列标题"},
			},
		}}}})
	}))
	if err := service.syncRemoteLikes(context.Background(), service.currentLikeGeneration()); err != nil {
		t.Fatalf("syncRemoteLikes() = %v", err)
	}
	likes, err := store.GetLikes()
	if err != nil || len(likes) != 1 {
		t.Fatalf("numeric nested likes = %#v, %v", likes, err)
	}
	if likes[0].SeriesID != "710000000000001" || likes[0].EpisodeID != "710000000000101" || likes[0].Title != "内嵌系列标题" {
		t.Fatalf("numeric nested like row = %+v", likes[0])
	}
}

func TestRefreshLikesRetainsLocalSnapshotWhenRemoteRefreshFails(t *testing.T) {
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 100103, "message": "PARAM_INVALID"})
	}))
	if err := store.ReplaceLikeBatch([]LikeItem{{
		SeriesID: "710000000000001", EpisodeID: "710000000000101", Title: "本地点赞", CoverURL: "https://media.invalid/cover.jpg",
	}}); err != nil {
		t.Fatal(err)
	}

	items, err := service.RefreshLikes(context.Background())
	if err == nil {
		t.Fatal("RefreshLikes() error = nil for a failed remote refresh")
	}
	if len(items) != 1 || items[0].EpisodeID != "710000000000101" || items[0].Title != "本地点赞" {
		t.Fatalf("degraded likes = %#v, want the authentic local snapshot", items)
	}
	stored, storeErr := store.GetLikes()
	if storeErr != nil || len(stored) != 1 {
		t.Fatalf("failed refresh changed local likes: %#v, %v", stored, storeErr)
	}
}

func TestRefreshLikesHandlesSingleEmptyPage(t *testing.T) {
	for _, tc := range []struct {
		name, body    string
		seed, wantErr bool
	}{
		{"omitted", `{"code":0,"data":{}}`, false, false},
		{"null", `{"code":0,"data":{"mixed_data_list":null}}`, false, false},
		{"explicit empty replaces cached rows", `{"code":0,"data":{"mixed_data_list":[]}}`, true, false},
		{"omitted does not replace cached rows", `{"code":0,"data":{}}`, true, true},
		{"omitted with more pages", `{"code":0,"data":{"has_more":true}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &requestLog{}
			service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(capturedRequest{path: r.URL.Path})
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			if tc.seed {
				if err := store.ReplaceLikeBatch([]LikeItem{{SeriesID: "710000000000001", EpisodeID: "710000000000101", Title: "Local"}}); err != nil {
					t.Fatal(err)
				}
			}
			items, err := service.RefreshLikes(context.Background())
			wantRows := 0
			if tc.seed && tc.wantErr {
				wantRows = 1
			}
			if (err != nil) != tc.wantErr || len(items) != wantRows {
				t.Fatalf("RefreshLikes() = %+v, %v; want %d rows, error=%v", items, err, wantRows, tc.wantErr)
			}
			if calls := len(log.matching("ugc/action/mget")); calls != 1 {
				t.Fatalf("likes calls = %d, want 1", calls)
			}
		})
	}
}

func TestRemoteLikesFollowPagination(t *testing.T) {
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		log.add(capturedRequest{path: r.URL.Path, body: []byte(strconv.Itoa(offset))})
		hasMore := offset == 0
		nextOffset := 0
		ids := []string{"710000000000001", "710000000000002"}
		if offset != 0 {
			ids = []string{"710000000000003"}
			nextOffset = 2
		}
		rows := make([]map[string]any, 0, len(ids))
		for i, seriesID := range ids {
			rows = append(rows, map[string]any{
				"series_id":    seriesID,
				"series_title": "Like " + strconv.Itoa(offset+i+1),
				"video_data": map[string]any{
					"vid":         fmt.Sprintf("7100000000001%02d", offset+i+1),
					"episode_cnt": 10,
				},
			})
		}
		writeJSON(w, map[string]any{
			"code":     0,
			"has_more": hasMore,
			"data": map[string]any{
				"has_more":        hasMore,
				"next_offset":     nextOffset,
				"mixed_data_list": rows,
			},
		})
	}))
	if _, err := store.ToggleLike(LikeItem{SeriesID: "710000000000004", EpisodeID: "old"}); err != nil {
		t.Fatalf("seed local like error = %v", err)
	}

	if err := service.syncRemoteLikes(context.Background(), service.currentLikeGeneration()); err != nil {
		t.Fatalf("syncRemoteLikes() error = %v", err)
	}

	likes, err := store.GetLikes()
	if err != nil {
		t.Fatalf("GetLikes() error = %v", err)
	}
	if len(likes) != 3 {
		t.Fatalf("remote likes = %+v, want three paginated rows", likes)
	}
	calls := log.matching("ugc/action/mget")
	if len(calls) != 2 || string(calls[0].body) != "0" || string(calls[1].body) != "2" {
		t.Fatalf("like page offsets = %v, want 0 then 2", calls)
	}
}

func TestRemoteReservationsUpgradeOnlineStateAndNotify(t *testing.T) {
	const seriesID = "710000000000001"
	log := &requestLog{}
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(capturedRequest{path: r.URL.Path})
		online, _ := strconv.ParseBool(r.URL.Query().Get("is_online"))
		items := []map[string]any{}
		if online {
			items = []map[string]any{{
				"item_id":           "schedule-1",
				"name":              "Schedule title",
				"expected_rec_text": "already online",
				"is_online":         true,
				"subscribe_data": map[string]any{
					"series_id_str": seriesID,
					"title":         "Online Series",
					"cover":         "https://media.invalid/cover.jpg",
				},
			}}
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"subscribe_items": items}})
	}))
	var notifications []Notification
	service.notify = func(_ context.Context, notification Notification) {
		notifications = append(notifications, notification)
	}
	if _, err := store.ToggleReservation(ReservationItem{
		SeriesID: seriesID,
		Title:    "Offline Series",
		Note:     "预约中",
	}); err != nil {
		t.Fatalf("seed reservation error = %v", err)
	}

	results, err := service.syncRemoteReservations(context.Background(), service.currentReservationGeneration())
	if err != nil {
		t.Fatalf("syncRemoteReservations() error = %v", err)
	}
	if len(results) != 1 || !results[0].IsOnline || results[0].SeriesID != seriesID || results[0].Title != "Online Series" {
		t.Fatalf("remote reservations = %+v", results)
	}
	if len(notifications) != 1 || notifications[0].SeriesID != seriesID {
		t.Fatalf("notifications = %+v", notifications)
	}
	if len(log.matching("subscribe/list")) != 2 {
		t.Fatalf("reservation calls = %d, want online and offline", len(log.matching("subscribe/list")))
	}
	if _, err := service.syncRemoteReservations(context.Background(), service.currentReservationGeneration()); err != nil {
		t.Fatal(err)
	}
	if len(notifications) != 1 {
		t.Fatalf("refresh repeated the release notification: %+v", notifications)
	}
}

func TestRemoteReservationsDoNotAnnouncePreviouslyUnseenReleasedSeries(t *testing.T) {
	const pendingID, releasedID = "710000000000001", "710000000000002"
	service, store := newSyncTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		online, _ := strconv.ParseBool(r.URL.Query().Get("is_online"))
		id := pendingID
		if online {
			id = releasedID
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"subscribe_items": []map[string]any{{
			"item_id": id, "name": "预约剧", "is_online": online,
		}}}})
	}))
	if _, err := store.ToggleReservation(ReservationItem{SeriesID: pendingID, Title: "待上线预约"}); err != nil {
		t.Fatal(err)
	}
	var notifications []Notification
	service.notify = func(_ context.Context, notification Notification) {
		notifications = append(notifications, notification)
	}
	for range 2 {
		results, err := service.syncRemoteReservations(context.Background(), service.currentReservationGeneration())
		if err != nil || len(results) != 2 {
			t.Fatalf("reservation sync = %+v, %v", results, err)
		}
	}
	if len(notifications) != 0 {
		t.Fatalf("old released rows from another device were announced as newly released: %+v", notifications)
	}
}
