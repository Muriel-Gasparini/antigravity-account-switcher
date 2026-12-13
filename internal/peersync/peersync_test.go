package peersync

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type memStore struct {
	mu    sync.Mutex
	marks map[string]Mark
}

func newMem() *memStore { return &memStore{marks: map[string]Mark{}} }

func (m *memStore) ExportMarks(context.Context) []Mark {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Mark
	for _, v := range m.marks {
		out = append(out, v)
	}
	return out
}

func (m *memStore) ImportMarks(_ context.Context, marks []Mark) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range marks {
		m.marks[x.Email+"|"+x.Key] = x
	}
	return len(marks)
}

func (m *memStore) has(email, key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.marks[email+"|"+key]
	return ok
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := l.Addr().String()
	l.Close()
	return a
}

const tok = "0123456789abcdef0123"

func startPair(t *testing.T) (*Syncer, *memStore, *Syncer, *memStore, context.CancelFunc) {
	t.Helper()
	aAddr, bAddr := freeAddr(t), freeAddr(t)
	sa, sb := newMem(), newMem()
	a, err := New(Config{Listen: aAddr, Token: tok, Peers: []string{"http://" + bAddr}, PullInterval: time.Hour}, sa)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{Listen: bAddr, Token: tok, Peers: []string{"http://" + aAddr}, PullInterval: time.Hour}, sb)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		sctx, c := context.WithTimeout(context.Background(), time.Second)
		defer c()
		a.Stop(sctx)
		b.Stop(sctx)
	})
	return a, sa, b, sb, cancel
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func TestPublishReachesPeer(t *testing.T) {
	a, _, _, sb, _ := startPair(t)
	a.Publish(Mark{Email: "u@x", Key: "cat:gemini", Until: time.Now().Add(time.Minute)})
	waitFor(t, func() bool { return sb.has("u@x", "cat:gemini") })
}

func TestPullCatchesUp(t *testing.T) {
	a, sa, _, sb, _ := startPair(t)
	sb.ImportMarks(context.Background(), []Mark{{Email: "h1@x", Key: "model:neon", Until: time.Now().Add(time.Minute)}})
	if n := a.PullOnce(context.Background()); n != 1 || !sa.has("h1@x", "model:neon") {
		t.Fatalf("pull must import the peer's marks, got n=%d", n)
	}
}

func TestRejectsWrongToken(t *testing.T) {
	addr := freeAddr(t)
	s, _ := New(Config{Listen: addr, Token: tok}, newMem())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	waitFor(t, func() bool {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	for _, h := range []string{"", "Bearer wrong-token-wrong-token"} {
		req, _ := http.NewRequest("GET", "http://"+addr+"/v1/marks", nil)
		if h != "" {
			req.Header.Set("Authorization", h)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q: expected 401, got %d", h, resp.StatusCode)
		}
	}
}

func TestRequiresStrongToken(t *testing.T) {
	if _, err := New(Config{Token: "short"}, newMem()); err == nil {
		t.Fatal("short token must be rejected")
	}
}

func TestUnreachablePeerIsLoggedOnceThenOnRecovery(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	addr := freeAddr(t) // nothing listens here yet
	s, err := New(Config{
		Token: "0123456789abcdef-token",
		Peers: []string{"http://" + addr},
		Logf: func(f string, a ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(f, a...))
			mu.Unlock()
		},
	}, newMem())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		s.PullOnce(ctx)
	}
	mu.Lock()
	if len(lines) != 1 {
		t.Fatalf("expected one log line for repeated failures, got %d: %v", len(lines), lines)
	}
	mu.Unlock()

	peer, err := New(Config{Token: "0123456789abcdef-token", Listen: addr}, newMem())
	if err != nil {
		t.Fatal(err)
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := peer.Start(pctx); err != nil {
		t.Fatal(err)
	}
	defer peer.Stop(ctx)
	waitFor(t, func() bool {
		s.PullOnce(ctx)
		mu.Lock()
		defer mu.Unlock()
		return len(lines) == 2 && strings.Contains(lines[1], "working again after")
	})
}

func TestTruncatedSnapshotIsAFailureNotARecovery(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"email":"u@x","key":"cat:gemini","until":"2099-01-01T00:00:00Z"},{"email":`))
	}))
	defer srv.Close()
	store := newMem()
	s, err := New(Config{
		Token: "0123456789abcdef-token",
		Peers: []string{srv.URL},
		Logf: func(f string, a ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(f, a...))
			mu.Unlock()
		},
	}, store)
	if err != nil {
		t.Fatal(err)
	}
	if n := s.PullOnce(context.Background()); n != 0 || store.has("u@x", "cat:gemini") {
		t.Fatalf("a cut-off snapshot must not be imported, got %d", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 1 || !strings.Contains(lines[0], "failed") {
		t.Fatalf("expected one failure line, got %v", lines)
	}
}

func TestPushFailuresAreThrottled(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	addr := freeAddr(t)
	s, err := New(Config{
		Token: "0123456789abcdef-token",
		Peers: []string{"http://" + addr},
		Logf: func(f string, a ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(f, a...))
			mu.Unlock()
		},
		PullInterval: time.Hour,
	}, newMem())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = s.Start(ctx)
	defer s.Stop(context.Background())
	for i := 0; i < 3; i++ {
		s.Publish(Mark{Email: "u@x", Key: "cat:gemini", Until: time.Now().Add(time.Hour)})
		time.Sleep(250 * time.Millisecond) // let each burst flush
	}
	mu.Lock()
	defer mu.Unlock()
	pushes := 0
	for _, l := range lines {
		if strings.Contains(l, "push to") {
			pushes++
		}
	}
	if pushes != 1 {
		t.Fatalf("expected one push failure line for repeated failures, got %v", lines)
	}
}
