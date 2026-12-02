package native

import "sync"

// awakeLease keeps at most one release handle for a requested awake period.
// It does not call platform code while holding mu because MyGo may marshal
// those calls onto the UI thread.
type awakeLease struct {
	mu        sync.Mutex
	wanted    bool
	acquiring bool
	release   func()
}

func (l *awakeLease) Set(active bool, acquire func() func()) {
	l.mu.Lock()
	l.wanted = active
	if active {
		if l.release != nil || l.acquiring || acquire == nil {
			l.mu.Unlock()
			return
		}
		l.acquiring = true
		l.mu.Unlock()

		release := acquire()

		l.mu.Lock()
		l.acquiring = false
		keep := l.wanted
		if keep {
			l.release = release
		}
		l.mu.Unlock()
		if !keep && release != nil {
			release()
		}
		return
	}

	release := l.release
	l.release = nil
	l.mu.Unlock()
	if release != nil {
		release()
	}
}
