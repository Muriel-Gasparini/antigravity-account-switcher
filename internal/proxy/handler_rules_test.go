package proxy

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/store/sqlite"
)

type upstreamCall struct{ Token, Path string }

// fakeUpstream answers per (token, path) via decide: return status (200 default) and optional body.
type fakeUpstream struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []upstreamCall
	decide func(token, path string) (int, string)
}

func newFakeUpstream(t *testing.T, decide func(token, path string) (int, string)) *fakeUpstream {
	f := &fakeUpstream{decide: decide}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		f.calls = append(f.calls, upstreamCall{token, r.URL.Path})
		f.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		status, body := f.decide(token, r.URL.Path)
		if status == 0 {
			status = 200
		}
		if status == 200 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeUpstream) snapshot() []upstreamCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]upstreamCall(nil), f.calls...)
}

const capacityBody = `{"error":{"code":503,"message":"No capacity available for model gemini-4-hydrogen-high on the server","status":"UNAVAILABLE"}}`
const quotaBody = `{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`

type routedEnv struct {
	server   *httptest.Server
	upstream *fakeUpstream
	repo     domain.AccountRepository
	engine   *FailoverEngine
}

func newRoutedEnv(t *testing.T, decide func(token, path string) (int, string), accounts []*domain.Account, opts ...FailoverOption) *routedEnv {
	t.Helper()
	return newRoutedEnvWith(t, decide, accounts, nil, opts...)
}

func newRoutedEnvWith(t *testing.T, decide func(token, path string) (int, string), accounts []*domain.Account, hopts []Option, opts ...FailoverOption) *routedEnv {
	t.Helper()
	up := newFakeUpstream(t, decide)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "routed.db"))
	if err != nil {
		t.Fatalf("sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	accRepo := sqlite.NewAccountRepository(db)
	quotaRepo := sqlite.NewQuotaRepository(db)
	eventRepo := sqlite.NewEventRepository(db)
	bc := NewBroadcaster(100)

	now := time.Now().UTC()
	for _, a := range accounts {
		a.CreatedAt, a.UpdatedAt = now, now.Add(-time.Duration(len(a.ID))*time.Minute)
		if a.Status == "" {
			a.Status = domain.AccountStatusActive
		}
		if err := accRepo.Create(context.Background(), a); err != nil {
			t.Fatalf("create %s: %v", a.ID, err)
		}
	}

	base := []FailoverOption{
		WithQuotaRepository(quotaRepo),
		WithModelFallback("gemini-pro-orchestrator-argon", "claude-sonnet-5-5-high", true),
		WithModelAvailability(rulesLister),
		WithFallbackRules(userRules),
		WithAccountPriority(userPriority),
	}
	engine := NewFailoverEngine(accRepo, bc, eventRepo, append(base, opts...)...)
	engine.prefetchPoolAvailability(context.Background())

	handler, err := NewProxyHandler(accRepo, append([]Option{WithTargetURL(up.URL), WithEventBroadcaster(bc), WithEventRepository(eventRepo), WithFailoverEngine(engine)}, hopts...)...)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &routedEnv{srv, up, accRepo, engine}
}

func standardAccounts() []*domain.Account {
	return []*domain.Account{
		{ID: "s1", Email: "s1@x", AccessToken: "swarm-1", IsActive: true},
		{ID: "u", Email: "u@x", AccessToken: "heavy-u"},
		{ID: "h1", Email: "h1@x", AccessToken: "heavy-1"},
	}
}

func post(t *testing.T, base, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func gen(t *testing.T, base, model string) int {
	t.Helper()
	code, _ := post(t, base, "/v1internal/models/"+model+":streamGenerateContent?alt=sse", `{"model":"`+model+`","contents":[{"parts":[{"text":"hi"}]}]}`)
	return code
}

func TestE2E_PreferredAccountServesGemini_AndIDEseesBestTier(t *testing.T) {
	env := newRoutedEnv(t, func(string, string) (int, string) { return 200, "" }, standardAccounts())

	// Model-less call (what the IDE uses to list models) must reach the preferred heavy account, not the active swarm one.
	if code, _ := post(t, env.server.URL, "/v1internal:fetchAvailableModels", `{}`); code != 200 {
		t.Fatalf("fetchAvailableModels: %d", code)
	}
	if gen(t, env.server.URL, "gemini-4-neon-high") != 200 {
		t.Fatalf("generation failed")
	}
	calls := env.upstream.snapshot()
	if len(calls) != 2 || calls[0].Token != "heavy-u" || calls[1].Token != "heavy-u" || !strings.Contains(calls[1].Path, "gemini-4-neon-high") {
		t.Fatalf("both calls must go to preferred account u with the chosen model, got %+v", calls)
	}
}

func TestE2E_GeminiThroughAllAccountsThenClaude(t *testing.T) {
	// Every account's Gemini quota is spent; Claude works on heavy accounts.
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "gemini-4-") {
			return 429, quotaBody
		}
		return 200, ""
	}, standardAccounts())

	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("expected 200 via Claude fallback, got %d", code)
	}
	calls := env.upstream.snapshot()
	// Neon is paid-only: the free account s1 is never tried for it.
	want := []upstreamCall{
		{"heavy-u", "gemini-4-neon-high"}, {"heavy-1", "gemini-4-neon-high"},
		{"heavy-u", "claude-opus-5-5-medium"},
	}
	if len(calls) != len(want) {
		t.Fatalf("expected %d upstream calls (u, h1 Gemini then u Claude), got %+v", len(want), calls)
	}
	for i, w := range want {
		if calls[i].Token != w.Token || !strings.Contains(calls[i].Path, w.Path) {
			t.Fatalf("call %d: want %+v got %+v (all: %+v)", i, w, calls[i], calls)
		}
	}

	// The next request skips the doomed Gemini attempts entirely.
	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("second request failed: %d", code)
	}
	calls = env.upstream.snapshot()
	if len(calls) != 4 || calls[3].Token != "heavy-u" || !strings.Contains(calls[3].Path, "claude-opus-5-5-medium") {
		t.Fatalf("second request must go straight to Claude on u, got %+v", calls[len(want):])
	}
}

func TestE2E_Capacity503RotatesPerModel(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if token == "heavy-u" && strings.Contains(path, "hydrogen") {
			return 503, capacityBody
		}
		return 200, ""
	}, standardAccounts())

	if code := gen(t, env.server.URL, "gemini-4-hydrogen-high"); code != 200 {
		t.Fatalf("expected 200, got %d", code)
	}
	calls := env.upstream.snapshot()
	if len(calls) != 2 || calls[0].Token != "heavy-u" || calls[1].Token != "heavy-1" || !strings.Contains(calls[1].Path, "hydrogen") {
		t.Fatalf("503 must rotate hydrogen u -> h1 keeping the model, got %+v", calls)
	}
	// Next hydrogen request skips u; neon is unaffected on u.
	gen(t, env.server.URL, "gemini-4-hydrogen-high")
	gen(t, env.server.URL, "gemini-4-neon-high")
	calls = env.upstream.snapshot()
	if len(calls) != 4 || calls[2].Token != "heavy-1" || calls[3].Token != "heavy-u" || !strings.Contains(calls[3].Path, "neon") {
		t.Fatalf("expected hydrogen on h1 then neon on u, got %+v", calls[2:])
	}
}

func TestE2E_NonCapacity503IsForwardedUntouched(t *testing.T) {
	env := newRoutedEnv(t, func(string, string) (int, string) { return 503, `{"error":"boom"}` }, standardAccounts())
	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 503 {
		t.Fatalf("plain 503 must pass through, got %d", code)
	}
	if n := len(env.upstream.snapshot()); n != 1 {
		t.Fatalf("plain 503 must not trigger failover, got %d upstream calls", n)
	}
}

func TestE2E_ForcePrimaryDisabledKeepsChosenModel(t *testing.T) {
	env := newRoutedEnv(t, func(string, string) (int, string) { return 200, "" },
		[]*domain.Account{{ID: "s1", Email: "s1@x", AccessToken: "swarm-1", IsActive: true}}, WithForcePrimary(false))
	if gen(t, env.server.URL, "gemini-3-flash") != 200 {
		t.Fatalf("request failed")
	}
	calls := env.upstream.snapshot()
	if len(calls) != 1 || !strings.Contains(calls[0].Path, "gemini-3-flash") || strings.Contains(calls[0].Path, "argon") {
		t.Fatalf("model must reach upstream untouched, got %+v", calls)
	}
}

func TestE2E_CatalogStaysOnOneAccountWhileTrafficMoves(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if token == "heavy-u" && strings.Contains(path, "hydrogen") {
			return 503, capacityBody
		}
		return 200, ""
	}, standardAccounts())

	gen(t, env.server.URL, "gemini-4-hydrogen-high") // u has no capacity -> traffic moves to h1
	post(t, env.server.URL, "/v1internal:fetchAvailableModels", `{}`)
	post(t, env.server.URL, "/v1internal:loadCodeAssist", `{}`)
	post(t, env.server.URL, "/v1internal:retrieveUserQuota", `{}`)

	calls := env.upstream.snapshot()
	if len(calls) != 5 {
		t.Fatalf("expected 5 upstream calls, got %+v", calls)
	}
	if calls[2].Token != "heavy-u" || calls[3].Token != "heavy-u" {
		t.Fatalf("catalog/tier calls must stay on the stable preferred account u, got %+v", calls[2:4])
	}
	if calls[4].Token != "heavy-1" {
		t.Fatalf("quota view must follow the account actually serving traffic (h1), got %+v", calls[4])
	}
}

func TestE2E_NotFound404MovesToAnEntitledAccount(t *testing.T) {
	notFound := `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if token == "heavy-u" && strings.Contains(path, "neon") {
			return 404, notFound // u is not entitled to neon
		}
		return 200, ""
	}, standardAccounts())

	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("expected 200 from an entitled account, got %d", code)
	}
	gen(t, env.server.URL, "gemini-4-neon-high")     // must skip u directly
	gen(t, env.server.URL, "gemini-4-hydrogen-high") // other models still use u
	calls := env.upstream.snapshot()
	want := []upstreamCall{{"heavy-u", "neon"}, {"heavy-1", "neon"}, {"heavy-1", "neon"}, {"heavy-u", "hydrogen"}}
	if len(calls) != len(want) {
		t.Fatalf("expected %d calls, got %+v", len(want), calls)
	}
	for i, w := range want {
		if calls[i].Token != w.Token || !strings.Contains(calls[i].Path, w.Path) {
			t.Fatalf("call %d: want %+v got %+v (all %+v)", i, w, calls[i], calls)
		}
	}
}

func TestE2E_NotFoundOnNonGenerationPathPassesThrough(t *testing.T) {
	env := newRoutedEnv(t, func(string, string) (int, string) { return 404, `{"error":{"status":"NOT_FOUND"}}` }, standardAccounts())
	if code, _ := post(t, env.server.URL, "/v1internal:fetchUserInfo", `{}`); code != 404 {
		t.Fatalf("model-less 404 must pass through, got %d", code)
	}
	if n := len(env.upstream.snapshot()); n != 1 {
		t.Fatalf("model-less 404 must not trigger failover, got %d calls", n)
	}
}

const modelListBody = `{"models":{` +
	`"gemini-4-hydrogen-sonar":{"quotaInfo":{"resetTime":"2026-12-03T12:43:07Z"}},` +
	`"claude-opus-5-5-high":{"quotaInfo":{"remainingFraction":1}},` +
	`"claude-sonnet-5-5-disabled":{"disabled":true,"quotaInfo":{"resetTime":"2026-12-03T12:43:07Z"}}` +
	`},"defaultAgentModelId":"x"}`

func TestE2E_ModelListLimitsDescribeThePool(t *testing.T) {
	for _, gz := range []bool{false, true} {
		env := newRoutedEnv(t, func(string, string) (int, string) { return 200, "" }, standardAccounts())
		seedGeminiQuota(env, 0.6)
		// Replace the fake upstream with one that serves a model list where u's Gemini is at 0%.
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if gz {
				w.Header().Set("Content-Encoding", "gzip")
				zw := gzip.NewWriter(w)
				_, _ = zw.Write([]byte(modelListBody))
				_ = zw.Close()
				return
			}
			_, _ = w.Write([]byte(modelListBody))
		}))
		defer up.Close()
		handler, _ := NewProxyHandler(env.repo, WithTargetURL(up.URL), WithFailoverEngine(env.engine))
		srv := httptest.NewServer(handler)
		defer srv.Close()

		req, _ := http.NewRequest("POST", srv.URL+"/v1internal:fetchAvailableModels", strings.NewReader(`{}`))
		req.Header.Set("Accept-Encoding", "gzip") // raw transport: we see exactly what the proxy sends
		resp, err := (&http.Transport{DisableCompression: true}).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("gz=%v: rewritten body must be sent uncompressed", gz)
		}
		var doc struct {
			Models map[string]struct {
				Disabled  bool `json:"disabled"`
				QuotaInfo struct {
					RemainingFraction *float64 `json:"remainingFraction"`
					ResetTime         string   `json:"resetTime"`
				} `json:"quotaInfo"`
			} `json:"models"`
			Default string `json:"defaultAgentModelId"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("gz=%v: bad JSON %q: %v", gz, b, err)
		}
		h := doc.Models["gemini-4-hydrogen-sonar"].QuotaInfo
		if h.RemainingFraction == nil || *h.RemainingFraction <= 0 || h.ResetTime != "" {
			t.Fatalf("gz=%v: Gemini limit must reflect the pool (other accounts can serve it), got %+v", gz, h)
		}
		if d := doc.Models["claude-sonnet-5-5-disabled"].QuotaInfo; d.RemainingFraction != nil {
			t.Fatalf("gz=%v: disabled placeholder models must stay untouched, got %+v", gz, d)
		}
		if doc.Default != "x" {
			t.Fatalf("gz=%v: unrelated fields must be preserved", gz)
		}
	}
}

func TestE2E_ModelListKeepsZeroWhenNoAccountCanServe(t *testing.T) {
	env := newRoutedEnv(t, func(string, string) (int, string) { return 200, "" }, standardAccounts())
	ctx := context.Background()
	for _, id := range []string{"u", "h1", "s1"} {
		a, _ := env.repo.GetByID(ctx, id)
		env.engine.HandleExhaustion(ctx, a, "gemini-4-hydrogen-sonar")
	}
	out := env.engine.PoolQuotaView(ctx, "/v1internal:fetchAvailableModels", []byte(modelListBody))
	var doc struct {
		Models map[string]struct {
			QuotaInfo struct {
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"quotaInfo"`
		} `json:"models"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v (%s)", err, out)
	}
	m, ok := doc.Models["gemini-4-hydrogen-sonar"]
	if !ok {
		t.Fatalf("hydrogen entry missing: %s", out)
	}
	if q := m.QuotaInfo; q.ResetTime != "2026-12-03T12:43:07Z" || (q.RemainingFraction != nil && *q.RemainingFraction != 0) {
		t.Fatalf("when nobody can serve the model the upstream 0%% and reset time must be kept, got %+v", q)
	}
}

func TestPoolQuotaView_SummaryGroups(t *testing.T) {
	env := newRoutedEnv(t, func(string, string) (int, string) { return 200, "" }, standardAccounts())
	in := `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"g5","window":"5h","remainingFraction":0,"resetTime":"2026-12-03T12:00:00Z"}]}]}`
	// Without quota data for the serving account the upstream values stay: no evidence quota is back.
	if out := env.engine.PoolQuotaView(context.Background(), "/v1internal:retrieveUserQuotaSummary", []byte(in)); string(out) != in {
		t.Fatalf("unknown pool quota must keep the upstream values, got %s", out)
	}
	seedGeminiQuota(env, 0.6)
	out := env.engine.PoolQuotaView(context.Background(), "/v1internal:retrieveUserQuotaSummary", []byte(in))
	if strings.Contains(string(out), "resetTime") || !strings.Contains(string(out), `"remainingFraction":0.6`) {
		t.Fatalf("summary group must reflect the pool, got %s", out)
	}
}

// seedGeminiQuota gives every account a known 5h Gemini bucket with the given fraction left.
func seedGeminiQuota(env *routedEnv, fraction float64) {
	ctx := context.Background()
	accounts, _ := env.repo.List(ctx)
	for _, a := range accounts {
		_ = env.engine.quotaRepo.UpsertBuckets(ctx, []*domain.QuotaBucket{{
			AccountID: a.ID, BucketID: "gemini-5h", DisplayName: "Gemini 5h", Window: "5h",
			RemainingFraction: fraction, RemainingAmount: 100, ResetTime: time.Now().Add(5 * time.Hour),
		}})
	}
	env.engine.bucketMu.Lock()
	env.engine.bucketSnaps = nil // drop snapshots read before the seed
	env.engine.bucketMu.Unlock()
}

func TestE2E_429ContinuesWithAvailableModel(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "claude-opus") {
			return 429, quotaBody // Opus is out on every account
		}
		return 200, ""
	}, standardAccounts(), WithContinueWith([]string{"gemini-4-hydrogen-high"}), WithForcePrimary(false))

	if code := gen(t, env.server.URL, "claude-opus-5-5-high"); code != 200 {
		t.Fatalf("a 429 must not stop the user when another model is available, got %d", code)
	}
	calls := env.upstream.snapshot()
	last := calls[len(calls)-1]
	if !strings.Contains(last.Path, "gemini-4-hydrogen-high") {
		t.Fatalf("expected the request to finish on hydrogen, got %+v", calls)
	}
	for _, c := range calls {
		if strings.Contains(c.Path, "claude-opus") && c.Token == "swarm-1" {
			t.Fatalf("Claude must never be sent to a free account: %+v", calls)
		}
	}
}

func TestE2E_FailoverBudgetStopsEndlessChains(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		time.Sleep(150 * time.Millisecond) // every attempt is slow...
		return 503, capacityBody           // ...and fails
	}, standardAccounts())
	h, _ := NewProxyHandler(env.repo, WithTargetURL(env.upstream.URL), WithFailoverEngine(env.engine), WithFailoverBudget(200*time.Millisecond))
	srv := httptest.NewServer(h)
	defer srv.Close()
	start := time.Now()
	code := gen(t, srv.URL, "gemini-4-hydrogen-high")
	if code != 503 || time.Since(start) > 2*time.Second {
		t.Fatalf("expected a prompt 503 once the budget is spent, got %d after %v", code, time.Since(start))
	}
	if n := len(env.upstream.snapshot()); n > 3 {
		t.Fatalf("budget must cap attempts, got %d upstream calls", n)
	}
}

const verifyBody = `{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"reason":"VALIDATION_REQUIRED"}]}}`

func TestE2E_VerificationRequired403SkipsTheWholeAccount(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if token == "heavy-u" {
			return 403, verifyBody
		}
		return 200, ""
	}, standardAccounts())

	if code := gen(t, env.server.URL, "gemini-4-hydrogen-high"); code != 200 {
		t.Fatalf("the user must not see the verification 403, got %d", code)
	}
	calls := env.upstream.snapshot()
	if len(calls) != 2 || calls[0].Token != "heavy-u" || calls[1].Token != "heavy-1" {
		t.Fatalf("expected u (403) then h1, got %+v", calls)
	}
	// Every model now skips u, including ones it never failed on.
	if code := gen(t, env.server.URL, "gemini-4-neon-high"); code != 200 {
		t.Fatalf("neon: %d", code)
	}
	if code := gen(t, env.server.URL, "claude-sonnet-5-5-medium"); code != 200 {
		t.Fatalf("claude: %d", code)
	}
	for _, c := range env.upstream.snapshot()[2:] {
		if c.Token == "heavy-u" {
			t.Fatalf("account needing verification was used again: %+v", env.upstream.snapshot())
		}
	}
}

func TestE2E_Other403IsForwardedUntouched(t *testing.T) {
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		return 403, `{"error":{"code":403,"message":"forbidden","status":"PERMISSION_DENIED"}}`
	}, standardAccounts())
	if code := gen(t, env.server.URL, "gemini-4-hydrogen-high"); code != 403 {
		t.Fatalf("expected the 403 to pass through, got %d", code)
	}
	if n := len(env.upstream.snapshot()); n != 1 {
		t.Fatalf("a plain 403 must not rotate accounts, got %d calls", n)
	}
}

func TestE2E_PoolWideNotFoundIsReportedAsQuota(t *testing.T) {
	notFound := `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
	env := newRoutedEnv(t, func(token, path string) (int, string) {
		if strings.Contains(path, "claude-opus") {
			return 404, notFound // no account can serve Opus any more
		}
		return 429, quotaBody // and nothing else has quota either
	}, standardAccounts())
	code, body := post(t, env.server.URL, "/v1internal/models/claude-opus-5-5-high:streamGenerateContent?alt=sse",
		`{"model":"claude-opus-5-5-high","contents":[{"parts":[{"text":"hi"}]}]}`)
	if code != 429 || !strings.Contains(body, "RESOURCE_EXHAUSTED") {
		t.Fatalf("expected a 429 RESOURCE_EXHAUSTED when the whole pool is out, got %d %s", code, body)
	}
}

func TestPoolQuotaView_UntrackedOtherAccountReportsAvailable(t *testing.T) {
	env := newRoutedEnv(t, func(string, string) (int, string) { return 200, "" }, standardAccounts())
	ctx := context.Background()
	accounts, _ := env.engine.listAccounts(ctx)
	serving := env.engine.servingAccount(ctx, accounts, "gemini-4-hydrogen-high")
	if serving == nil {
		t.Fatal("some account must be able to serve Hydrogen")
	}
	other := "not-the-serving-account"
	in := `{"models":{"gemini-4-hydrogen-high":{"quotaInfo":{"remainingFraction":0,"resetTime":"2026-12-19T22:35:10Z"}}}}`

	// The 0% came from an account other than the one that would serve the model: report it available.
	out := string(env.engine.PoolQuotaViewFrom(ctx, "/v1internal:fetchAvailableModels", []byte(in), other))
	if strings.Contains(out, "resetTime") || !strings.Contains(out, `"remainingFraction":1`) {
		t.Fatalf("another account serves Hydrogen, so it must show as available, got %s", out)
	}
	// The 0% came from the serving account itself: it really is out, keep the upstream values.
	if out := string(env.engine.PoolQuotaViewFrom(ctx, "/v1internal:fetchAvailableModels", []byte(in), serving.ID)); out != in {
		t.Fatalf("the serving account's own 0%% must be kept, got %s", out)
	}
}
