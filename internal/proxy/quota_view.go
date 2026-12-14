package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
)

// IsQuotaViewPath reports Cloud Code calls whose answer tells the client how much quota is left.
// Clients refuse to send when these say 0%, so with a pool they must describe the pool, not one account.
func IsQuotaViewPath(path string) bool {
	return strings.Contains(path, ":fetchAvailableModels") ||
		strings.Contains(path, ":retrieveUserQuotaSummary") ||
		strings.Contains(path, ":retrieveUserQuota")
}

const maxQuotaViewBody = 8 << 20

// readQuotaViewBody reads a (possibly gzip-encoded) JSON response body. ok=false means "do not rewrite"
// (unknown encoding or oversized); in that case the returned bytes are the raw bytes read so far.
func readQuotaViewBody(resp *http.Response) (raw []byte, decoded []byte, ok bool) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxQuotaViewBody+1))
	if err != nil || len(raw) > maxQuotaViewBody {
		return raw, nil, false
	}
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return raw, raw, true
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return raw, nil, false
		}
		defer zr.Close()
		// Read one byte past the limit: a body that expands beyond it is forwarded untouched.
		dec, err := io.ReadAll(io.LimitReader(zr, maxQuotaViewBody+1))
		if err != nil || len(dec) > maxQuotaViewBody {
			return raw, nil, false
		}
		return raw, dec, true
	}
	return raw, nil, false
}

// poolFraction is what to report for a family/model the pool can serve: the serving account's own
// remaining fraction for that family (window-specific when known). ok is false when the account has no
// matching bucket with quota left; the upstream value is then kept rather than claiming quota is back.
func (f *FailoverEngine) poolFraction(ctx context.Context, a *domain.Account, cat ModelCategory, window string) (fraction float64, ok bool) {
	best := -1.0
	now := time.Now().UTC()
	for _, b := range f.freshBuckets(ctx, a.ID) {
		if b.category != cat {
			continue
		}
		if window != "" && !strings.Contains(b.bucketIDLower+" "+b.displayNameLower, strings.ToLower(window)) {
			continue
		}
		fr := b.remainingFraction
		if b.hasReset(now) {
			fr = 1
		}
		if best < 0 || fr < best {
			best = fr
		}
	}
	if best <= 0 {
		return 0, false
	}
	return best, true
}

// servingAccount returns the account the pool would use for model (nil when none can serve it).
func (f *FailoverEngine) servingAccount(ctx context.Context, accounts []*domain.Account, model string) *domain.Account {
	cat := CategorizeModel(model)
	if cat == CategoryUnknown {
		return nil
	}
	f.mu.RLock()
	key := f.routeKeyLocked(model)
	f.mu.RUnlock()
	strict := ""
	if cat == CategoryClaudeGPT {
		strict = model
	}
	return f.bestEligible(ctx, accounts, cat, "", strict, key)
}

// PoolQuotaView rewrites a quota-bearing response so it reports what the whole pool can serve. Models or
// quota groups that no account can serve keep the upstream values (including their reset time).
// On any parse problem the body is returned unchanged.
func (f *FailoverEngine) PoolQuotaView(ctx context.Context, path string, body []byte) []byte {
	return f.PoolQuotaViewFrom(ctx, path, body, "")
}

// PoolQuotaViewFrom is PoolQuotaView for an answer that came from account fromID. When another account would
// serve a model the answer reports as used up, but that account's quota is not tracked (paid accounts only
// report Claude buckets), the model is reported as available: the 0% describes fromID, not the pool.
func (f *FailoverEngine) PoolQuotaViewFrom(ctx context.Context, path string, body []byte, fromID string) []byte {
	if f == nil || !f.routingEnabled() || len(body) == 0 {
		return body
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body
	}
	accounts, err := f.listAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return body
	}
	changed := false

	// fetchAvailableModels: models.<id>.quotaInfo{remainingFraction,resetTime}
	if models, ok := doc["models"].(map[string]any); ok {
		for id, raw := range models {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			qi, ok := m["quotaInfo"].(map[string]any)
			if !ok {
				continue
			}
			if disabled, _ := m["disabled"].(bool); disabled {
				continue
			}
			acc := f.servingAccount(ctx, accounts, id)
			if acc == nil {
				continue
			}
			cur, _ := qi["remainingFraction"].(float64)
			pf, known := f.poolFraction(ctx, acc, CategorizeModel(id), "")
			if !known && cur <= 0 && fromID != "" && acc.ID != fromID {
				// Another account can serve it; without this the client refuses to send at all, and
				// routing deals with a request that turns out to be over quota.
				pf, known = 1, true
			}
			if known && pf > cur {
				qi["remainingFraction"] = pf
				delete(qi, "resetTime")
				changed = true
			}
		}
	}

	// retrieveUserQuotaSummary / retrieveUserQuota: groups[].{displayName, buckets[].{window, remainingFraction, resetTime}}
	if groups, ok := doc["groups"].([]any); ok {
		for _, graw := range groups {
			g, ok := graw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := g["displayName"].(string)
			cat := CategoryUnknown
			switch ln := strings.ToLower(name); {
			case strings.Contains(ln, "claude") || strings.Contains(ln, "gpt"):
				cat = CategoryClaudeGPT
			case strings.Contains(ln, "gemini"):
				cat = CategoryGemini
			}
			if cat == CategoryUnknown {
				continue
			}
			acc := f.bestEligible(ctx, accounts, cat, "", "", "")
			if acc == nil {
				continue
			}
			buckets, _ := g["buckets"].([]any)
			for _, braw := range buckets {
				b, ok := braw.(map[string]any)
				if !ok {
					continue
				}
				window, _ := b["window"].(string)
				cur, _ := b["remainingFraction"].(float64)
				pf, known := f.poolFraction(ctx, acc, cat, window)
				if !known && cur <= 0 && fromID != "" && acc.ID != fromID {
					pf, known = 1, true // as above: another account serves it, quota untracked
				}
				if known && pf > cur {
					b["remainingFraction"] = pf
					delete(b, "resetTime")
					changed = true
				}
			}
		}
	}

	if !changed {
		return body
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}
