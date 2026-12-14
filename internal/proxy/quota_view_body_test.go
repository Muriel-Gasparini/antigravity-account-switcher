package proxy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"testing"
)

func gzipResp(t *testing.T, n int) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(bytes.Repeat([]byte(" "), n))
	_ = zw.Close()
	h := http.Header{}
	h.Set("Content-Encoding", "gzip")
	return &http.Response{Header: h, Body: io.NopCloser(&buf)}
}

func TestReadQuotaViewBody_GzipExpandingPastLimitIsNotRewritten(t *testing.T) {
	if _, _, ok := readQuotaViewBody(gzipResp(t, maxQuotaViewBody+1)); ok {
		t.Fatal("a gzip body that expands past the limit must be forwarded untouched")
	}
	if _, dec, ok := readQuotaViewBody(gzipResp(t, maxQuotaViewBody)); !ok || len(dec) != maxQuotaViewBody {
		t.Fatalf("a body of exactly the limit may still be rewritten (ok=%v len=%d)", ok, len(dec))
	}
}
