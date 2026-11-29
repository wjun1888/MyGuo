package playerengine

import (
	"context"
	"errors"
	"fmt"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"myguo/internal/avkit"
)

type fakeSystemVideo struct {
	check        func()
	s            avkit.Status
	rate, volume float64
	muted        bool
	closes       int
}

type fakePiPWindow struct{ invalidations int }

func (w *fakePiPWindow) Close()                 {}
func (w *fakePiPWindow) Invalidate()            { w.invalidations++ }
func (w *fakePiPWindow) Minimize()              {}
func (w *fakePiPWindow) OnClosed(func()) func() { return func() {} }
func (w *fakePiPWindow) Show()                  {}

func (v *fakeSystemVideo) play()          { v.check(); v.s.Playing = true }
func (v *fakeSystemVideo) pause()         { v.check(); v.s.Playing = false }
func (v *fakeSystemVideo) seek(n float64) { v.check(); v.s.Position = n }
func (v *fakeSystemVideo) configure(r, vol float64, m bool) {
	v.check()
	v.rate, v.volume, v.muted = r, vol, m
}
func (v *fakeSystemVideo) snapshot() avkit.Status  { v.check(); return v.s }
func (v *fakeSystemVideo) player() *ui.VideoPlayer { v.check(); return nil }
func (v *fakeSystemVideo) close()                  { v.check(); v.closes++ }

func TestSystemPlayerPreservesIntentAcrossLoadAndClearsFailedSources(t *testing.T) {
	onMain := false
	dispatch := func(fn func()) { onMain = true; defer func() { onMain = false }(); fn() }
	check := func() {
		if !onMain {
			t.Fatal("video call escaped the UI dispatcher")
		}
	}
	var videos []*fakeSystemVideo
	p := newSystemPlayer(func(url string) (systemVideo, error) {
		check()
		if url == "failed" {
			return nil, errors.New("source failure")
		}
		v := &fakeSystemVideo{check: check, s: avkit.Status{Ready: true, Displayed: true, Duration: 60}}
		videos = append(videos, v)
		return v, nil
	}, dispatch)
	p.Configure(1.5, .3, true, "cover")
	if err := p.Load("first"); err != nil {
		t.Fatal(err)
	}
	if p.Snapshot().Playing || videos[0].rate != 1.5 || videos[0].volume != .3 || !videos[0].muted {
		t.Fatal("loading lost configuration or started playing before controller intent")
	}
	p.Play()
	p.Seek(12)
	if s := p.Snapshot(); !s.Playing || s.Position != 12 || !s.Displayed {
		t.Fatalf("status = %+v", s)
	}
	p.Seek(math.NaN())
	p.Seek(math.Inf(1))
	if p.Snapshot().Position != 12 {
		t.Fatal("invalid seek changed the clock")
	}
	p.Preroll()
	if p.Snapshot().Playing {
		t.Fatal("background preroll played audio")
	}
	if err := p.Load("second"); err != nil {
		t.Fatal(err)
	}
	if videos[0].closes != 1 || p.Snapshot().Position != 0 || p.Snapshot().Playing {
		t.Fatal("reload retained stale media")
	}
	if err := p.Load("failed"); err == nil {
		t.Fatal("source error was swallowed")
	}
	if s := p.Snapshot(); s.Ready || s.Displayed || s.Position != 0 {
		t.Fatalf("failed load retained old frame/clock: %+v", s)
	}
	if videos[1].closes != 1 {
		t.Fatal("failed replacement leaked old player")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p.Close()
	p.Play()
	if err := p.Load("third"); err == nil {
		t.Fatal("closed player reopened")
	}
}

func TestSystemPlayerSerializesConcurrentControllerAndRendererCalls(t *testing.T) {
	type work struct {
		fn   func()
		done chan struct{}
	}
	queue := make(chan work)
	onMain := false
	go func() {
		for w := range queue {
			onMain = true
			w.fn()
			onMain = false
			close(w.done)
		}
	}()
	defer close(queue)
	dispatch := func(fn func()) { done := make(chan struct{}); queue <- work{fn, done}; <-done }
	v := &fakeSystemVideo{check: func() {
		if !onMain {
			t.Error("unmarshaled video access")
		}
	}}
	p := newSystemPlayer(func(string) (systemVideo, error) { v.check(); return v, nil }, dispatch)
	if err := p.Load("test"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			for j := 0; j < 20; j++ {
				p.Configure(1, .5, false, "contain")
				p.Play()
				p.Seek(float64(j))
				p.Snapshot()
				p.VideoPlayer()
				p.Pause()
			}
		})
	}
	wg.Wait()
	p.Close()
	if v.closes != 1 {
		t.Fatal("player was not released exactly once")
	}
}

func TestSystemPlayerPiPRequiresFrameAndHonorsCancellation(t *testing.T) {
	p := newSystemPlayer(func(string) (systemVideo, error) {
		return &fakeSystemVideo{check: func() {}}, nil
	}, func(fn func()) { fn() })
	if err := p.TogglePictureInPicture(context.Background()); err == nil {
		t.Fatal("empty player entered PiP")
	}
	if err := p.Load("test"); err != nil {
		t.Fatal(err)
	}
	if err := p.TogglePictureInPicture(context.Background()); err == nil {
		t.Fatal("loading player entered PiP")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.TogglePictureInPicture(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("PiP cancellation = %v", err)
	}
}

func TestSystemPlayerDefersStartupSeekUntilAFrameIsReady(t *testing.T) {
	v := &fakeSystemVideo{check: func() {}}
	p := newSystemPlayer(func(string) (systemVideo, error) { return v, nil }, func(fn func()) { fn() })
	if err := p.Load("first"); err != nil {
		t.Fatal(err)
	}
	p.Seek(25)
	p.Play()
	if p.Snapshot().Position != 0 {
		t.Fatal("seek before readiness was sent to the media engine")
	}
	v.s.Ready, v.s.Displayed = true, true
	if s := p.Snapshot(); s.Position != 25 || !s.Playing {
		t.Fatalf("pending startup seek was not applied: %+v", s)
	}
	v.s.Ready = false
	p.Seek(40)
	if err := p.Load("replacement"); err != nil {
		t.Fatal(err)
	}
	v.s.Position, v.s.Ready = 0, true
	if p.Snapshot().Position != 0 {
		t.Fatal("source replacement inherited a pending seek")
	}
}

func TestSystemPlayerKeepsWakingPiPUntilFirstFrame(t *testing.T) {
	v := &fakeSystemVideo{check: func() {}}
	p := newSystemPlayer(func(string) (systemVideo, error) { return v, nil }, func(fn func()) { fn() })
	window := &fakePiPWindow{}
	p.pip = window

	var scheduled []func()
	p.after = func(delay time.Duration, fn func()) *time.Timer {
		if delay != pipFrameWakeInterval {
			t.Fatalf("PiP wake interval = %v", delay)
		}
		scheduled = append(scheduled, fn)
		return nil
	}
	if err := p.Load("pip episode"); err != nil {
		t.Fatal(err)
	}
	if window.invalidations != 1 || len(scheduled) != 1 {
		t.Fatalf("initial PiP state: invalidations=%d scheduled=%d", window.invalidations, len(scheduled))
	}

	firstWake := scheduled[0]
	firstWake()
	if window.invalidations != 2 || len(scheduled) != 2 {
		t.Fatalf("PiP stopped waking before the first frame: invalidations=%d scheduled=%d", window.invalidations, len(scheduled))
	}

	v.s.Ready = true
	secondWake := scheduled[1]
	secondWake()
	if window.invalidations != 2 || len(scheduled) != 2 {
		t.Fatalf("PiP kept waking after its first frame: invalidations=%d scheduled=%d", window.invalidations, len(scheduled))
	}
}

func TestSystemPiPButtonsReportUserIntentWithoutWaitingForAPoll(t *testing.T) {
	v := &fakeSystemVideo{check: func() {}, s: avkit.Status{Ready: true}}
	p := newSystemPlayer(func(string) (systemVideo, error) { return v, nil }, func(fn func()) { fn() })
	var intents []bool
	p.SetPlaybackIntentHandler(func(paused bool) { intents = append(intents, paused) })
	if err := p.Load("test"); err != nil {
		t.Fatal(err)
	}
	p.Play()
	if len(intents) != 0 {
		t.Fatal("controller play was reported as a user action")
	}
	p.togglePiPPlayback()
	if v.s.Playing || len(intents) != 1 || !intents[0] {
		t.Fatal("PiP pause did not immediately report intent")
	}
	p.togglePiPPlayback()
	if !v.s.Playing || len(intents) != 2 || intents[1] {
		t.Fatal("PiP resume did not immediately report intent")
	}
	p.Close()
	p.togglePiPPlayback()
	if len(intents) != 2 {
		t.Fatal("closed PiP reported another user action")
	}
}

func TestPiPControlsExposeLargeAccessibleActions(t *testing.T) {
	playing := false
	playbackToggles := 0
	minimized := 0
	returnedToMain := 0
	view := func(c *ui.Context) {
		ui.Box(c).Fill().Background(ui.RGB(0, 0, 0)).Children(func() {
			renderPiPControls(c, playing, func() {
				playing = !playing
				playbackToggles++
			}, func() { minimized++ }, func() { returnedToMain++ })
		})
	}
	tt := ui.NewTester(view, pipWindowMinWidth, pipWindowMinHeight)

	play, ok := tt.Find("继续播放")
	if !ok {
		t.Fatal("PiP is missing its accessible play action")
	}
	back, ok := tt.Find("返回主窗口")
	if !ok {
		t.Fatal("PiP is missing its accessible return action")
	}
	_, ok = tt.Find("最小化画中画")
	if !ok {
		t.Fatal("PiP is missing its accessible minimize action")
	}
	if play.W < 48 || play.H < 44 {
		t.Fatalf("play hit target is too small: %+v", play)
	}
	if play.X < 0 || play.Y < 0 || play.X+play.W > pipWindowMinWidth || play.Y+play.H > pipWindowMinHeight {
		t.Fatalf("play control is outside the minimum PiP window: %+v", play)
	}
	if back.X < 0 || back.Y < 0 || back.X+back.W > pipWindowMinWidth || back.Y+back.H > pipWindowMinHeight {
		t.Fatalf("return control is outside the minimum PiP window: %+v", back)
	}
	if back.X < play.X+play.W {
		t.Fatalf("controls overlap: play=%+v return=%+v", play, back)
	}
	if err := tt.Click("最小化画中画"); err != nil {
		t.Fatal(err)
	}
	if minimized != 1 {
		t.Fatal("minimize action did not activate")
	}
	if err := tt.Click("继续播放"); err != nil {
		t.Fatal(err)
	}
	if !playing || playbackToggles != 1 {
		t.Fatal("play action did not toggle playback")
	}
	tt.Frame()
	if _, ok := tt.Find("暂停播放"); !ok {
		t.Fatal("playing state does not expose the pause action")
	}
	if err := tt.Click("返回主窗口"); err != nil {
		t.Fatal(err)
	}
	if returnedToMain != 1 {
		t.Fatal("return action did not activate")
	}
}

func TestPiPSurfaceDragAndClickWithoutStealingControlClicks(t *testing.T) {
	playing := true
	toggles, drags, minimizeClicks, returnClicks := 0, 0, 0, 0
	var drag pipDragGesture
	view := func(c *ui.Context) {
		ui.Box(c).Fill().Background(ui.RGB(0, 0, 0)).Children(func() {
			renderPiPSurface(c, playing, func() {
				playing = !playing
				toggles++
			}, func(ev ui.InputEvent) {
				drag.observe(ev, 400, 225, func() { drags++ })
			}, func() bool { return drag.shouldToggle() })
			renderPiPDragHandle(c)
			renderPiPControls(c, playing, func() {
				playing = !playing
				toggles++
			}, func() { minimizeClicks++ }, func() { returnClicks++ })
		})
	}
	tt := ui.NewTester(view, 400, 225)
	if _, ok := tt.Find("播放画面，点击暂停"); !ok {
		t.Fatal("playing video surface is missing its accessible pause label")
	}
	handle, ok := tt.Find("拖动画中画窗口")
	if !ok || handle.W <= 0 || handle.H < 44 {
		t.Fatalf("PiP is missing a usable custom titlebar drag handle: %+v", handle)
	}
	surface, _ := tt.Find("播放画面，点击暂停")
	tt.ClickAt(surface.X+surface.W/2, surface.Y+surface.H/2)
	if playing || toggles != 1 {
		t.Fatal("surface click did not toggle the current playback state")
	}
	surface, _ = tt.Find("播放画面，切换暂停或继续")
	tt.Press(surface.X+surface.W/2, surface.Y+surface.H/2)
	tt.Move(surface.X+surface.W/2+12, surface.Y+surface.H/2+4)
	tt.Release(surface.X+surface.W/2+12, surface.Y+surface.H/2+4)
	if drags != 1 || toggles != 1 {
		t.Fatalf("held surface movement should drag without toggling: drags=%d toggles=%d", drags, toggles)
	}
	tt.ClickAt(surface.X+surface.W/2, surface.Y+surface.H/2)
	if toggles != 2 || !playing {
		t.Fatal("surface click after drag did not toggle playback")
	}
	minimize, _ := tt.Find("最小化画中画")
	tt.ClickAt(minimize.X+minimize.W/2, minimize.Y+minimize.H/2)
	back, _ := tt.Find("返回主窗口")
	tt.ClickAt(back.X+back.W/2, back.Y+back.H/2)
	if toggles != 2 || minimizeClicks != 1 || returnClicks != 1 {
		t.Fatalf("surface click layer stole control events: toggle=%d minimize=%d return=%d", toggles, minimizeClicks, returnClicks)
	}
	screenshotDir := "/tmp/mygo-ui-bugs/pip-drag"
	if err := os.MkdirAll(screenshotDir, 0755); err != nil {
		t.Fatal(err)
	}
	screenshot, err := os.Create(filepath.Join(screenshotDir, "pip-controls.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(screenshot, tt.Image()); err != nil {
		screenshot.Close()
		t.Fatal(err)
	}
	if err := screenshot.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPiPDragGestureSeparatesClickDragAndControls(t *testing.T) {
	var drag pipDragGesture
	drags := 0
	begin := func() { drags++ }
	drag.observe(ui.InputEvent{Kind: ui.InputPointerDown, Button: 0, X: 70, Y: 70}, 400, 225, begin)
	drag.observe(ui.InputEvent{Kind: ui.InputPointerUp, Button: 0, X: 70, Y: 70}, 400, 225, begin)
	if !drag.shouldToggle() || drags != 0 {
		t.Fatal("stationary surface click was treated as a drag")
	}
	drag.observe(ui.InputEvent{Kind: ui.InputPointerDown, Button: 0, X: 70, Y: 70}, 400, 225, begin)
	drag.observe(ui.InputEvent{Kind: ui.InputPointerMove, Button: 0, X: 80, Y: 73}, 400, 225, begin)
	drag.observe(ui.InputEvent{Kind: ui.InputPointerUp, Button: 0, X: 80, Y: 73}, 400, 225, begin)
	if drag.shouldToggle() || drags != 1 {
		t.Fatal("surface drag was not started once or would also toggle playback")
	}
	drag.observe(ui.InputEvent{Kind: ui.InputPointerDown, Button: 0, X: 350, Y: 200}, 400, 225, begin)
	drag.observe(ui.InputEvent{Kind: ui.InputPointerMove, Button: 0, X: 360, Y: 205}, 400, 225, begin)
	drag.observe(ui.InputEvent{Kind: ui.InputPointerUp, Button: 0, X: 360, Y: 205}, 400, 225, begin)
	if !drag.shouldToggle() || drags != 1 {
		t.Fatal("control cluster gesture started moving the window or lost its click")
	}
}

func TestPiPDragHandleDoesNotOverlapControlsAtSmallSizes(t *testing.T) {
	for _, size := range []struct{ width, height int }{{240, 160}, {270, 480}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			view := func(c *ui.Context) {
				ui.Box(c).Fill().Background(ui.RGB(0, 0, 0)).Children(func() {
					renderPiPSurface(c, true, func() {}, func(ui.InputEvent) {}, func() bool { return true })
					renderPiPDragHandle(c)
					renderPiPControls(c, true, func() {}, func() {}, func() {})
				})
			}
			tt := ui.NewTester(view, size.width, size.height)
			handle, ok := tt.Find("拖动画中画窗口")
			if !ok {
				t.Fatal("missing drag handle")
			}
			for _, label := range []string{"暂停播放", "最小化画中画", "返回主窗口"} {
				control, ok := tt.Find(label)
				if !ok {
					t.Fatalf("missing control %q", label)
				}
				overlaps := handle.X < control.X+control.W && handle.X+handle.W > control.X &&
					handle.Y < control.Y+control.H && handle.Y+handle.H > control.Y
				if overlaps {
					t.Errorf("drag handle overlaps %q at %dx%d: handle=%+v control=%+v", label, size.width, size.height, handle, control)
				}
			}
		})
	}
}

func TestPiPWindowSizeFollowsVideoAspectWithinBounds(t *testing.T) {
	tests := []struct {
		name          string
		width, height int
		want          pipWindowSize
	}{
		{name: "landscape", width: 1920, height: 1080, want: pipWindowSize{480, 270}},
		{name: "portrait", width: 1080, height: 1920, want: pipWindowSize{270, 480}},
		{name: "unknown defaults landscape", want: pipWindowSize{480, 270}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pipWindowSizeForFrame(tt.width, tt.height)
			if got != tt.want {
				t.Fatalf("pipWindowSizeForFrame(%d, %d) = %+v, want %+v", tt.width, tt.height, got, tt.want)
			}
			if got.width < pipWindowMinWidth || got.width > pipWindowMaxWidth || got.height < pipWindowMinHeight || got.height > pipWindowMaxHeight {
				t.Fatalf("size outside bounds: %+v", got)
			}
		})
	}
	for _, size := range []pipWindowSize{
		pipWindowSizeForFrame(1, 10000), pipWindowSizeForFrame(10000, 1), pipWindowSizeForFrame(8000, 4000),
	} {
		if size.width < pipWindowMinWidth || size.width > pipWindowMaxWidth || size.height < pipWindowMinHeight || size.height > pipWindowMaxHeight {
			t.Fatalf("extreme frame produced out-of-range PiP size: %+v", size)
		}
	}
}

func TestPiPWindowStateTracksAspectAcrossReopens(t *testing.T) {
	landscape := pipWindowStateKey(1920, 1080)
	if landscape != pipWindowStateKey(1280, 720) {
		t.Fatalf("equivalent landscape ratios have different state keys: %q and %q", landscape, pipWindowStateKey(1280, 720))
	}
	if landscape == pipWindowStateKey(1080, 1920) {
		t.Fatal("portrait and landscape windows would reuse stale resized bounds")
	}
	if got, want := pipWindowStateKey(0, 0), pipWindowStateKey(16, 9); got != want {
		t.Fatalf("unknown dimensions state key = %q, want default %q", got, want)
	}
}

func TestPiPWindowOptionsHideChromeAndRemainMinimizable(t *testing.T) {
	opts := pipWindowOptions(pipWindowSize{width: 270, height: 480}, "pip-0.56")
	if opts.Width != 270 || opts.Height != 480 {
		t.Fatalf("window size = %dx%d, want portrait dimensions", opts.Width, opts.Height)
	}
	if opts.StateKey != "pip-0.56" {
		t.Fatalf("window state key = %q", opts.StateKey)
	}
	if opts.TitleBarStyle != "hidden" || !opts.HideWindowButtons {
		t.Fatalf("native title bar controls were not hidden: %+v", opts)
	}
	if opts.SkipTaskbar || opts.DisableMinimize {
		t.Fatalf("minimized PiP would not have a taskbar recovery path: %+v", opts)
	}
	if opts.MinWidth != pipWindowMinWidth || opts.MinHeight != pipWindowMinHeight || opts.MaxWidth != pipWindowMaxWidth || opts.MaxHeight != pipWindowMaxHeight {
		t.Fatalf("unexpected resize bounds: %+v", opts)
	}
}

func TestPiPWindowMenuOverridesApplicationMenu(t *testing.T) {
	menu := pipWindowMenu()
	if menu == nil || len(menu.Items()) != 0 {
		t.Fatalf("PiP menu must be an explicit empty menu, got %#v", menu)
	}
}
