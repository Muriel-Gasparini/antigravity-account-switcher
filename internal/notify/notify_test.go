package notify

import (
	"context"
	"testing"
	"time"
)

func TestOnceRateLimitsPerKey(t *testing.T) {
	sent := make(chan string, 4)
	n := &Notifier{last: map[string]time.Time{}, bin: "fake", send: func(_ context.Context, _, _, body string) error {
		sent <- body
		return nil
	}}
	if !n.Once("a", time.Hour, "t", "b") || n.Once("a", time.Hour, "t", "b") || !n.Once("b", time.Hour, "t", "b") {
		t.Fatal("expected first call per key to send and repeats to be suppressed")
	}
	for i := 0; i < 2; i++ {
		select {
		case <-sent:
		case <-time.After(5 * time.Second):
			t.Fatalf("notification %d was never sent", i+1)
		}
	}
	select {
	case <-sent:
		t.Fatal("a suppressed repeat was sent")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestDisabledWithoutBinary(t *testing.T) {
	if (&Notifier{last: map[string]time.Time{}}).Once("k", time.Minute, "t", "b") {
		t.Fatal("must not send without notify-send")
	}
}
