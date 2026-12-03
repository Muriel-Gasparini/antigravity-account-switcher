package notify

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnceRateLimitsPerKey(t *testing.T) {
	var sent int32
	n := &Notifier{last: map[string]time.Time{}, bin: "fake", send: func(context.Context, string, string, string) error {
		atomic.AddInt32(&sent, 1)
		return nil
	}}
	if !n.Once("a", time.Hour, "t", "b") || n.Once("a", time.Hour, "t", "b") || !n.Once("b", time.Hour, "t", "b") {
		t.Fatal("expected first call per key to send and repeats to be suppressed")
	}
	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&sent) != 2 {
		t.Fatalf("expected 2 notifications, got %d", sent)
	}
}

func TestDisabledWithoutBinary(t *testing.T) {
	if (&Notifier{last: map[string]time.Time{}}).Once("k", time.Minute, "t", "b") {
		t.Fatal("must not send without notify-send")
	}
}
