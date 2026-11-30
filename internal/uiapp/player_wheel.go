package uiapp

import (
	"math"
	"time"

	"github.com/egoist/mygo/ui"
	"myguo/internal/playback"
)

const (
	playerWheelThreshold = 80
	playerWheelIdle      = 250 * time.Millisecond
	playerWheelCooldown  = 800 * time.Millisecond
)

// MyGo normalizes mouse and touchpad deltas to DIPs. A burst can fire only
// once; even a long momentum tail keeps it latched until scrolling rests.
type playerWheelGesture struct {
	sum           float32
	last, firedAt time.Time
	fired         bool
}

func (g *playerWheelGesture) consume(ev ui.InputEvent) int {
	if math.IsNaN(float64(ev.DY)) || math.IsInf(float64(ev.DY), 0) {
		return 0
	}
	if ev.Time.Sub(g.last) > playerWheelIdle {
		g.sum, g.fired = 0, false
	}
	g.last = ev.Time
	if ev.Momentum {
		g.sum, g.fired = 0, true
		return 0
	}
	if g.fired || (!g.firedAt.IsZero() && ev.Time.Sub(g.firedAt) < playerWheelCooldown) {
		// A gesture started during cooldown must not fire when cooldown ends.
		g.fired = true
		return 0
	}
	if g.sum*ev.DY < 0 {
		g.sum = 0
	}
	g.sum += ev.DY
	if g.sum < playerWheelThreshold && g.sum > -playerWheelThreshold {
		return 0
	}
	g.fired, g.firedAt = true, ev.Time
	if g.sum > 0 {
		return 1
	}
	return -1
}

// Widget verdict (MyGo v0.9.1): Switch owns the setting; HandleInput supplies
// normalized scroll events. No widget implements episode navigation itself.
// Only the picture owns this handler. Lists, panels, sliders and other
// controls are siblings, so their scroll input never reaches it.
func (a *App) trackPlayerWheel(surface ui.Element, s playback.State, command func(string, any)) {
	if !s.Preferences.WheelEpisodes || s.Mode == playback.Idle || s.Panel != "" {
		a.playerWheel = playerWheelGesture{}
		return
	}
	surface.HandleInput(func(ev ui.InputEvent) bool {
		if ev.Kind != ui.InputScroll || ev.Mods != 0 || math.Abs(float64(ev.DX)) > math.Abs(float64(ev.DY)) {
			return false
		}
		if delta := a.playerWheel.consume(ev); delta != 0 {
			command("wheelEpisode", delta)
		}
		return true
	})
}
