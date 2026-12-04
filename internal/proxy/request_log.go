package proxy

import (
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
)

// statusRecorder captures the status code sent to the client while preserving streaming (Flush).
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the underlying writer (http.ResponseController compatibility).
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// requestTrace accumulates what happened to one proxied request for a single summary log line.
type requestTrace struct {
	start     time.Time
	host      string // set for pass-through (non Cloud Code) traffic
	path      string
	requested string
	model     string
	account   string
	attempts  int
	retries   []string // why each earlier attempt was retried, e.g. "429@a@x", "token-refresh"
}

// retry records why the current attempt did not produce the answer, so slow multi-attempt
// requests can be explained from the log alone.
func (t *requestTrace) retry(reason string) {
	if len(t.retries) < 8 {
		t.retries = append(t.retries, reason)
	}
}

// String names the failure kind for logs.
func (k ExhaustionKind) String() string {
	switch k {
	case KindCapacity:
		return "capacity"
	case KindUnavailable:
		return "unavailable"
	default:
		return "quota"
	}
}

func (t *requestTrace) at(acc *domain.Account, model string, attempt int) {
	if acc != nil {
		t.account = acc.Email
	}
	t.model = model
	t.attempts = attempt + 1
}

var requestLogEnabled = os.Getenv("ANTIGRAVITY_REQUEST_LOG") != "0"

func (t *requestTrace) log(status int) {
	if !requestLogEnabled {
		return
	}
	model := t.model
	if t.requested != "" && t.requested != t.model {
		model = t.requested + "->" + t.model
	}
	if model == "" {
		model = "-"
	}
	target := t.path
	if t.host != "" {
		target = t.host + t.path + " (pass-through)"
	}
	retried := ""
	if len(t.retries) > 0 {
		retried = " upstream_errors=" + strings.Join(t.retries, ",")
	}
	log.Printf("proxy %s model=%s account=%s status=%d attempts=%d dur=%s%s",
		target, model, t.account, status, t.attempts, time.Since(t.start).Round(time.Millisecond), retried)
}
