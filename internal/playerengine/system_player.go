package playerengine

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"myguo/internal/avkit"
)

// systemVideo isolates the main-thread-only MyGo API from the controller actor.
type systemVideo interface {
	play()
	pause()
	seek(float64)
	configure(float64, float64, bool)
	snapshot() avkit.Status
	player() *ui.VideoPlayer
	close()
}

type pipWindow interface {
	Close()
	Invalidate()
	Minimize()
	OnClosed(func()) func()
	Show()
}

// All mutable fields belong to the UI thread, including Load and Close. Never
// hold an actor lock while waiting for it; application shutdown keeps the UI
// loop running until the controller has saved its clock and closed its players.
type systemPlayer struct {
	open           func(string) (systemVideo, error)
	dispatch       func(func())
	after          func(time.Duration, func()) *time.Timer
	video          systemVideo
	pip            pipWindow
	pipWakeTimer   *time.Timer
	pipWakeVersion uint64
	closed         bool
	rate           float64
	volume         float64
	muted          bool
	seekPending    bool
	seekTarget     float64
	playbackIntent func(bool)
}

const (
	pipFrameWakeInterval    = 250 * time.Millisecond
	pipWindowTargetLongEdge = 480
	pipWindowMinWidth       = 240
	pipWindowMinHeight      = 160
	pipWindowMaxWidth       = 720
	pipWindowMaxHeight      = 960
)

type pipWindowSize struct {
	width, height int
}

type pipDragGesture struct {
	startX, startY float32
	armed          bool
	suppressClick  bool
}

func (g *pipDragGesture) observe(ev ui.InputEvent, width, height float32, begin func()) {
	switch ev.Kind {
	case ui.InputPointerDown:
		g.startX, g.startY = ev.X, ev.Y
		g.armed, g.suppressClick = ev.Button == 0, false
	case ui.InputPointerMove:
		if !g.armed || ev.Button != 0 {
			return
		}
		// Leave the bottom-right button cluster available to its own controls.
		if g.startY >= height-62 && g.startX >= width-180 {
			g.armed = false
			return
		}
		dx, dy := float64(ev.X-g.startX), float64(ev.Y-g.startY)
		if math.Hypot(dx, dy) >= 5 {
			g.armed, g.suppressClick = false, true
			begin()
		}
	case ui.InputPointerUp:
		g.armed = false
		if ev.Canceled {
			g.suppressClick = false
		}
	}
}

func (g *pipDragGesture) shouldToggle() bool {
	if g.suppressClick {
		g.suppressClick = false
		return false
	}
	return true
}

func pipWindowSizeForFrame(width, height int) pipWindowSize {
	if width <= 0 || height <= 0 {
		return pipWindowSize{width: pipWindowTargetLongEdge, height: pipWindowTargetLongEdge * 9 / 16}
	}

	longEdge := math.Max(float64(width), float64(height))
	scale := float64(pipWindowTargetLongEdge) / longEdge
	scale = math.Max(scale, float64(pipWindowMinWidth)/float64(width))
	scale = math.Max(scale, float64(pipWindowMinHeight)/float64(height))
	scale = math.Min(scale, float64(pipWindowMaxWidth)/float64(width))
	scale = math.Min(scale, float64(pipWindowMaxHeight)/float64(height))
	return pipWindowSize{
		width:  min(pipWindowMaxWidth, max(pipWindowMinWidth, int(math.Round(float64(width)*scale)))),
		height: min(pipWindowMaxHeight, max(pipWindowMinHeight, int(math.Round(float64(height)*scale)))),
	}
}

func pipWindowStateKey(width, height int) string {
	if width <= 0 || height <= 0 {
		width, height = 16, 9
	}
	return "pip-" + strconv.FormatFloat(float64(width)/float64(height), 'f', 2, 64)
}

func pipWindowOptions(size pipWindowSize, stateKey string) mygo.WindowOptions {
	return mygo.WindowOptions{
		Title: "myguo · 画中画", Width: size.width, Height: size.height,
		StateKey: stateKey,
		MinWidth: pipWindowMinWidth, MinHeight: pipWindowMinHeight,
		MaxWidth: pipWindowMaxWidth, MaxHeight: pipWindowMaxHeight,
		AlwaysOnTop: true, DisableMaximize: true,
		TitleBarStyle: mygo.TitleBarHidden, HideWindowButtons: true,
		BackgroundColor: "#000000", Hidden: true,
	}
}

func pipWindowMenu() *mygo.Menu { return mygo.NewMenu(nil) }

func newSystemPlayer(open func(string) (systemVideo, error), dispatch func(func())) *systemPlayer {
	return &systemPlayer{open: open, dispatch: dispatch, after: time.AfterFunc, rate: 1, volume: 1}
}

func (p *systemPlayer) stopPiPFrameWake() {
	p.pipWakeVersion++
	if p.pipWakeTimer != nil {
		p.pipWakeTimer.Stop()
		p.pipWakeTimer = nil
	}
}

func (p *systemPlayer) wakePiPFrame(version uint64) {
	if p.closed || p.pip == nil || p.video == nil || p.pipWakeVersion != version {
		return
	}
	status := p.video.snapshot()
	if status.Ready || status.Error != "" {
		p.pipWakeTimer = nil
		return
	}
	p.pip.Invalidate()
	p.pipWakeTimer = p.after(pipFrameWakeInterval, func() {
		p.dispatch(func() { p.wakePiPFrame(version) })
	})
}

func (p *systemPlayer) beginPiPFrameWake() {
	p.stopPiPFrameWake()
	if p.pip == nil || p.video == nil || p.closed {
		return
	}
	version := p.pipWakeVersion
	p.pipWakeTimer = p.after(pipFrameWakeInterval, func() {
		p.dispatch(func() { p.wakePiPFrame(version) })
	})
}

func (p *systemPlayer) NativeView() uintptr { return 0 }

// VideoPlayer is an optional renderer capability. A video belongs to one
// window at a time; while PiP owns it the main view shows its poster instead.
func (p *systemPlayer) VideoPlayer() (out *ui.VideoPlayer) {
	p.dispatch(func() {
		if !p.closed && p.video != nil && p.pip == nil {
			out = p.video.player()
		}
	})
	return
}

func (p *systemPlayer) Load(url string) (err error) {
	err = errors.New("player is closed")
	p.dispatch(func() {
		if p.closed {
			return
		}
		p.stopPiPFrameWake()
		if p.video != nil {
			p.video.close()
			p.video = nil
		}
		p.seekPending = false
		p.video, err = p.open(url)
		if err == nil {
			// Prevent autoplay before the controller has applied playback intent,
			// also when a background candidate was opened for source warming.
			p.video.pause()
			p.video.configure(p.rate, p.volume, p.muted)
		}
		if p.pip != nil {
			p.pip.Invalidate()
			if err == nil {
				p.beginPiPFrameWake()
			}
		}
	})
	return
}

func (p *systemPlayer) withVideo(fn func(systemVideo)) {
	p.dispatch(func() {
		if !p.closed && p.video != nil {
			fn(p.video)
		}
	})
}

func (p *systemPlayer) Play()  { p.withVideo(systemVideo.play) }
func (p *systemPlayer) Pause() { p.withVideo(systemVideo.pause) }
func (p *systemPlayer) Seek(seconds float64) {
	if !math.IsNaN(seconds) && !math.IsInf(seconds, 0) {
		p.withVideo(func(v systemVideo) {
			p.seekTarget = math.Max(0, seconds)
			p.seekPending = !v.snapshot().Ready
			if !p.seekPending {
				v.seek(p.seekTarget)
			}
		})
	}
}

// Without published seekable ranges, never jump beyond a growing playlist's
// produced prefix. The controller uses its complete local MP4 for seeks.
func (p *systemPlayer) SeekRequiresCompleteSource() bool { return true }

// PiP buttons update the actor's intent immediately. Polling the window's
// status alone can lose a pause when the user closes PiP before the next tick.
func (p *systemPlayer) SetPlaybackIntentHandler(handler func(bool)) {
	p.dispatch(func() { p.playbackIntent = handler })
}

func (p *systemPlayer) togglePiPPlayback() {
	if p.closed || p.video == nil {
		return
	}
	paused := p.video.snapshot().Playing
	if paused {
		p.video.pause()
	} else {
		p.video.play()
	}
	if p.playbackIntent != nil {
		p.playbackIntent(paused)
	}
}

func renderPiPSurface(c *ui.Context, playing bool, togglePlayback func(), observe func(ui.InputEvent), shouldToggle func() bool) {
	label := "播放画面，切换暂停或继续"
	if playing {
		label = "播放画面，点击暂停"
	}
	ui.ButtonBase(c.Key("pip-video-toggle")).Absolute().Fill().Label(label).
		Description("点击视频画面可暂停或继续播放").Background(ui.Transparent).
		HandleInput(func(ev ui.InputEvent) bool {
			observe(ev)
			return false
		}).OnClick(func() {
		if shouldToggle() {
			togglePlayback()
		}
	})
}

func renderPiPDragHandle(c *ui.Context) {
	ui.Row(c.Key("pip-drag-handle")).Absolute().Left(10).Top(8).Height(52).
		Padding(8, 14).AlignItems(ui.Center).Radius(999).
		Background(ui.RGBA(18, 18, 18, .75)).DragWindow().
		Label("拖动画中画窗口").Children(func() { ui.Text(c, "画中画") })
}

func renderPiPControls(c *ui.Context, playing bool, togglePlayback, minimize, returnToMain func()) {
	playbackLabel := "继续播放"
	playbackGlyph := "▶"
	if playing {
		playbackLabel = "暂停播放"
		playbackGlyph = "Ⅱ"
	}
	ui.Row(c.Key("pip-controls")).Absolute().Right(10).Bottom(8).Gap(6).
		Padding(4).Radius(999).Background(ui.RGBA(18, 18, 18, .92)).Children(func() {
		ui.Button(c, playbackGlyph).Label(playbackLabel).Tooltip(playbackLabel).
			Size(48, 44).Radius(999).OnClick(togglePlayback)
		ui.Button(c, "−").Label("最小化画中画").Tooltip("最小化画中画").
			Size(48, 44).Radius(999).OnClick(minimize)
		ui.Button(c, "×").Label("返回主窗口").Tooltip("返回主窗口").
			Size(48, 44).Radius(999).OnClick(returnToMain)
	})
}

func (p *systemPlayer) Configure(rate, volume float64, muted bool, fit string) {
	p.dispatch(func() {
		p.rate, p.volume, p.muted = rate, volume, muted
		if !p.closed && p.video != nil {
			p.video.configure(rate, volume, muted)
		}
	})
}
func (p *systemPlayer) Snapshot() (s avkit.Status) {
	p.dispatch(func() {
		if !p.closed && p.video != nil {
			s = p.video.snapshot()
			if p.seekPending && s.Ready {
				p.video.seek(p.seekTarget)
				p.seekPending = false
				s = p.video.snapshot()
			}
			s.PictureInPicture = p.pip != nil
			s.Displayed = s.Displayed && p.pip == nil
		}
	})
	return
}

// Opening a source warms it, but MyGo only publishes readiness when ui.Video
// displays a decoded frame. Do not secretly play an unattached neighbor.
func (p *systemPlayer) Preroll()             { p.Pause() }
func (p *systemPlayer) CaptureFrame() []byte { return nil }

func (p *systemPlayer) TogglePictureInPicture(ctx context.Context) (err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	p.dispatch(func() {
		if err = ctx.Err(); err != nil {
			return
		}
		if p.pip != nil {
			p.pip.Close()
			return
		}
		if p.closed || p.video == nil || !p.video.snapshot().Ready {
			err = errors.New("video has no frame yet")
			return
		}
		// Widget verdict (MyGo v0.9.1): official ui.Video and ui.Button.
		// There is no public system PiP API; a resizable, always-on-top native
		// window hosts the same player, preserving its source and clock.
		origin := mygo.FocusedWindow()
		status := p.video.snapshot()
		size := pipWindowSizeForFrame(status.Width, status.Height)
		options := pipWindowOptions(size, pipWindowStateKey(status.Width, status.Height))
		var win *mygo.Window
		var drag pipDragGesture
		options.Content = ui.View(func(c *ui.Context) {
			ui.Box(c).Fill().Background(ui.RGB(0, 0, 0)).Children(func() {
				if p.video != nil && !p.closed {
					ui.Video(c.Key("pip-video"), p.video.player()).Fill().Fit(ui.Contain)
					width, height := c.Size()
					handleInput := func(ev ui.InputEvent) {
						drag.observe(ev, width, height, func() {
							if win != nil {
								beginPiPWindowDrag(win)
							}
						})
					}
					renderPiPSurface(c, p.video.snapshot().Playing, p.togglePiPPlayback, handleInput, func() bool {
						return drag.shouldToggle()
					})
					renderPiPDragHandle(c)
					renderPiPControls(c, p.video.snapshot().Playing, p.togglePiPPlayback, func() {
						if p.pip != nil {
							p.pip.Minimize()
						}
					}, func() {
						if p.pip != nil {
							p.pip.Close()
						}
					})
				}
			})
		})
		win = mygo.NewWindow(options)
		// SetMenu(nil) restores the app menu in MyGo. An explicit empty menu
		// gives this Windows window no menu bar while leaving other windows alone.
		win.SetMenu(pipWindowMenu())
		p.pip = win
		win.OnClosed(func() {
			if p.pip == win {
				p.stopPiPFrameWake()
				p.pip = nil
			}
			if !p.closed && origin != nil {
				origin.Show()
				origin.Restore()
				origin.Focus()
			}
		})
		win.Show()
	})
	return
}

func (p *systemPlayer) Close() error {
	p.dispatch(func() {
		if p.closed {
			return
		}
		p.stopPiPFrameWake()
		p.closed = true
		p.playbackIntent = nil
		if p.pip != nil {
			p.pip.Close()
			p.pip = nil
		}
		if p.video != nil {
			p.video.close()
			p.video = nil
		}
	})
	return nil
}
