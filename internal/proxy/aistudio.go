package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultAIStudioBaseURL is the public Gemini API (AI Studio keys).
const DefaultAIStudioBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// DefaultAIStudioModels are the Antigravity model families AI Studio may serve when the pool cannot.
var DefaultAIStudioModels = []string{"gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen"}

// AIStudioKey is one Gemini API key. Name is a label for logs; Key is never logged.
type AIStudioKey struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// AIStudio serves Cloud Code (v1internal) generation requests through Gemini API keys. It is used as one more
// "account" for Gemini models once every pool account is out: same model first, before any downgrade.
type AIStudio struct {
	baseURL string
	keys    []AIStudioKey
	models  map[string]bool
	client  *http.Client

	mu      sync.Mutex
	blocked map[string]time.Time // "<key#>|<model>" or "<key#>|*" -> blocked until
	next    int                  // round-robin start, spreads load over the keys

	// maxWait is how long one request may wait for a rate-limited key to free up when every key is
	// briefly blocked (per-minute limits), instead of failing the request at once.
	maxWait time.Duration
}

// aiStudioMaxWait is the default AIStudio.maxWait.
const aiStudioMaxWait = 45 * time.Second

// NewAIStudio returns nil when there are no usable keys.
func NewAIStudio(keys []AIStudioKey, models []string, baseURL string, client *http.Client) *AIStudio {
	var usable []AIStudioKey
	seen := map[string]bool{}
	for _, k := range keys {
		k.Key = strings.TrimSpace(k.Key)
		if k.Key == "" || seen[k.Key] {
			continue
		}
		seen[k.Key] = true
		if k.Name == "" {
			sum := sha256.Sum256([]byte(k.Key))
			k.Name = "key-" + hex.EncodeToString(sum[:4])
		}
		usable = append(usable, k)
	}
	if len(usable) == 0 {
		return nil
	}
	if len(models) == 0 {
		models = DefaultAIStudioModels
	}
	allowed := map[string]bool{}
	for _, m := range models {
		if m = strings.ToLower(NormalizeModelName(strings.TrimSpace(m))); m != "" {
			allowed[m] = true
		}
	}
	if baseURL == "" {
		baseURL = DefaultAIStudioBaseURL
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	return &AIStudio{baseURL: strings.TrimRight(baseURL, "/"), keys: usable, models: allowed, client: client, blocked: map[string]time.Time{}, maxWait: aiStudioMaxWait}
}

var thinkingSuffix = regexp.MustCompile(`-(minimal|low|medium|high|xhigh|max)$`)

// aiStudioModel maps an Antigravity model ID ("gemini-4-carbon-high") to the AI Studio model ("gemini-4-carbon")
// and its thinking level ("high"). ok is false for models AI Studio is not configured to serve.
func (a *AIStudio) aiStudioModel(model string) (base, level string, ok bool) {
	if a == nil {
		return "", "", false
	}
	m := strings.ToLower(NormalizeModelName(model))
	base = m
	if sm := thinkingSuffix.FindStringSubmatch(m); sm != nil {
		base, level = strings.TrimSuffix(m, sm[0]), sm[1]
	}
	base = strings.TrimSuffix(base, "-tiered") // e.g. gemini-4-hydrogen-tiered-high is gemini-4-hydrogen on AI Studio
	switch level {
	case "xhigh", "max":
		level = "high"
	case "minimal":
		level = "low"
	}
	return base, level, a.models[base]
}

// Supports reports whether AI Studio may serve model.
func (a *AIStudio) Supports(model string) bool {
	_, _, ok := a.aiStudioModel(model)
	return ok
}

func (a *AIStudio) isBlocked(i int, base string, now time.Time) bool {
	for _, k := range []string{fmt.Sprintf("%d|%s", i, base), fmt.Sprintf("%d|*", i)} {
		if until, ok := a.blocked[k]; ok {
			if now.Before(until) {
				return true
			}
			delete(a.blocked, k)
		}
	}
	return false
}

func (a *AIStudio) block(i int, base string, d time.Duration) {
	a.mu.Lock()
	a.blocked[fmt.Sprintf("%d|%s", i, base)] = time.Now().Add(d)
	a.mu.Unlock()
}

// soonestFree returns how long until the first key blocked for base frees up, when every usable key is blocked
// for base. It returns 0 when no key is blocked for base, or when some usable key is not blocked at all.
func (a *AIStudio) soonestFree(base string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	var best time.Duration
	for i := range a.keys {
		if until, ok := a.blocked[fmt.Sprintf("%d|*", i)]; ok && now.Before(until) {
			continue
		}
		until, ok := a.blocked[fmt.Sprintf("%d|%s", i, base)]
		if !ok || !now.Before(until) {
			// A usable key just failed for another reason (server error, broken stream): waiting would
			// only delay the next fallback.
			return 0
		}
		if d := until.Sub(now); best == 0 || d < best {
			best = d
		}
	}
	return best
}

// candidates returns the key indexes that are not blocked for base, starting at the round-robin cursor.
func (a *AIStudio) candidates(base string) []int {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	n := len(a.keys)
	start := a.next % n
	a.next++
	var out []int
	for j := 0; j < n; j++ {
		i := (start + j) % n
		if !a.isBlocked(i, base, now) {
			out = append(out, i)
		}
	}
	return out
}

// AIStudioAccountID is the account id AI Studio usage is recorded under in token metrics.
const AIStudioAccountID = "aistudio"

// AIStudioRelay carries an answer (already in Cloud Code shape) to the client. Stream writes an SSE stream to w;
// Unary is told about a complete non-streamed answer after it was written. Nil fields fall back to a plain copy.
type AIStudioRelay struct {
	Stream func(w http.ResponseWriter, stream io.Reader)
	Unary  func(body []byte)
}

// Serve sends the request to AI Studio, trying every usable key. served is true once a 2xx answer was written to
// w; keyName names the key that served it. A non-quota client error (bad request) stops the attempt with err.
func (a *AIStudio) Serve(ctx context.Context, w http.ResponseWriter, path string, body []byte, model string, relay AIStudioRelay) (served bool, keyName string, err error) {
	base, level, ok := a.aiStudioModel(model)
	if !ok {
		return false, "", nil
	}
	payload, err := buildAIStudioRequest(body, base, level)
	if err != nil {
		return false, "", err
	}
	stream := strings.Contains(path, "streamGenerateContent")
	method := "generateContent"
	if stream {
		method = "streamGenerateContent?alt=sse"
	}
	url := a.baseURL + "/models/" + base + ":" + method

	// The wait budget starts once every key has been tried: trying 20 keys one after another can itself take
	// most of a minute, and must not use up the time a briefly rate-limited key needs to free up.
	var deadline time.Time
	for waited := false; ; waited = true {
		var st aiStudioAttempt
		served, keyName, err = a.serveKeys(ctx, w, url, payload, stream, base, relay, &st)
		if served || err != nil {
			return served, keyName, err
		}
		wait := a.soonestFree(base)
		if deadline.IsZero() {
			deadline = time.Now().Add(a.maxWait)
		}
		if wait <= 0 || time.Until(deadline) < wait {
			log.Printf("aistudio %s: no key could serve (tried=%d rate-limited=%d unavailable=%d); next key free in %s",
				base, st.tried, st.limited, st.unavailable, wait.Round(time.Second))
			return false, "", nil
		}
		if !waited {
			log.Printf("aistudio %s: every key is rate-limited; waiting %s for the next one", base, wait.Round(time.Second))
		}
		// Re-check every second: another request may free a key, or a block may be shortened.
		t := time.NewTimer(min(wait, time.Second))
		select {
		case <-ctx.Done():
			t.Stop()
			return false, "", ctx.Err()
		case <-t.C:
		}
	}
}

// aiStudioAttempt counts what happened to the keys tried by one serveKeys pass.
type aiStudioAttempt struct{ tried, limited, unavailable int }

// serveKeys tries every key not blocked for base once.
func (a *AIStudio) serveKeys(ctx context.Context, w http.ResponseWriter, url string, payload []byte, stream bool, base string, relay AIStudioRelay, st *aiStudioAttempt) (served bool, keyName string, err error) {
	for _, i := range a.candidates(base) {
		st.tried++
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
		key := a.keys[i]
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if rErr != nil {
			return false, "", rErr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", key.Key)
		start := time.Now()
		resp, dErr := a.client.Do(req)
		if dErr != nil {
			log.Printf("aistudio %s key=%s error: %v", base, key.Name, dErr)
			st.unavailable++
			continue
		}
		if resp.StatusCode/100 == 2 {
			if !stream {
				// Read the whole answer before replying: a cut-off body must not reach the client as a 200.
				b, rdErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if rdErr != nil || !json.Valid(b) {
					log.Printf("aistudio %s key=%s incomplete answer: %v", base, key.Name, rdErr)
					continue
				}
				writeAIStudioUnary(w, b, relay)
			} else {
				// Nothing has been sent yet: make sure the stream really starts before answering 200, so a
				// stream that ends or breaks at once still falls through to the next key or model.
				body, ok := firstSSEEvent(resp.Body)
				if !ok {
					_ = resp.Body.Close()
					log.Printf("aistudio %s key=%s stream ended before its first event", base, key.Name)
					st.unavailable++
					continue
				}
				writeAIStudioStream(w, body, relay)
				_ = resp.Body.Close()
			}
			log.Printf("aistudio %s served by key=%s dur=%s", base, key.Name, time.Since(start).Round(time.Millisecond))
			return true, key.Name, nil
		}
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			st.limited++
			a.block(i, base, aiStudioRetryDelay(errBody))
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusForbidden:
			a.block(i, "*", 6*time.Hour)
			log.Printf("aistudio key=%s unusable (%d): %s", key.Name, resp.StatusCode, upstreamErrorMessage(errBody))
		case resp.StatusCode == http.StatusBadRequest && aiStudioKeyInvalid(errBody):
			// Google answers an invalid key with 400 INVALID_ARGUMENT / API_KEY_INVALID: the key is at fault,
			// not the request, so park it and try the next one.
			a.block(i, "*", 6*time.Hour)
			log.Printf("aistudio key=%s invalid: %s", key.Name, upstreamErrorMessage(errBody))
		case resp.StatusCode >= 500:
			st.unavailable++
			log.Printf("aistudio %s key=%s %d: %s", base, key.Name, resp.StatusCode, upstreamErrorMessage(errBody))
		default:
			// The request itself was rejected: another key would reject it too.
			log.Printf("aistudio %s rejected the request (%d): %s", base, resp.StatusCode, upstreamErrorMessage(errBody))
			return false, "", fmt.Errorf("aistudio %d", resp.StatusCode)
		}
	}
	return false, "", nil
}

// aiStudioRetryDelay reads google.rpc.RetryInfo from a 429 body (e.g. "47515s"); default one minute.
func aiStudioRetryDelay(body []byte) time.Duration {
	var e struct {
		Error struct {
			Details []struct {
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	d := time.Minute
	if json.Unmarshal(body, &e) == nil {
		for _, det := range e.Error.Details {
			if s := strings.TrimSuffix(det.RetryDelay, "s"); s != "" {
				if secs, err := strconv.ParseFloat(s, 64); err == nil {
					d = time.Duration(secs * float64(time.Second))
				}
			}
		}
	}
	if d < 30*time.Second {
		d = 30 * time.Second
	}
	if d > 26*time.Hour {
		d = 26 * time.Hour
	}
	return d
}

var (
	aiStudioRequestFields = []string{"contents", "systemInstruction", "tools", "toolConfig", "safetySettings", "generationConfig"}
	aiStudioGenFields     = map[string]bool{
		"stopSequences": true, "responseMimeType": true, "responseSchema": true, "responseJsonSchema": true,
		"candidateCount": true, "maxOutputTokens": true, "temperature": true, "topP": true, "topK": true, "seed": true,
		"presencePenalty": true, "frequencyPenalty": true, "responseLogprobs": true, "logprobs": true,
		"mediaResolution": true, "responseModalities": true,
	}
)

// aiStudioMaxOutput is the output token limit AI Studio reports for each model.
func aiStudioMaxOutput(base string) int {
	if strings.Contains(base, "carbon") {
		return 32768
	}
	return 65536
}

// buildAIStudioRequest turns a Cloud Code body ({model, project, request:{...}}) into a public Gemini API body:
// only fields the public API accepts, thinking set from the model suffix, and thought signatures from other
// backends removed (they would be rejected as corrupted).
func buildAIStudioRequest(body []byte, base, level string) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	src, ok := ResolveRequestMap(doc)
	if !ok {
		return nil, fmt.Errorf("aistudio: no request in body")
	}
	out := map[string]any{}
	for _, f := range aiStudioRequestFields {
		if v, ok := src[f]; ok {
			out[f] = v
		}
	}
	gen := map[string]any{}
	if g, ok := src["generationConfig"].(map[string]any); ok {
		for k, v := range g {
			if aiStudioGenFields[k] {
				gen[k] = v
			}
		}
	}
	if mx, ok := toFloat64(gen["maxOutputTokens"]); !ok || int(mx) > aiStudioMaxOutput(base) {
		gen["maxOutputTokens"] = aiStudioMaxOutput(base)
	}
	thinking := map[string]any{"includeThoughts": true}
	if level != "" {
		thinking["thinkingLevel"] = level
	}
	gen["thinkingConfig"] = thinking
	out["generationConfig"] = gen

	MutateParts(out, func(role string, part map[string]any) (bool, bool) {
		if isThought, _ := part["thought"].(bool); isThought {
			return false, true
		}
		delete(part, "thought_signature")
		if _, hasFunc := part["functionCall"]; hasFunc {
			part["thoughtSignature"] = "skip_thought_signature_validator"
			return true, true
		}
		delete(part, "thoughtSignature")
		return true, true
	})
	return json.Marshal(out)
}

// aiStudioKeyInvalid reports whether a 400 body says the API key itself is bad.
func aiStudioKeyInvalid(body []byte) bool {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return false
	}
	for _, d := range e.Error.Details {
		if d.Reason == "API_KEY_INVALID" {
			return true
		}
	}
	return strings.Contains(e.Error.Message, "API key not valid")
}

// writeAIStudioUnary writes a complete non-streamed answer in Cloud Code shape ({"response": ...}).
func writeAIStudioUnary(w http.ResponseWriter, body []byte, relay AIStudioRelay) {
	wrapped := wrapResponseJSON(body)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(wrapped)
	if relay.Unary != nil {
		relay.Unary(wrapped)
	}
}

// writeAIStudioStream relays a streamed answer in Cloud Code shape: every SSE payload is wrapped as
// {"response": ...}, the envelope v1internal uses.
// aiStudioFirstEventMax bounds how much of a stream is buffered while waiting for its first event.
const aiStudioFirstEventMax = 4 << 20

// firstSSEEvent reads src up to and including its first data line. It returns a reader that replays what was
// read followed by the rest of src, or ok=false when src ends or fails before any data line.
func firstSSEEvent(src io.Reader) (io.Reader, bool) {
	br := bufio.NewReaderSize(src, 64*1024)
	var seen []byte
	for len(seen) < aiStudioFirstEventMax {
		line, err := br.ReadBytes('\n')
		seen = append(seen, line...)
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("data:")) {
			return io.MultiReader(bytes.NewReader(seen), br), true
		}
		if err != nil {
			return nil, false
		}
	}
	return nil, false
}

func writeAIStudioStream(w http.ResponseWriter, body io.Reader, relay AIStudioRelay) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	pr, pw := io.Pipe()
	go func() { _ = pw.CloseWithError(wrapSSE(pw, body)) }()
	if relay.Stream != nil {
		relay.Stream(w, pr)
	} else {
		_, _ = io.Copy(flushWriter{w}, pr)
	}
	// Unblock the converter if the relay stopped early (client gone).
	_ = pr.Close()
}

// wrapSSE copies an SSE stream, wrapping each data payload as {"response": ...}.
func wrapSSE(dst io.Writer, src io.Reader) error {
	reader := bufio.NewReaderSize(src, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimRight(line, "\r\n")
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
				// Keep the line's own ending: AI Studio uses CRLF, and mixing "\n" with the CRLF blank line
				// that follows ("\n\r\n") stops clients from finding event boundaries.
				eol := line[len(trimmed):]
				line = append(append([]byte("data: "), wrapResponseJSON(payload)...), eol...)
			}
			if _, wErr := dst.Write(line); wErr != nil {
				return wErr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

func wrapResponseJSON(payload []byte) []byte {
	if len(bytes.TrimSpace(payload)) == 0 || !json.Valid(payload) {
		return payload
	}
	return append(append([]byte(`{"response":`), payload...), '}')
}

// LoadAIStudioKeys reads a JSON list of {"name","key"} objects.
func LoadAIStudioKeys(path string) ([]AIStudioKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var keys []AIStudioKey
	if err := json.Unmarshal(b, &keys); err != nil {
		return nil, fmt.Errorf("aistudio keys file: %w", err)
	}
	return keys, nil
}

// AIStudioFromConfig builds the AI Studio backend from config; nil when disabled or without usable keys.
func AIStudioFromConfig(enabled bool, keysFile string, models []string, baseURL string) *AIStudio {
	if !enabled || keysFile == "" {
		return nil
	}
	if strings.HasPrefix(keysFile, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			keysFile = home + keysFile[1:]
		}
	}
	keys, err := LoadAIStudioKeys(keysFile)
	if err != nil {
		log.Printf("aistudio disabled: %v", err)
		return nil
	}
	a := NewAIStudio(keys, models, baseURL, nil)
	if a == nil {
		log.Printf("aistudio disabled: no usable keys in %s", keysFile)
		return nil
	}
	names := make([]string, 0, len(a.models))
	for m := range a.models {
		names = append(names, m)
	}
	sort.Strings(names)
	log.Printf("aistudio enabled: %d keys for %s", len(a.keys), strings.Join(names, ", "))
	return a
}
