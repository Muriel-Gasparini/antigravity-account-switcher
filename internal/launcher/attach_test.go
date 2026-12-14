package launcher

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/store/sqlite"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/web"
)

func TestWrap_AttachesToHealthySharedPool(t *testing.T) {
	pool := httptest.NewServer(realSwitcher(t, true))
	defer pool.Close()

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	code, err := Wrap(ctx, []string{"sh", "-c", `echo "CC=$CLOUD_CODE_URL HP=$HTTPS_PROXY"`},
		WithExternalProxy(pool.URL),
		WithDBPath(filepath.Join(t.TempDir(), "must-not-be-created.db")),
		WithIO(strings.NewReader(""), &out, &out),
	)
	if err != nil || code != 0 {
		t.Fatalf("wrap failed: code=%d err=%v out=%s", code, err, out.String())
	}
	want := "CC=" + pool.URL + " HP=" + pool.URL
	if !strings.Contains(out.String(), want) {
		t.Fatalf("child must be pointed at the shared pool (%s), got %q", want, out.String())
	}
}

func TestWrap_FallsBackWhenSharedPoolIsDown(t *testing.T) {
	// The private proxy starts with an empty database and would try to import a login from HOME: keep the
	// test away from the developer's real credentials and config.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTIGRAVITY_CONFIG_DIR", t.TempDir())
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code, err := Wrap(ctx, []string{"sh", "-c", `echo "CC=$CLOUD_CODE_URL"`},
		WithExternalProxy("http://127.0.0.1:1"), // nothing listens here
		WithDBPath(filepath.Join(t.TempDir(), "fallback.db")),
		WithIO(strings.NewReader(""), &out, &out),
	)
	if err != nil || code != 0 {
		t.Fatalf("wrap failed: code=%d err=%v out=%s", code, err, out.String())
	}
	if !strings.Contains(out.String(), "unreachable") || !strings.Contains(out.String(), "CC=http://127.0.0.1:") || strings.Contains(out.String(), "CC=http://127.0.0.1:1\n") {
		t.Fatalf("expected private in-process proxy fallback, got %q", out.String())
	}
}

// realSwitcher is the real dashboard/proxy server, with or without its proxy handler.
func realSwitcher(t *testing.T, withProxy bool) http.Handler {
	t.Helper()
	t.Setenv("ANTIGRAVITY_CONFIG_DIR", t.TempDir())
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var opts []web.Option
	if withProxy {
		opts = append(opts, web.WithProxyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	}
	srv, err := web.NewServer(sqlite.NewAccountRepository(db), sqlite.NewQuotaRepository(db), nil, nil, nil, nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func TestExternalProxyHealthy_OnlyAcceptsASwitcherWithItsProxy(t *testing.T) {
	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><title>dashboard</title>"))
	}))
	defer html.Close()
	if externalProxyHealthy(html.URL) {
		t.Fatal("a 200 HTML page (SPA fallback) must not count as a healthy pool")
	}
	noProxy := httptest.NewServer(realSwitcher(t, false))
	defer noProxy.Close()
	if externalProxyHealthy(noProxy.URL) {
		t.Fatal("a switcher without its proxy must not count as a healthy pool")
	}
	withProxy := httptest.NewServer(realSwitcher(t, true))
	defer withProxy.Close()
	if !externalProxyHealthy(withProxy.URL) {
		t.Fatal("the real switcher with its proxy must count as healthy")
	}
}
