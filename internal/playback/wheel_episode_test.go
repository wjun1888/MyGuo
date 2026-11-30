package playback

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"myguo/internal/ipc"
)

func TestWheelEpisodeBoundsDoNotContinueSeason(t *testing.T) {
	b := &testBackend{nextSeason: &ipc.SeriesCard{ID: "next-season", EpisodeCount: 4}}
	c, _ := newControllerTest(t, b)
	c.Play("book", 1, 0, 1)
	waitSource(t, c, "book", 1)
	c.Command("wheelEpisode", 1)
	barrier(t, c)
	if c.Snapshot().Playback.EpisodeNum != 1 {
		t.Fatal("disabled wheel navigated")
	}
	p := c.Snapshot().Preferences
	p.WheelEpisodes = true
	c.Command("preferences", p)
	c.Command("wheelEpisode", -1)
	barrier(t, c)
	if s := c.Snapshot(); s.Notice != "已经是第一集" || s.Playback.EpisodeNum != 1 {
		t.Fatalf("first boundary: %+v", s)
	}
	c.Command("wheelEpisode", 1)
	waitSource(t, c, "book", 2)
	c.Command("wheelEpisode", -1)
	waitSource(t, c, "book", 1)
	c.Command("episode", 4)
	waitSource(t, c, "book", 4)
	c.Command("wheelEpisode", 1)
	barrier(t, c)
	if s := c.Snapshot(); s.Notice != "已经是最后一集" || s.Playback.SeriesID != "book" || s.Playback.EpisodeNum != 4 || s.Loading {
		t.Fatalf("last boundary: %+v", s)
	}
	c.Command("panel", "settings")
	c.Command("wheelEpisode", -1)
	barrier(t, c)
	if c.Snapshot().Playback.EpisodeNum != 4 {
		t.Fatal("panel did not block wheel")
	}
	c.Command("panel", "settings")
	c.Command("next", nil)
	waitSource(t, c, "next-season", 1) // existing next behavior stays intact
}

func TestWheelBoundaryNoticeExpiresWithoutClearingLaterFeedback(t *testing.T) {
	c := &Controller{scene: 1}
	c.showWheelNotice("已经是第一集")
	deadline := c.wheelNotice.until
	c.expireWheelNotice(deadline.Add(-time.Millisecond))
	if c.state.Notice == "" {
		t.Fatal("notice expired early")
	}
	c.expireWheelNotice(deadline)
	if c.state.Notice != "" {
		t.Fatal("boundary notice remained")
	}
	c.showWheelNotice("已经是最后一集")
	c.state.Notice = "播放设置保存失败，请检查磁盘空间"
	c.expireWheelNotice(c.wheelNotice.until)
	if c.state.Notice != "播放设置保存失败，请检查磁盘空间" {
		t.Fatal("later feedback was erased")
	}
	c.showWheelNotice("已经是第一集")
	c.scene++
	c.expireWheelNotice(c.wheelNotice.until)
	if c.state.Notice == "" {
		t.Fatal("another scene's feedback was erased")
	}
}

func TestWheelEpisodePreferenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "preferences.json")
	if LoadPreferences(path).WheelEpisodes {
		t.Fatal("must default off")
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"rate":1,"volume":1,"fit":"contain"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if LoadPreferences(path).WheelEpisodes {
		t.Fatal("legacy preferences must keep the gesture off")
	}
	p := DefaultPreferences()
	p.WheelEpisodes = true
	if err := SavePreferences(path, p); err != nil {
		t.Fatal(err)
	}
	if got := LoadPreferences(path); got != p {
		t.Fatalf("preferences changed: %+v", got)
	}
}
