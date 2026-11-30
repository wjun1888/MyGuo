package playback

import "time"

type wheelBoundaryNotice struct {
	message string
	scene   uint64
	until   time.Time
}

func (c *Controller) showWheelNotice(message string) {
	c.state.Notice = message
	c.wheelNotice = wheelBoundaryNotice{message: message, scene: c.scene, until: time.Now().Add(3 * time.Second)}
}

func (c *Controller) expireWheelNotice(now time.Time) {
	n := c.wheelNotice
	if n.until.IsZero() || now.Before(n.until) {
		return
	}
	// A later notice or a new playback scene owns its own lifetime.
	if c.scene == n.scene && c.state.Notice == n.message {
		c.state.Notice = ""
	}
	c.wheelNotice = wheelBoundaryNotice{}
}
