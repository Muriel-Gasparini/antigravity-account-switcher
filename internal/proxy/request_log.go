package proxy

import (
	"encoding/json"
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
	planned   string // model the serve chain starts from (requested, or the forced primary)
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
	case KindNeedsVerification:
		return "needs-verification"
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

// upstreamErrorMessage extracts Google's error message from an error body for logs (shortened).
func upstreamErrorMessage(body []byte) string {
	var env struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := ""
	if err := json.Unmarshal(body, &env); err == nil && env.Error.Message != "" {
		msg = env.Error.Status + " " + env.Error.Message
	} else {
		msg = string(body)
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	return msg
}

// logUpstreamError logs a non-quota upstream error so failed fallbacks can be diagnosed.
func logUpstreamError(status int, model, email string, body []byte) {
	log.Printf("upstream %d model=%s account=%s: %s", status, model, email, upstreamErrorMessage(body))
}

// logBodyTooLarge records a request rejected for its size, so the cap can be tuned.
func logBodyTooLarge(path string, contentLength, limit int64) {
	log.Printf("proxy %s rejected: request body larger than %d MB (Content-Length %d)", path, limit>>20, contentLength)
}

// thinkingConfigSummary returns the request's generationConfig.thinkingConfig as compact JSON (or "-").
func thinkingConfigSummary(doc map[string]any) string {
	req, ok := ResolveRequestMap(doc)
	if !ok {
		return "-"
	}
	genCfg, ok := GetGenerationConfig(req)
	if !ok {
		return "-"
	}
	b, err := json.Marshal(genCfg["thinkingConfig"])
	if err != nil {
		return "?"
	}
	return string(b)
}

func logThinkingRewrite(from, to, before, after string) {
	if from == to {
		return
	}
	log.Printf("rewrite %s->%s thinkingConfig %s => %s", from, to, before, after)
}

// chainStart is the model the serve chain started from: the forced primary when force_primary rewrote the
// request, otherwise what the client asked for.
func (t *requestTrace) chainStart() string {
	if t.planned != "" {
		return t.planned
	}
	return t.requested
}
