package native

import (
	"fmt"
	"log"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/updater"
	"myguo/internal/mediautil"
)

type MediaCommandPayload struct {
	Command  string  `json:"command"` // "play", "pause", "toggle", "next", "prev", "seek", "pip"
	Position float64 `json:"position,omitempty"`
}

type ScrollGesturePayload struct {
	Direction string `json:"direction"`
}

type NavigatePayload struct {
	View     string `json:"view,omitempty"`
	SeriesID string `json:"seriesId,omitempty"`
}

type UpdateNowPlayingArgs struct {
	Title    string  `json:"title"`
	Series   string  `json:"series"`
	Episode  int     `json:"episode"`
	Duration float64 `json:"duration"`
	Position float64 `json:"position"`
	Playing  bool    `json:"playing"`
	Rate     float64 `json:"rate"`
	CoverURL string  `json:"coverUrl"`
}

type ConfirmDialogArgs struct {
	Title       string `json:"title"`
	Message     string `json:"message"`
	Detail      string `json:"detail"`
	ConfirmText string `json:"confirmText"`
	CancelText  string `json:"cancelText"`
	Destructive bool   `json:"destructive"`
}

type NotificationArgs struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	SeriesID string `json:"seriesId,omitempty"`
}

var (
	window             *mygo.Window
	nativeStateMu      sync.RWMutex
	scrollHandlerMu    sync.RWMutex
	scrollHandler      func(ScrollGesturePayload)
	feedScrollCapture  atomic.Bool
	scrollMonitorReady atomic.Bool

	playbackAwakeLease     awakeLease
	fullscreenDisplayLease awakeLease

	nowPlayingMu            sync.Mutex
	lastNowArgs             UpdateNowPlayingArgs
	mediaCommandHandler     func(MediaCommandPayload)
	navigateHandler         func(NavigatePayload)
	pictureInPictureHandler func()
)

func Init() {
	initNowPlaying()
	setupAppMenu()
}

func Cleanup() {
	StopScrollGestureMonitor()
	nativeStateMu.Lock()
	window = nil
	mediaCommandHandler = nil
	navigateHandler = nil
	pictureInPictureHandler = nil
	nativeStateMu.Unlock()
	SetScrollGestureHandler(nil)
	playbackAwakeLease.Set(false, nil)
	fullscreenDisplayLease.Set(false, nil)

	mygo.NowPlaying.Clear()
}

func currentNativeWindow() *mygo.Window {
	nativeStateMu.RLock()
	defer nativeStateMu.RUnlock()
	return window
}

func nativeHandlers() (func(MediaCommandPayload), func(NavigatePayload), func()) {
	nativeStateMu.RLock()
	defer nativeStateMu.RUnlock()
	return mediaCommandHandler, navigateHandler, pictureInPictureHandler
}

func initNowPlaying() {
	mygo.NowPlaying.OnCommand(func(cmd mygo.MediaCommand, pos time.Duration) {
		win := currentNativeWindow()
		mediaHandler, _, _ := nativeHandlers()
		if win == nil {
			return
		}
		var action string
		switch cmd {
		case mygo.MediaPlay:
			action = "play"
		case mygo.MediaPause:
			action = "pause"
		case mygo.MediaNext:
			action = "next"
		case mygo.MediaPrevious:
			action = "prev"
		case mygo.MediaSeek:
			action = "seek"
		default:
			action = "toggle"
		}
		if mediaHandler != nil {
			mediaHandler(MediaCommandPayload{
				Command:  action,
				Position: pos.Seconds(),
			})
			return
		}
	})
}

func setupAppMenu() {
	menu := mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{
			Label: "文件",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "发现推荐",
					Accelerator: "CmdOrCtrl+1",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("recommend", "")
					},
				},
				{
					Label:       "分类找剧",
					Accelerator: "CmdOrCtrl+2",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("discover", "")
					},
				},
				{
					Label:       "短剧榜单",
					Accelerator: "CmdOrCtrl+3",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("rank", "")
					},
				},
				{
					Label:       "最新上线",
					Accelerator: "CmdOrCtrl+4",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("new", "")
					},
				},
				mygo.Separator(),
				{
					Label:       "播放历史",
					Accelerator: "CmdOrCtrl+5",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("history", "")
					},
				},
				{
					Label:       "我的收藏",
					Accelerator: "CmdOrCtrl+6",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("favorites", "")
					},
				},
				{
					Label:       "新剧预约",
					Accelerator: "CmdOrCtrl+7",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("reservations", "")
					},
				},
				mygo.Separator(),
				{
					Label:       "偏好设置",
					Accelerator: "CmdOrCtrl+,",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitNavigate("settings", "")
					},
				},
				mygo.Separator(),
				{Role: mygo.RoleClose},
			},
		},
		{Role: mygo.RoleEditMenu},
		{
			Label: "播放",
			Submenu: []*mygo.MenuItem{
				{
					Label: "播放 / 暂停",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitMediaCommand("toggle", 0)
					},
				},
				{
					Label:       "上一集",
					Accelerator: "CmdOrCtrl+[",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitMediaCommand("prev", 0)
					},
				},
				{
					Label:       "下一集",
					Accelerator: "CmdOrCtrl+]",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitMediaCommand("next", 0)
					},
				},
				mygo.Separator(),
				{
					Label:       "画中画小窗",
					Accelerator: "CmdOrCtrl+P",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						emitMediaCommand("pip", 0)
					},
				},
				{Role: mygo.RoleToggleFullScreen},
			},
		},
		{
			Label: "视图",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleToggleDevTools},
			},
		},
		{Role: mygo.RoleWindowMenu},
		{
			Label: "帮助",
			Submenu: []*mygo.MenuItem{
				updater.MenuItem(),
			},
		},
	})
	mygo.App.SetMenu(menu)
}

func emitMediaCommand(cmd string, pos float64) {
	win := currentNativeWindow()
	mediaHandler, _, _ := nativeHandlers()
	if win == nil {
		return
	}
	if mediaHandler != nil {
		mediaHandler(MediaCommandPayload{Command: cmd, Position: pos})
		return
	}
}

func emitNavigate(view, seriesID string) {
	log.Printf("[navigate] target=%s series=%s", view, seriesID)
	win := currentNativeWindow()
	_, navigateHandler, _ := nativeHandlers()
	if win == nil {
		return
	}
	win.Focus()
	if navigateHandler != nil {
		navigateHandler(NavigatePayload{View: view, SeriesID: seriesID})
		return
	}
}

func cachedArtwork(cacheDir, coverURL string) []byte {
	path := mediautil.ImageCachePath(cacheDir, coverURL)
	if path == "" {
		return nil
	}
	data, _ := os.ReadFile(path)
	return data
}

func UpdateNowPlaying(cacheDir string, args UpdateNowPlayingArgs) {
	nowPlayingMu.Lock()
	defer nowPlayingMu.Unlock()

	lastNowArgs = args

	state := mygo.PlaybackPaused
	if args.Playing {
		state = mygo.PlaybackPlaying
	}
	rate := args.Rate
	if rate <= 0 {
		rate = 1.0
	}

	artist := args.Series
	if args.Episode > 0 {
		if artist != "" {
			artist = fmt.Sprintf("%s · 第 %d 集", artist, args.Episode)
		} else {
			artist = fmt.Sprintf("第 %d 集", args.Episode)
		}
	}

	artworkBytes := cachedArtwork(cacheDir, args.CoverURL)

	dur := time.Duration(args.Duration * float64(time.Second))
	pos := time.Duration(args.Position * float64(time.Second))

	mygo.NowPlaying.Set(mygo.NowPlayingInfo{
		Title:    args.Title,
		Artist:   artist,
		Album:    "红果短剧",
		Artwork:  artworkBytes,
		Duration: dur,
		Position: pos,
		Rate:     rate,
		State:    state,
		Commands: mygo.MediaPlay | mygo.MediaPause | mygo.MediaNext | mygo.MediaPrevious | mygo.MediaSeek,
	})
}

func ClearNowPlaying() {
	nowPlayingMu.Lock()
	defer nowPlayingMu.Unlock()
	lastNowArgs = UpdateNowPlayingArgs{}
	mygo.NowPlaying.Clear()
}

func SetPlaybackKeepAwake(active bool) {
	if !mygo.App.IsReady() {
		return
	}
	playbackAwakeLease.Set(active, func() func() {
		return mygo.Power.KeepAwake("Hongguo Video Playback", true)
	})
}

// SetFullscreenDisplayAwake asks Windows to keep the display on for the
// lifetime of player fullscreen.
func SetFullscreenDisplayAwake(active bool) {
	if !mygo.App.IsReady() {
		return
	}
	if !active {
		fullscreenDisplayLease.Set(false, nil)
		return
	}
	if runtime.GOOS != "windows" {
		return
	}
	fullscreenDisplayLease.Set(active, func() func() {
		return mygo.Power.KeepAwake("Hongguo Fullscreen Video", true)
	})
}

func ShowConfirmDialog(args ConfirmDialogArgs) (bool, error) {
	if !mygo.App.IsReady() {
		return false, nil
	}
	confirmText := args.ConfirmText
	if confirmText == "" {
		confirmText = "确认"
	}
	cancelText := args.CancelText
	if cancelText == "" {
		cancelText = "取消"
	}

	msgType := mygo.MessageQuestion
	if args.Destructive {
		msgType = mygo.MessageWarning
	}

	res, err := mygo.Dialog.Message(mygo.MessageOptions{
		Parent:        currentNativeWindow(),
		Type:          msgType,
		Title:         args.Title,
		Message:       args.Message,
		Detail:        args.Detail,
		Buttons:       []string{confirmText, cancelText},
		DefaultButton: 0,
		CancelButton:  1,
	})
	if err != nil {
		return false, err
	}
	return res.Button == 0, nil
}

func SendNotification(args NotificationArgs) (bool, error) {
	if !mygo.App.IsReady() || !mygo.NotificationsSupported() {
		return false, nil
	}
	n := mygo.NewNotification(mygo.NotificationOptions{
		Title: args.Title,
		Body:  args.Body,
	})
	n.OnClick(func() {
		if win := currentNativeWindow(); win != nil {
			win.Focus()
			if args.SeriesID != "" {
				emitNavigate("detail", args.SeriesID)
			}
		}
	})
	if err := n.Show(); err != nil {
		return false, err
	}
	return true, nil
}

func TogglePictureInPicture() {
	if !mygo.App.IsReady() {
		return
	}
	_, _, handler := nativeHandlers()
	if handler != nil {
		handler()
		return
	}
}

func SetPictureInPictureHandler(fn func()) {
	nativeStateMu.Lock()
	pictureInPictureHandler = fn
	nativeStateMu.Unlock()
}

func SetScrollGestureHandler(handler func(ScrollGesturePayload)) {
	scrollHandlerMu.Lock()
	scrollHandler = handler
	scrollHandlerMu.Unlock()
}
func emitScrollGesture(payload ScrollGesturePayload) {
	scrollHandlerMu.RLock()
	handler := scrollHandler
	scrollHandlerMu.RUnlock()
	if handler != nil {
		handler(payload)
		return
	}
}

func SetWindow(win *mygo.Window) {
	nativeStateMu.Lock()
	defer nativeStateMu.Unlock()
	window = win
}

func ToggleWindowFullscreen() {
	if win := currentNativeWindow(); win != nil {
		win.ToggleFullScreen()
	}
}

func SetMediaCommandHandler(fn func(MediaCommandPayload)) {
	nativeStateMu.Lock()
	mediaCommandHandler = fn
	nativeStateMu.Unlock()
}

func SetNavigateHandler(fn func(NavigatePayload)) {
	nativeStateMu.Lock()
	navigateHandler = fn
	nativeStateMu.Unlock()
}

func SetFeedScrollCapture(enabled bool) {
	feedScrollCapture.Store(enabled)
}

func ScrollGestureMonitorRunning() bool { return scrollMonitorReady.Load() }
