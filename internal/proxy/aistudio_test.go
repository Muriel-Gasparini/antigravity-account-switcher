package proxy

import (
	"bytes"
	"context"

	"encoding/json"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAIStudioModelMapping(t *testing.T) {
	a := NewAIStudio([]AIStudioKey{{Name: "k", Key: "x"}}, nil, "", nil)
	cases := []struct {
		in, base, level string
		ok              bool
	}{
		{"gemini-4-carbon-high", "gemini-4-carbon", "high", true},
		{"models/gemini-4-neon-xhigh", "gemini-4-neon", "high", true},
		{"gemini-4-hydrogen-low", "gemini-4-hydrogen", "low", true},
		{"gemini-4-hydrogen", "gemini-4-hydrogen", "", true},
		{"gemini-4-hydrogen-tiered-high", "gemini-4-hydrogen", "high", true},
		{"gemini-3-flash", "gemini-3-flash", "", false},
		{"claude-opus-5-5-high", "claude-opus-5-5", "high", false},
	}
	for _, c := range cases {
		base, level, ok := a.aiStudioModel(c.in)
		if base != c.base || level != c.level || ok != c.ok {
			t.Errorf("%s -> (%s, %s, %v), want (%s, %s, %v)", c.in, base, level, ok, c.base, c.level, c.ok)
		}
	}
}

func TestBuildAIStudioRequest(t *testing.T) {
	body := `{"model":"gemini-4-carbon-high","project":"p","requestId":"r","request":{
		"contents":[
			{"role":"user","parts":[{"text":"hi"}]},
			{"role":"model","parts":[{"text":"thinking","thought":true,"thoughtSignature":"abc"},{"text":"answer","thoughtSignature":"def"},{"functionCall":{"name":"f","args":{}},"thoughtSignature":"ghi"}]}
		],
		"systemInstruction":{"role":"user","parts":[{"text":"sys"}]},
		"tools":[{"functionDeclarations":[{"name":"f"}]}],
		"generationConfig":{"maxOutputTokens":65536,"temperature":0.4,"thinkingConfig":{"thinkingBudget":0},"internalOnlyField":1},
		"sessionId":"s","labels":{"a":"b"}}}`
	out, err := buildAIStudioRequest([]byte(body), "gemini-4-carbon", "high")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	for _, k := range []string{"model", "project", "request", "sessionId", "labels", "requestId"} {
		if _, has := got[k]; has {
			t.Errorf("field %q must not reach AI Studio", k)
		}
	}
	gen := got["generationConfig"].(map[string]any)
	if gen["maxOutputTokens"] != float64(32768) || gen["temperature"] != 0.4 {
		t.Errorf("generationConfig = %v", gen)
	}
	if _, has := gen["internalOnlyField"]; has {
		t.Errorf("unknown generationConfig field kept: %v", gen)
	}
	th := gen["thinkingConfig"].(map[string]any)
	if th["thinkingLevel"] != "high" || th["includeThoughts"] != true || len(th) != 2 {
		t.Errorf("thinkingConfig = %v", th)
	}
	parts := got["contents"].([]any)[1].(map[string]any)["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("thought part must be dropped: %v", parts)
	}
	if _, has := parts[0].(map[string]any)["thoughtSignature"]; has {
		t.Errorf("text signature kept: %v", parts[0])
	}
	if parts[1].(map[string]any)["thoughtSignature"] != "skip_thought_signature_validator" {
		t.Errorf("functionCall signature = %v", parts[1])
	}
}

// fakeAIStudio answers per model; it records the models and keys it was asked for.
type fakeAIStudio struct {
	*httptest.Server
	mu     sync.Mutex
	models []string
	keys   []string
	bodies []map[string]any
}

func newFakeAIStudio(t *testing.T, decide func(model, key string) (int, string)) *fakeAIStudio {
	f := &fakeAIStudio{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/models/"), ":", 2)[0]
		key := r.Header.Get("x-goog-api-key")
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		f.mu.Lock()
		f.models = append(f.models, model)
		f.keys = append(f.keys, key)
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		status, resp := decide(model, key)
		if status == 200 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"from ` + model + `"}]}}],"modelVersion":"` + model + `"}` + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(f.Close)
	return f
}

const aiStudioQuota = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3600s"}]}}`

func genBody(t *testing.T, base, model string) (int, string) {
	t.Helper()
	return post(t, base, "/v1internal/models/"+model+":streamGenerateContent?alt=sse",
		`{"model":"`+model+`","project":"p","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"labels":{"x":"y"}}}`)
}

func TestE2E_AIStudioServesSameModelBeforeDowngrade(t *testing.T) {
	ais := newFakeAIStudio(t, func(model, key string) (int, string) { return 200, "" })
	studio := NewAIStudio([]AIStudioKey{{Name: "k1", Key: "key-1"}}, nil, ais.URL, nil)
	env := newRoutedEnvWith(t, func(token, path string) (int, string) {
		if strings.Contains(path, "carbon") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), []Option{WithAIStudio(studio)}, WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	code, body := genBody(t, env.server.URL, "gemini-4-carbon-high")
	if code != 200 || !strings.Contains(body, `"response":`) || !strings.Contains(body, "from gemini-4-carbon") {
		t.Fatalf("expected AI Studio carbon wrapped as a Cloud Code response, got %d %s", code, body)
	}
	for _, c := range env.upstream.snapshot() {
		if !strings.Contains(c.Path, "carbon") {
			t.Fatalf("the pool must not downgrade while AI Studio can serve carbon: %+v", env.upstream.snapshot())
		}
	}
	if _, has := ais.bodies[0]["labels"]; has {
		t.Fatalf("Cloud Code fields leaked to AI Studio: %v", ais.bodies[0])
	}
}

func TestE2E_AIStudioQuotaThenNextModel(t *testing.T) {
	ais := newFakeAIStudio(t, func(model, key string) (int, string) {
		if model == "gemini-4-carbon" {
			return 429, aiStudioQuota
		}
		return 200, ""
	})
	studio := NewAIStudio([]AIStudioKey{{Name: "k1", Key: "key-1"}, {Name: "k2", Key: "key-2"}}, nil, ais.URL, nil)
	env := newRoutedEnvWith(t, func(token, path string) (int, string) {
		if strings.Contains(path, "carbon") || strings.Contains(path, "neon") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), []Option{WithAIStudio(studio)}, WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	code, body := genBody(t, env.server.URL, "gemini-4-carbon-high")
	if code != 200 || !strings.Contains(body, "from gemini-4-neon") {
		t.Fatalf("expected neon from AI Studio after carbon is out everywhere, got %d %s (asked %v)", code, body, ais.models)
	}
	// Both keys were tried for carbon; the second request must skip carbon on AI Studio (keys are blocked).
	ais.mu.Lock()
	ais.models = nil
	ais.mu.Unlock()
	_, _ = genBody(t, env.server.URL, "gemini-4-carbon-high")
	for _, m := range ais.models {
		if m == "gemini-4-carbon" {
			t.Fatalf("blocked carbon keys were retried: %v", ais.models)
		}
	}
}

func TestE2E_AIStudioRejectionFallsBackToPoolChain(t *testing.T) {
	ais := newFakeAIStudio(t, func(model, key string) (int, string) {
		return 400, `{"error":{"code":400,"message":"bad","status":"INVALID_ARGUMENT"}}`
	})
	studio := NewAIStudio([]AIStudioKey{{Name: "k1", Key: "key-1"}}, nil, ais.URL, nil)
	env := newRoutedEnvWith(t, func(token, path string) (int, string) {
		if strings.Contains(path, "gemini-") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), []Option{WithAIStudio(studio)}, WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code, body := genBody(t, env.server.URL, "gemini-4-hydrogen-high"); code != 200 {
		t.Fatalf("hydrogen should end on Sonnet when AI Studio rejects, got %d %s", code, body)
	}
	calls := env.upstream.snapshot()
	if last := calls[len(calls)-1]; !strings.Contains(last.Path, "claude-sonnet") {
		t.Fatalf("expected Sonnet last, got %+v", calls)
	}
}

func TestAIStudioRetryDelay(t *testing.T) {
	if d := aiStudioRetryDelay([]byte(aiStudioQuota)); d != time.Hour {
		t.Fatalf("retry delay = %s", d)
	}
	if d := aiStudioRetryDelay([]byte(`{}`)); d != time.Minute {
		t.Fatalf("default retry delay = %s", d)
	}
}

type recordingMetrics struct {
	mu   sync.Mutex
	recs []*domain.TokenMetric
}

func (r *recordingMetrics) Record(_ context.Context, m *domain.TokenMetric) error {
	r.mu.Lock()
	r.recs = append(r.recs, m)
	r.mu.Unlock()
	return nil
}
func (r *recordingMetrics) GetSummary(context.Context, string, string) (*domain.AggregatedMetrics, error) {
	return &domain.AggregatedMetrics{}, nil
}
func (r *recordingMetrics) GetAccountSummaries(context.Context, string) (map[string]*domain.AggregatedMetrics, error) {
	return nil, nil
}
func (r *recordingMetrics) GetDailyHistory(context.Context, string, int) ([]*domain.DailyTokenUsage, error) {
	return nil, nil
}

func TestE2E_AIStudioUsageIsRecorded(t *testing.T) {
	ais := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":4,"totalTokenCount":15}}` + "\n\n"))
	}))
	t.Cleanup(ais.Close)
	metrics := &recordingMetrics{}
	studio := NewAIStudio([]AIStudioKey{{Name: "k1", Key: "key-1"}}, nil, ais.URL, nil)
	env := newRoutedEnvWith(t, func(token, path string) (int, string) {
		if strings.Contains(path, "carbon") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), []Option{WithAIStudio(studio), WithMetricsRepository(metrics)}, WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code, body := genBody(t, env.server.URL, "gemini-4-carbon-high"); code != 200 || !strings.Contains(body, `"response":`) {
		t.Fatalf("got %d %s", code, body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		metrics.mu.Lock()
		n := len(metrics.recs)
		metrics.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if len(metrics.recs) != 1 || metrics.recs[0].AccountID != AIStudioAccountID || metrics.recs[0].TotalTokens != 15 {
		t.Fatalf("recorded %+v", metrics.recs)
	}
}

func TestE2E_AIStudioInvalidKeyIsSkipped(t *testing.T) {
	ais := newFakeAIStudio(t, func(model, key string) (int, string) {
		if key == "bad" {
			return 400, `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`
		}
		return 200, ""
	})
	studio := NewAIStudio([]AIStudioKey{{Name: "bad", Key: "bad"}, {Name: "good", Key: "good"}}, nil, ais.URL, nil)
	studio.next = 0 // start on the invalid key
	env := newRoutedEnvWith(t, func(token, path string) (int, string) {
		if strings.Contains(path, "carbon") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts(), []Option{WithAIStudio(studio)}, WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))

	if code, body := genBody(t, env.server.URL, "gemini-4-carbon-high"); code != 200 || !strings.Contains(body, "from gemini-4-carbon") {
		t.Fatalf("an invalid key must not stop AI Studio; got %d %s (keys %v)", code, body, ais.keys)
	}
	if !studio.isBlocked(0, "gemini-4-carbon", time.Now()) {
		t.Fatalf("invalid key was not parked")
	}
}

func TestAIStudioUnaryAnswerAndUsage(t *testing.T) {
	ais := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`))
	}))
	t.Cleanup(ais.Close)
	studio := NewAIStudio([]AIStudioKey{{Name: "k", Key: "k"}}, nil, ais.URL, nil)
	var got []byte
	w := httptest.NewRecorder()
	served, _, err := studio.Serve(context.Background(), w, "/v1internal:generateContent", []byte(`{"model":"gemini-4-neon-high","request":{"contents":[]}}`), "gemini-4-neon-high",
		AIStudioRelay{Unary: func(b []byte) { got = b }})
	if !served || err != nil || !strings.HasPrefix(w.Body.String(), `{"response":`) {
		t.Fatalf("served=%v err=%v body=%s", served, err, w.Body.String())
	}
	if u, _ := parseSSEData(got); u == nil || u.TotalTokenCount != 5 {
		t.Fatalf("unary usage not passed on: %s", got)
	}
}

func TestAIStudioCutOffUnaryAnswerIsNotServed(t *testing.T) {
	ais := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "500")
		_, _ = w.Write([]byte(`{"candidates":[`))
	}))
	t.Cleanup(ais.Close)
	studio := NewAIStudio([]AIStudioKey{{Name: "k", Key: "k"}}, nil, ais.URL, nil)
	w := httptest.NewRecorder()
	served, _, _ := studio.Serve(context.Background(), w, "/v1internal:generateContent", []byte(`{"model":"gemini-4-neon-high","request":{"contents":[]}}`), "gemini-4-neon-high", AIStudioRelay{})
	if served || w.Body.Len() != 0 {
		t.Fatalf("a cut-off answer was sent as a success: served=%v body=%q", served, w.Body.String())
	}
}

func TestE2E_AIStudioServesWithEmptyPool(t *testing.T) {
	ais := newFakeAIStudio(t, func(model, key string) (int, string) { return 200, "" })
	studio := NewAIStudio([]AIStudioKey{{Name: "k1", Key: "key-1"}}, nil, ais.URL, nil)
	env := newRoutedEnvWith(t, func(token, path string) (int, string) { return 200, "" }, nil, []Option{WithAIStudio(studio)},
		WithFallbackRules(userChainRules), WithContinueWith(nil), WithForcePrimary(false))
	if code, body := genBody(t, env.server.URL, "gemini-4-neon-high"); code != 200 || !strings.Contains(body, "from gemini-4-neon") {
		t.Fatalf("AI Studio must serve even without pool accounts, got %d %s", code, body)
	}
}

// AI Studio ends events with CRLF ("data: {...}\r\n\r\n"). The wrapped stream must keep one consistent line
// ending; mixing "\n" and "\r\n" ("data: {...}\n\r\n") makes clients that split events on "\r\n\r\n" merge
// all events into one payload ("proto: syntax error (line 2:1): unexpected token {").
func TestWrapSSE_KeepsEventFraming(t *testing.T) {
	for _, eol := range []string{"\r\n", "\n"} {
		in := "data: {\"a\":1}" + eol + eol + "data: {\"b\":2}" + eol + eol
		var out bytes.Buffer
		if err := wrapSSE(&out, strings.NewReader(in)); err != nil {
			t.Fatal(err)
		}
		want := `data: {"response":{"a":1}}` + eol + eol + `data: {"response":{"b":2}}` + eol + eol
		if out.String() != want {
			t.Fatalf("eol %q:\n got %q\nwant %q", eol, out.String(), want)
		}
		if events := strings.Split(strings.TrimSuffix(out.String(), eol+eol), eol+eol); len(events) != 2 {
			t.Fatalf("eol %q: expected 2 events, got %d: %q", eol, len(events), out.String())
		}
	}
}

func TestAIStudio_WaitsForBrieflyRateLimitedKey(t *testing.T) {
	var calls atomic.Int32
	ais := newFakeAIStudio(t, func(model, key string) (int, string) {
		if calls.Add(1) == 1 {
			return 429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}`
		}
		return 200, ""
	})
	studio := NewAIStudio([]AIStudioKey{{Name: "only", Key: "key-1"}}, nil, ais.URL, nil)
	studio.maxWait = 40 * time.Second
	rec := httptest.NewRecorder()
	go func() {
		// Free the key early: the wait must notice the block ending, not sleep a fixed time.
		time.Sleep(200 * time.Millisecond)
		studio.mu.Lock()
		for k := range studio.blocked {
			studio.blocked[k] = time.Now().Add(300 * time.Millisecond)
		}
		studio.mu.Unlock()
	}()
	served, _, err := studio.Serve(context.Background(), rec, "/v1internal:streamGenerateContent", []byte(`{"model":"gemini-4-hydrogen","request":{"contents":[]}}`), "gemini-4-hydrogen-high", AIStudioRelay{})
	if err != nil || !served {
		t.Fatalf("a key that frees up within maxWait must serve: served=%v err=%v", served, err)
	}
}

func TestAIStudio_DoesNotWaitForLongBlocks(t *testing.T) {
	ais := newFakeAIStudio(t, func(model, key string) (int, string) {
		return 429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"26000s"}]}}`
	})
	studio := NewAIStudio([]AIStudioKey{{Name: "only", Key: "key-1"}}, nil, ais.URL, nil)
	start := time.Now()
	served, _, err := studio.Serve(context.Background(), httptest.NewRecorder(), "/v1internal:streamGenerateContent", []byte(`{"model":"gemini-4-hydrogen","request":{"contents":[]}}`), "gemini-4-hydrogen-high", AIStudioRelay{})
	if served || err != nil || time.Since(start) > 5*time.Second {
		t.Fatalf("a daily-limit block must fail at once: served=%v err=%v took=%s", served, err, time.Since(start))
	}
}

func TestAIStudio_StreamThatEndsBeforeFirstEventTriesNextKey(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if calls.Add(1) == 1 {
			return // ends with no event at all
		}
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}\r\n\r\n"))
	}))
	defer srv.Close()
	studio := NewAIStudio([]AIStudioKey{{Name: "k1", Key: "key-1"}, {Name: "k2", Key: "key-2"}}, nil, srv.URL, nil)
	rec := httptest.NewRecorder()
	served, keyName, err := studio.Serve(context.Background(), rec, "/v1internal:streamGenerateContent", []byte(`{"model":"gemini-4-hydrogen","request":{"contents":[]}}`), "gemini-4-hydrogen-high", AIStudioRelay{})
	if err != nil || !served || calls.Load() != 2 {
		t.Fatalf("an empty stream must fall through to the next key: served=%v key=%s calls=%d err=%v", served, keyName, calls.Load(), err)
	}
	if !strings.Contains(rec.Body.String(), `"response"`) || !strings.Contains(rec.Body.String(), "\r\n\r\n") {
		t.Fatalf("the served stream must be relayed intact, got %q", rec.Body.String())
	}
}

func TestAIStudio_NoWaitWhileAUsableKeyIsUnblocked(t *testing.T) {
	studio := NewAIStudio([]AIStudioKey{{Name: "k1", Key: "key-1"}, {Name: "k2", Key: "key-2"}}, nil, "http://unused", nil)
	studio.block(0, "gemini-4-hydrogen", time.Minute)
	if d := studio.soonestFree("gemini-4-hydrogen"); d != 0 {
		t.Fatalf("key 2 is not blocked, so there is nothing to wait for, got %s", d)
	}
	studio.block(1, "gemini-4-hydrogen", 30*time.Second)
	if d := studio.soonestFree("gemini-4-hydrogen"); d <= 0 || d > 30*time.Second {
		t.Fatalf("with every key blocked the shortest block decides, got %s", d)
	}
}
