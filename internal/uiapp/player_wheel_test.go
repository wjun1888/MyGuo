package uiapp

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"myguo/internal/playback"
)

func TestPlayerWheelBurstThresholdCooldownAndMomentum(t *testing.T) {
	var g playerWheelGesture
	now := time.Now()
	sample := func(ms int, dy float32, momentum bool, want int) {
		t.Helper()
		if got := g.consume(ui.InputEvent{Time: now.Add(time.Duration(ms) * time.Millisecond), DY: dy, Momentum: momentum}); got != want {
			t.Fatalf("sample %d = %d, want %d", ms, got, want)
		}
	}
	sample(0, 20, false, 0)
	sample(20, 20, false, 0)
	sample(40, 40, false, 1)
	for ms := 60; ms <= 1800; ms += 20 {
		sample(ms, 120, false, 0)
	}
	sample(1820, 120, true, 0)
	sample(2400, -80, false, -1)
	sample(2800, 120, false, 0) // new gesture within cooldown
	sample(3000, 120, false, 0)
	sample(3200, 120, false, 0) // cannot trigger midway through it
	sample(3600, 80, false, 1)
	sample(4600, -50, false, 0)
	sample(4620, 40, false, 0) // reversing starts accumulation afresh
	sample(4640, 40, false, 1)
}

func TestPlayerWheelOnlyPictureAndEnabledSetting(t *testing.T) {
	for _, precise := range []bool{false, true} {
		t.Run(map[bool]string{false: "mouse", true: "touchpad"}[precise], func(t *testing.T) {
			p := newNativeUIPlayer()
			p.state.Mode = playback.Series
			a := NewTestApp()
			a.SetMediaHost(&MediaHost{controller: p})
			a.OpenView("recommend")
			tt := ui.NewTester(a.Render, 1280, 820)
			tt.Advance(200 * time.Millisecond)
			stage, _ := tt.Find("播放画面")
			x, y := stage.X+stage.W*.25, stage.Y+stage.H*.5
			wheel := func(x, y, dy float32) {
				if precise {
					tt.Scroll(x, y, 0, dy)
				} else {
					tt.Wheel(x, y, 0, dy)
				}
				tt.Frame()
			}
			count := func() int {
				n := 0
				for _, cmd := range p.commands {
					if cmd == "wheelEpisode" {
						n++
					}
				}
				return n
			}
			wheel(x, y, 120)
			if count() != 0 {
				t.Fatal("default-off gesture navigated")
			}
			p.state.Preferences.WheelEpisodes = true
			tt.Frame()
			wheel(x, y, 0)
			tt.Wheel(x, y, 120, 5)
			tt.Wheel(100, 400, 0, 120) // sidebar, outside the player
			seek, _ := tt.AccessByRole(ui.RoleSlider, "播放进度")
			wheel(seek.Bounds.X+seek.Bounds.W/2, seek.Bounds.Y+seek.Bounds.H/2, 120)
			if count() != 0 {
				t.Fatal("horizontal scroll or another control navigated")
			}
			wheel(x, y, 35)
			if count() != 0 {
				t.Fatal("small scroll navigated")
			}
			wheel(x, y, 45)
			if count() != 1 || p.values["wheelEpisode"] != 1 {
				t.Fatal("threshold did not navigate down once")
			}
			wheel(x, y, 120)
			if count() != 1 {
				t.Fatal("one burst skipped episodes")
			}
			tt.Advance(time.Second)
			wheel(x, y, -120)
			if count() != 2 || p.values["wheelEpisode"] != -1 {
				t.Fatal("upward scroll did not navigate back")
			}
			p.state.Panel = "episodes"
			tt.Frame()
			tt.Advance(time.Second)
			list, ok := tt.AccessByRole(ui.RoleList, "")
			if !ok {
				t.Fatal("missing episode list")
			}
			wheel(list.Bounds.X+list.Bounds.W/2, list.Bounds.Y+list.Bounds.H/2, 120)
			tt.Advance(300 * time.Millisecond)
			first, _ := a.playerEpisodesList.Visible()
			if count() != 2 || first <= 0 {
				t.Fatal("episode list did not scroll independently")
			}
			wheel(x, y, 120)
			if count() != 2 {
				t.Fatal("open panel allowed picture navigation")
			}
			p.state.Panel = "settings"
			tt.Frame()
			setting, ok := tt.AccessByRole(ui.RoleSwitch, "滚轮切换剧集")
			if !ok || !setting.Checked {
				t.Fatal("missing enabled wheel setting")
			}
			exportAuditScreenshot(t, tt, "player-wheel-settings")
			tt.ClickAt(setting.Bounds.X+setting.Bounds.W/2, setting.Bounds.Y+setting.Bounds.H/2)
			prefs, ok := p.values["preferences"].(playback.Preferences)
			if !ok || prefs.WheelEpisodes {
				t.Fatal("switch did not send disabled preferences")
			}
			p.state.Preferences = prefs
			p.state.Panel = ""
			tt.Frame()
			tt.Advance(time.Second)
			wheel(x, y, 120)
			if count() != 2 {
				t.Fatal("disabled gesture navigated")
			}
			tt.Key(0, ui.KeyDown)
			if p.commands[len(p.commands)-1] != "next" {
				t.Fatal("wheel setting affected keyboard navigation")
			}
		})
	}
}

func TestPlayerWheelDoesNotCaptureCommentsOrDanmaku(t *testing.T) {
	for _, panel := range []string{"comments", "danmaku-items"} {
		t.Run(panel, func(t *testing.T) {
			p := newNativeUIPlayer()
			p.state.Preferences.WheelEpisodes = true
			p.state.Panel = panel
			a := NewTestApp()
			a.SetMediaHost(&MediaHost{controller: p})
			a.OpenView("recommend")
			tt := ui.NewTester(a.Render, 1280, 820)
			tt.Advance(200 * time.Millisecond)
			picture, _ := tt.Find("播放画面")
			tt.Scroll(picture.X+picture.W*.25, picture.Y+picture.H/2, 0, 120)
			for _, cmd := range p.commands {
				if cmd == "wheelEpisode" {
					t.Fatal("panel allowed navigation")
				}
			}
		})
	}
}
