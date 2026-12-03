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
)

func TestWrap_AttachesToHealthySharedPool(t *testing.T) {
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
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
