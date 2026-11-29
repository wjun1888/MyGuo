//go:build !darwin && !windows

package playerengine

import (
	"fmt"

	"github.com/egoist/mygo"
	"myguo/internal/avkit"
)

func New() (avkit.Player, error) {
	return nil, fmt.Errorf("video playback is supported on macOS and Windows")
}

func beginPiPWindowDrag(*mygo.Window) {}
