package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"myguo/internal/appdirs"
	"myguo/internal/auth"
	"myguo/internal/hgapi"
	"myguo/internal/ipc"
	"myguo/internal/media"
	"myguo/internal/native"
	"myguo/internal/playback"
	"myguo/internal/playerengine"
	"myguo/internal/resourcelog"
	"myguo/internal/sparedevice"
	userstore "myguo/internal/store"
	"myguo/internal/uiapp"
	"myguo/internal/upstream"
)

var initialView = "recommend"
var mainWindowTitle = "MyGuo"

func logWindowsPlaybackEvent(event string, fullscreen, displayLeaseRequested bool, state playback.State, displays []mygo.Display) {
	layout := make([]string, 0, len(displays))
	for _, display := range displays {
		bounds := display.Bounds
		layout = append(layout, fmt.Sprintf("%d,%d:%dx%d@%.2f", bounds.X, bounds.Y, bounds.Width, bounds.Height, display.ScaleFactor))
	}
	snapshotAge := int64(-1)
	if !state.Updated.IsZero() {
		snapshotAge = time.Since(state.Updated).Milliseconds()
	}
	failed := state.Error != "" || state.Status.Error != ""
	log.Printf("[display-wake] event=%s fullscreen=%t displayLeaseRequested=%t mode=%s playing=%t paused=%t ready=%t displayed=%t buffering=%t failed=%t positionSec=%.3f snapshotAgeMs=%d displayCount=%d displays=%q",
		event, fullscreen, displayLeaseRequested, state.Mode, state.Status.Playing, state.Paused,
		state.Status.Ready, state.Status.Displayed, state.Status.Buffering,
		failed, state.Status.Position, snapshotAge, len(displays), strings.Join(layout, ";"))
}

func main() {
	started := time.Now()
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("failed to get user home: %v", err)
	}

	appDir, err := appdirs.AppSupportDir(home)
	if err != nil {
		log.Fatalf("failed to prepare app dir: %v", err)
	}
	if err := os.MkdirAll(appDir, 0755); err != nil {
		log.Fatalf("failed to create app dir: %v", err)
	}
	// Keep updater preferences beside the rest of the app's per-user data,
	// including the isolated data root used by native integration runs.
	mygo.App.SetPath(mygo.PathUserData, appDir)

	// GUI launches discard stdout/stderr, so retain backend diagnostics on disk.
	if logFile, err := resourcelog.OpenRotated(
		filepath.Join(appDir, "app.log"),
		resourcelog.DefaultMaxLogBytes,
		resourcelog.DefaultMaxLogFiles,
	); err == nil {
		defer logFile.Close()
		log.SetOutput(io.MultiWriter(os.Stderr, logFile))
	}
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	log.Printf("[startup] stage=process-init pid=%d elapsedMs=%d", os.Getpid(), time.Since(started).Milliseconds())

	// 1. Initialize SQLite first; account and anonymous-device identities live
	// beside user data in the same permissioned database.
	store, err := userstore.NewStore(appDir)
	if err != nil {
		log.Fatalf("failed to init store: %v", err)
	}
	defer store.Close()
	log.Printf("[startup] stage=store-ready elapsedMs=%d", time.Since(started).Milliseconds())

	profileStore := store.ProfileStore()
	hostPicker := upstream.NewHostPicker(store.UpstreamStateStore())
	if err := hostPicker.Restore(); err != nil {
		log.Printf("[upstream] host state unavailable: %v", err)
	}
	hostPicker.Configure(
		upstream.DefaultSuccessGain,
		upstream.DefaultFailurePenalty,
		upstream.DefaultMaxHealth,
		upstream.DefaultMinHealth,
		upstream.DefaultBadThreshold,
		upstream.CooldownFromEnvironment(),
		upstream.HalfOpenFromEnvironment(),
		upstream.StaleAgeFromEnvironment(),
	)
	hostTransport := upstream.NewTransport(hostPicker, http.DefaultTransport)
	hostTransport.SetEnabled(upstream.EnabledFromEnvironment())
	hostTransport.SetMaxAttempts(upstream.AttemptsFromEnvironment())
	authenticatedTransport := auth.New()
	authenticatedTransport.SetHTTPClient(&http.Client{Timeout: 30 * time.Second, Transport: hostTransport})
	client, err := hgapi.NewClient(hgapi.Options{
		Transport:          authenticatedTransport,
		ProfileStore:       profileStore,
		APIOrigin:          "https://" + upstream.DefaultPlaybackHosts[0],
		RetryAttempts:      3,
		PlaybackDeviceFile: filepath.Join(appDir, "playback_device.json"),
	})
	if err != nil {
		log.Fatalf("failed to init Hongguo protocol client: %v", err)
	}
	log.Printf("[startup] stage=protocol-ready elapsedMs=%d", time.Since(started).Milliseconds())

	// 3. Initialize local media streaming & decryption server
	mediaServer, err := media.NewMediaServer(client)
	if err != nil {
		log.Fatalf("failed to init media server: %v", err)
	}
	defer mediaServer.Close()
	log.Printf("[startup] stage=media-ready elapsedMs=%d", time.Since(started).Milliseconds())
	mediaServer.SetEpisodeCacheCallback(store.RememberEpisode)

	if ffmpegPath, err := media.FFmpegCommand(); err != nil {
		log.Printf("[ffmpeg] playback decryption unavailable: %v", err)
	} else {
		log.Printf("[ffmpeg] using %s", ffmpegPath)
	}
	native.SetFeedScrollCapture(false)
	var appRef atomic.Pointer[uiapp.App]
	// 4. Create and bind HongguoService for MyGo IPC
	service := ipc.NewHongguoService(
		client,
		store,
		mediaServer,
		appDir,
		ipc.WithAuthTransport(authenticatedTransport),
		ipc.WithDeviceProfileStore(profileStore),
		ipc.WithSpareDeviceManager(sparedevice.NewManager(store,
			sparedevice.WithClientConstructor(hgapi.NewClient, authenticatedTransport),
			sparedevice.WithLogger(log.Default()),
		)),
		ipc.WithUpstreamTransport(hostTransport),
		ipc.WithHistoryInvalidator(func() {
			if app := appRef.Load(); app != nil {
				app.HistoryDataChanged()
			}
		}),
	)
	defer ipc.CloseService(service)
	mediaServer.SetMultiModelDeviceIdentity(ipc.MediaDeviceIdentityProvider(service))

	if err := playback.MigrateLegacyPreferences(home, filepath.Join(appDir, "native-player.json")); err != nil {
		log.Printf("[native-player] preference migration: %v", err)
	}
	app := uiapp.NewApp(service)
	setupUpdates(app)
	appRef.Store(app)
	controller := playback.New(service, playerengine.New, filepath.Join(appDir, "native-player.json"), playback.Hooks{
		Changed: app.PlaybackChanged,
		Progress: func(p playback.Progress) {
			app.UpdateResumeProgress(uiapp.ResumeProgress{SeriesID: p.SeriesID, EpisodeNum: p.EpisodeNum, Position: p.Position, Session: p.Session, Sequence: p.Sequence})
		},
		LibraryChanged: app.LibraryChanged,
		Closed:         app.ClosePlayer,
		Fullscreen:     native.ToggleWindowFullscreen,
		ContinueFeed: func(scene uint64, seriesID string, number int) {
			go app.ContinueFeedEpisode(scene, seriesID, number)
		},
		System: func(s playback.State) {
			native.SetFeedScrollCapture(s.Mode != playback.Idle && s.Panel == "")
			active := s.Mode != playback.Idle && s.Playback != nil
			native.SetPlaybackKeepAwake(active && s.Status.Playing && !s.Paused)
			if !active {
				app.SetAmbientGlow(false, [3]uint8{}, [3]uint8{})
				native.ClearNowPlaying()
				return
			}
			native.UpdateNowPlaying(mediaServer.CacheDir(), native.UpdateNowPlayingArgs{Title: s.Book.Title, Series: s.Book.Title, Episode: s.Playback.EpisodeNum, Duration: s.Status.Duration, Position: s.Status.Position, Playing: s.Status.Playing && !s.Paused, Rate: s.Preferences.Rate, CoverURL: s.Book.CoverURL})
		},
	})
	host := uiapp.NewNativeMediaHost(controller)
	app.SetMediaHost(host)
	app.SetArtworkSource(mediaServer.CacheDir(), mediaServer.ImageURL)
	app.LoadPreferences(filepath.Join(appDir, "native-ui.json"))
	app.SetConfirmation(func(message string) bool {
		ok, err := native.ShowConfirmDialog(native.ConfirmDialogArgs{Message: message, ConfirmText: "确认", Destructive: true})
		return err == nil && ok
	})

	// Set the app-wide source before Run so the initial sidebar material is
	// already dark; MyGo applies this setting when the app starts.
	mygo.Theme.SetSource(mygo.ThemeDark)

	// 6. Launch macOS native window via MyGo
	mygo.App.WhenReady(func() {
		log.Printf("[startup] stage=native-ready elapsedMs=%d", time.Since(started).Milliseconds())
		// Initialize macOS native capabilities: Menus, Media Controls & NowPlaying
		native.Init()

		win := mygo.NewWindow(mygo.WindowOptions{
			Title:           mainWindowTitle,
			Width:           1280,
			Height:          820,
			MinWidth:        1000,
			MinHeight:       640,
			TitleBarStyle:   mygo.TitleBarHiddenInset,
			Transparent:     true,
			BackgroundColor: uiapp.WindowBackgroundColor,
			Vibrancy:        mygo.VibrancySidebar,
			Content:         ui.View(app.Render),
		})
		native.SetPictureInPictureHandler(host.PictureInPicture)
		// Wheel navigation belongs to the picture's hit-tested UI handler;
		// do not also navigate from the window-wide native scroll monitor.
		var playerFullscreen atomic.Bool
		var fullscreenDisplayLease atomic.Bool
		var displays []mygo.Display
		var displaysMu sync.RWMutex
		if runtime.GOOS == "windows" {
			displays = mygo.Screen.Displays()
		}
		recordEvent := func(event string) {
			if runtime.GOOS == "windows" {
				displaysMu.RLock()
				displaySnapshot := append([]mygo.Display(nil), displays...)
				displaysMu.RUnlock()
				logWindowsPlaybackEvent(event, playerFullscreen.Load(), fullscreenDisplayLease.Load(), controller.Snapshot(), displaySnapshot)
			}
		}
		if runtime.GOOS == "windows" {
			recordEvent("window-ready")
			mygo.Screen.OnDisplaysChanged(func() {
				displaysMu.Lock()
				displays = mygo.Screen.Displays()
				displaysMu.Unlock()
				recordEvent("display-change")
				controller.RecoverAfterOutputChange()
			})
			mygo.Power.OnSuspend(func() { recordEvent("system-suspend") })
			mygo.Power.OnResume(func() {
				recordEvent("system-resume")
				controller.RecoverAfterOutputChange()
			})
			mygo.Power.OnLockScreen(func() { recordEvent("session-lock") })
			mygo.Power.OnUnlockScreen(func() { recordEvent("session-unlock") })
		}
		win.OnEnterFullScreen(func() {
			playerFullscreen.Store(true)
			native.SetFullscreenDisplayAwake(true)
			fullscreenDisplayLease.Store(runtime.GOOS == "windows")
			app.SetPlayerFullscreen(true)
			recordEvent("fullscreen-enter")
		})
		win.OnLeaveFullScreen(func() {
			playerFullscreen.Store(false)
			native.SetFullscreenDisplayAwake(false)
			fullscreenDisplayLease.Store(false)
			app.SetPlayerFullscreen(false)
			recordEvent("fullscreen-exit")
		})
		app.SetLibraryGrids(uiapp.NewLibraryGrids())
		app.SetInvalidator(win.Invalidate)
		native.SetMediaCommandHandler(app.MediaCommand)
		native.SetNavigateHandler(func(payload native.NavigatePayload) {
			if payload.SeriesID != "" {
				go app.OpenDetail(payload.SeriesID)
				return
			}
			go app.OpenView(payload.View)
		})
		native.SetWindow(win)
		log.Printf("[startup] stage=native-window-created elapsedMs=%d", time.Since(started).Milliseconds())
		win.Show()
		win.Focus()
		native.StartScrollGestureMonitor()
		go func() {
			app.OpenView(initialView)
			if initialView == "settings" {
				app.SetSettingsLoginOpen(true)
			}
		}()
		win.Invalidate()
		setupShutdown(win, shutdownTasks{
			closeLogin: app.CloseQRLogin,
			drain: func() {
				host.Close()
				service.FlushPendingProgress()
				app.FlushPreferences()
			},
			flushSession: func() {
				controller.FlushSnapshotForSessionEnd()
				app.FlushPreferences()
			},
		})
		win.OnClosed(func() {
			native.SetFullscreenDisplayAwake(false)
			fullscreenDisplayLease.Store(false)
			native.Cleanup()
		})
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatalf("app run error: %v", err)
	}
}
