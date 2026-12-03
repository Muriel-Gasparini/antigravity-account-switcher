package proxy

import (
	"log"
	"net/http"
	"os"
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
	log.Printf("proxy %s model=%s account=%s status=%d attempts=%d dur=%s",
		target, model, t.account, status, t.attempts, time.Since(t.start).Round(time.Millisecond))
}
