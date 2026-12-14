// Package notify sends best-effort, rate-limited desktop notifications (notify-send). On machines without
// a desktop session (e.g. a headless server) it silently does nothing.
package notify

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Notifier sends desktop notifications at most once per key per interval.
type Notifier struct {
	mu   sync.Mutex
	last map[string]time.Time
	bin  string
	send func(ctx context.Context, bin, title, body string) error
}

// New returns a Notifier; it is disabled when notify-send or a session bus is unavailable.
func New() *Notifier {
	n := &Notifier{last: make(map[string]time.Time), send: runNotifySend}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		return n
	}
	if bin, err := exec.LookPath("notify-send"); err == nil {
		n.bin = bin
	}
	return n
}

// Enabled reports whether notifications can be shown on this machine.
func (n *Notifier) Enabled() bool { return n != nil && n.bin != "" }

// Once shows the notification unless the same key was shown within every. Never blocks the caller.
func (n *Notifier) Once(key string, every time.Duration, title, body string) bool {
	if !n.Enabled() {
		return false
	}
	n.mu.Lock()
	if t, ok := n.last[key]; ok && time.Since(t) < every {
		n.mu.Unlock()
		return false
	}
	n.last[key] = time.Now()
	n.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = n.send(ctx, n.bin, title, body)
	}()
	return true
}

func runNotifySend(ctx context.Context, bin, title, body string) error {
	return exec.CommandContext(ctx, bin, "--app-name=Antigravity pool", title, body).Run()
}
