package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/config"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/oauth"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/quota"
)

// FallbackConfigSetter defines an interface for dynamically updating model fallback settings at runtime.
type FallbackConfigSetter interface {
	SetFallbackConfig(primary, secondary string, enabled bool)
}

// APIHandler implements the REST endpoints and SSE real-time streaming for the switcher.
type APIHandler struct {
	accountRepo          domain.AccountRepository
	quotaRepo            domain.QuotaRepository
	metricsService       domain.MetricsService
	broadcaster          domain.EventBroadcaster
	eventRepo            domain.EventRepository
	oauthEngine          oauth.OAuthEngine
	poller               QuotaPoller
	startTime            time.Time
	version              string
	cfgMu                sync.RWMutex
	appConfig            *config.Config
	fallbackConfigSetter FallbackConfigSetter
}

// SetConfig sets the configuration pointer for APIHandler.
func (a *APIHandler) SetConfig(c *config.Config) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	a.appConfig = c
}

// SetFallbackConfigSetter sets the dynamic fallback setter for live proxy updates.
func (a *APIHandler) SetFallbackConfigSetter(s FallbackConfigSetter) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	a.fallbackConfigSetter = s
}

// QuotaPoller defines interface for triggering quota polling passes.
type QuotaPoller interface {
	PollOnce(ctx context.Context) error
}

// SetPoller assigns the quota poller.
func (a *APIHandler) SetPoller(p QuotaPoller) {
	a.poller = p
}

// HandleQuotaRefresh serves POST /api/quota/refresh.
func (a *APIHandler) HandleQuotaRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if a.poller != nil {
		_ = a.poller.PollOnce(r.Context())
	}

	a.listAccounts(w, r)
}

// NewAPIHandler constructs an APIHandler with provided dependencies.
func NewAPIHandler(
	accountRepo domain.AccountRepository,
	quotaRepo domain.QuotaRepository,
	metricsService domain.MetricsService,
	broadcaster domain.EventBroadcaster,
	eventRepo domain.EventRepository,
	oauthEngine oauth.OAuthEngine,
	version string,
) *APIHandler {
	if version == "" {
		version = "1.1.0"
	}
	return &APIHandler{
		accountRepo:    accountRepo,
		quotaRepo:      quotaRepo,
		metricsService: metricsService,
		broadcaster:    broadcaster,
		eventRepo:      eventRepo,
		oauthEngine:    oauthEngine,
		startTime:      time.Now(),
		version:        version,
	}
}

// StatusResponse represents server health and active account info.
type StatusResponse struct {
	Status        string          `json:"status"`
	Version       string          `json:"version"`
	UptimeSeconds int64           `json:"uptime_seconds"`
	ActiveAccount *domain.Account `json:"active_account,omitempty"`
	TotalAccounts int             `json:"total_accounts"`
	Timestamp     time.Time       `json:"timestamp"`
}

// HandleStatus serves GET /api/status.
func (a *APIHandler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	var active *domain.Account
	total := 0

	if a.accountRepo != nil {
		active, _ = a.accountRepo.GetActive(ctx)
		if list, err := a.accountRepo.List(ctx); err == nil {
			total = len(list)
		}
	}

	resp := StatusResponse{
		Status:        "ok",
		Version:       a.version,
		UptimeSeconds: int64(time.Since(a.startTime).Seconds()),
		ActiveAccount: active,
		TotalAccounts: total,
		Timestamp:     time.Now().UTC(),
	}

	writeJSON(w, http.StatusOK, resp)
}

// AccountWithBuckets encapsulates an Account and its associated quota buckets.
type AccountWithBuckets struct {
	*domain.Account
	Buckets []*domain.QuotaBucket `json:"buckets"`
}

// HandleAccounts serves GET /api/accounts and DELETE /api/accounts/{id}.
func (a *APIHandler) HandleAccounts(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/accounts")
	path = strings.Trim(path, "/")

	if path == "" {
		if r.Method == http.MethodGet {
			a.listAccounts(w, r)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	parts := strings.Split(path, "/")
	accountID := parts[0]

	if len(parts) == 2 && parts[1] == "select" {
		if r.Method == http.MethodPost {
			a.selectAccount(w, r, accountID)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			a.getAccount(w, r, accountID)
			return
		case http.MethodDelete:
			a.deleteAccount(w, r, accountID)
			return
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
	}

	http.NotFound(w, r)
}

func (a *APIHandler) listAccounts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if a.accountRepo == nil {
		writeJSON(w, http.StatusOK, []*AccountWithBuckets{})
		return
	}

	accounts, err := a.accountRepo.List(ctx)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "failed to list accounts", err)
		return
	}

	var allBuckets map[string][]*domain.QuotaBucket
	if a.quotaRepo != nil {
		allBuckets, _ = a.quotaRepo.ListAll(ctx)
	}

	result := make([]*AccountWithBuckets, 0, len(accounts))
	for _, acc := range accounts {
		var b []*domain.QuotaBucket
		if allBuckets != nil {
			b = allBuckets[acc.ID]
		}
		if b == nil {
			b = []*domain.QuotaBucket{}
		}
		result = append(result, &AccountWithBuckets{
			Account: acc,
			Buckets: b,
		})
	}

	writeJSON(w, http.StatusOK, result)
}

func (a *APIHandler) getAccount(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	if a.accountRepo == nil {
		http.NotFound(w, r)
		return
	}

	acc, err := a.accountRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrAccountNotFound) {
			http.NotFound(w, r)
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, "failed to get account", err)
		return
	}

	var buckets []*domain.QuotaBucket
	if a.quotaRepo != nil {
		buckets, _ = a.quotaRepo.GetByAccountID(ctx, id)
	}
	if buckets == nil {
		buckets = []*domain.QuotaBucket{}
	}

	writeJSON(w, http.StatusOK, &AccountWithBuckets{
		Account: acc,
		Buckets: buckets,
	})
}

func (a *APIHandler) selectAccount(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	if a.accountRepo == nil {
		writeErrorJSON(w, http.StatusServiceUnavailable, "account repository unavailable", nil)
		return
	}

	acc, err := a.accountRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrAccountNotFound) {
			writeErrorJSON(w, http.StatusNotFound, "account not found", err)
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, "failed to lookup account", err)
		return
	}

	if err := a.accountRepo.SetActive(ctx, id); err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "failed to activate account", err)
		return
	}

	evt := &domain.ProxyEvent{
		Type:      domain.EventTypeAccountSwitched,
		AccountID: id,
		Message:   fmt.Sprintf("Account %s (%s) set as active via dashboard", acc.Email, id),
		Timestamp: time.Now().UTC(),
	}
	if a.broadcaster != nil {
		a.broadcaster.Broadcast(evt)
	}
	if a.eventRepo != nil {
		_ = a.eventRepo.Record(ctx, evt)
	}

	if a.poller != nil {
		go func() {
			_ = a.poller.PollOnce(context.Background())
		}()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"account_id": id,
		"email":      acc.Email,
	})
}

func (a *APIHandler) deleteAccount(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	if a.accountRepo == nil {
		writeErrorJSON(w, http.StatusServiceUnavailable, "account repository unavailable", nil)
		return
	}

	acc, err := a.accountRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrAccountNotFound) {
			writeErrorJSON(w, http.StatusNotFound, "account not found", err)
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, "failed to lookup account", err)
		return
	}

	wasActive := acc.IsActive

	if err := a.accountRepo.Delete(ctx, id); err != nil {
		if errors.Is(err, domain.ErrAccountNotFound) {
			writeErrorJSON(w, http.StatusNotFound, "account not found", err)
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, "failed to delete account", err)
		return
	}

	if a.quotaRepo != nil {
		_ = a.quotaRepo.DeleteByAccountID(ctx, id)
	}

	// If the deleted account was active, auto-promote next available account
	if wasActive {
		if next, nextErr := a.accountRepo.GetNextAvailable(ctx, ""); nextErr == nil && next != nil {
			_ = a.accountRepo.SetActive(ctx, next.ID)
			if a.broadcaster != nil {
				a.broadcaster.Broadcast(&domain.ProxyEvent{
					Type:      domain.EventTypeAccountSwitched,
					AccountID: next.ID,
					Message:   fmt.Sprintf("Account %s automatically promoted to active following deletion of %s", next.Email, acc.Email),
					Timestamp: time.Now().UTC(),
				})
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"account_id": id,
	})
}

// HandleMetrics serves GET /api/metrics.
func (a *APIHandler) HandleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	if a.metricsService == nil {
		writeJSON(w, http.StatusOK, &domain.MetricsDashboardPayload{
			Summary: domain.GlobalDashboardSummary{
				Today:     &domain.AggregatedMetrics{},
				ThisWeek:  &domain.AggregatedMetrics{},
				ThisMonth: &domain.AggregatedMetrics{},
				AllTime:   &domain.AggregatedMetrics{},
			},
			ByAccount: []*domain.AccountMetricsSummary{},
			Timeline:  []*domain.DailyTokenUsage{},
		})
		return
	}

	accountID := r.URL.Query().Get("account_id")
	periodParam := r.URL.Query().Get("period")
	tzParam := r.URL.Query().Get("tz")
	tzOffsetParam := r.URL.Query().Get("tz_offset")
	loc := parseLocation(tzParam, tzOffsetParam)

	if accountID != "" {
		norm := domain.PeriodLifetime
		if periodParam != "" {
			norm = domain.MetricPeriod(strings.ToLower(periodParam))
		}
		summary, err := a.metricsService.GetSummary(ctx, accountID, norm)
		if err != nil {
			writeErrorJSON(w, http.StatusInternalServerError, "failed to get account summary", err)
			return
		}
		writeJSON(w, http.StatusOK, summary)
		return
	}

	payload, err := a.metricsService.GetDashboardPayloadWithLocation(ctx, 14, loc)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "failed to compute metrics dashboard payload", err)
		return
	}

	writeJSON(w, http.StatusOK, payload)
}

// parseLocation resolves a *time.Location from either an IANA timezone name or a numeric minute offset.
func parseLocation(tzParam, tzOffsetParam string) *time.Location {
	if tzParam != "" {
		if loc, err := time.LoadLocation(tzParam); err == nil {
			return loc
		}
	}
	if tzOffsetParam != "" {
		// tz_offset in minutes: -new Date().getTimezoneOffset()
		// e.g. -180 for UTC-3, +540 for UTC+9
		if offsetMinutes, err := strconv.Atoi(tzOffsetParam); err == nil {
			hours := offsetMinutes / 60
			mins := int(math.Abs(float64(offsetMinutes % 60)))
			name := fmt.Sprintf("UTC%+03d:%02d", hours, mins)
			return time.FixedZone(name, offsetMinutes*60)
		}
	}
	return time.UTC
}

// HandleEvents serves GET /api/events as a real-time SSE stream.
func (a *APIHandler) HandleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported by client connection", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()

	// 1. Send recent historical events if event repository is present
	if a.eventRepo != nil {
		recent, err := a.eventRepo.ListRecent(ctx, 30)
		if err == nil && len(recent) > 0 {
			// ListRecent returns newest first; reverse for chronological playback
			for i := len(recent) - 1; i >= 0; i-- {
				evt := recent[i]
				if data, err := json.Marshal(evt); err == nil {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
				}
			}
			flusher.Flush()
		}
	}

	// 2. Stream real-time events via broadcaster
	if a.broadcaster == nil {
		<-ctx.Done()
		return
	}

	eventChan, unsubscribe := a.broadcaster.Subscribe()
	defer unsubscribe()

	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-eventChan:
			if !ok {
				return
			}
			data, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// HandleOAuthStart serves POST/GET /oauth/start.
func (a *APIHandler) HandleOAuthStart(w http.ResponseWriter, r *http.Request) {
	if a.oauthEngine == nil {
		writeErrorJSON(w, http.StatusNotImplemented, "OAuth2 engine not configured", nil)
		return
	}

	urlChan := make(chan string, 1)
	errChan := make(chan error, 1)

	// Non-blocking trigger of loopback flow
	go func() {
		acc, err := a.oauthEngine.StartLoopbackFlow(context.Background(), nil, func(authURL string) {
			select {
			case urlChan <- authURL:
			default:
			}
			if a.broadcaster != nil {
				a.broadcaster.Broadcast(&domain.ProxyEvent{
					Type:      domain.EventType("oauth_started"),
					Message:   fmt.Sprintf("OAuth authorization flow initiated: %s", authURL),
					Timestamp: time.Now().UTC(),
				})
			}
		})
		if err != nil {
			select {
			case errChan <- err:
			default:
			}
			if a.broadcaster != nil {
				a.broadcaster.Broadcast(&domain.ProxyEvent{
					Type:      domain.EventTypeError,
					Message:   fmt.Sprintf("OAuth flow failed: %v", err),
					Timestamp: time.Now().UTC(),
				})
			}
		} else if acc != nil {
			evt := &domain.ProxyEvent{
				Type:      domain.EventTypeAccountSwitched,
				AccountID: acc.ID,
				Message:   fmt.Sprintf("Account %s successfully connected via OAuth", acc.Email),
				Timestamp: time.Now().UTC(),
			}
			if a.broadcaster != nil {
				a.broadcaster.Broadcast(evt)
			}
			if a.eventRepo != nil {
				_ = a.eventRepo.Record(context.Background(), evt)
			}
		}
	}()

	var generatedAuthURL string
	select {
	case generatedAuthURL = <-urlChan:
	case err := <-errChan:
		writeErrorJSON(w, http.StatusInternalServerError, "Failed to initiate OAuth authorization", err)
		return
	case <-time.After(2 * time.Second):
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "started",
		"message":  "OAuth loopback flow initiated in browser",
		"auth_url": generatedAuthURL,
	})
}

func writeJSON(w http.ResponseWriter, statusCode int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(data)
}

func writeErrorJSON(w http.ResponseWriter, statusCode int, message string, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    statusCode,
			"message": message,
			"detail":  detail,
		},
	})
}

// PeerSyncSummary exposes non-secret peer_sync metadata in GET/POST /api/config.
type PeerSyncSummary struct {
	Listen       string   `json:"listen"`
	Peers        []string `json:"peers"`
	PullInterval string   `json:"pull_interval,omitempty"`
}

// ConfigResponse represents the response payload for GET /api/config.
type ConfigResponse struct {
	ModelPrimary             string                `json:"model_primary"`
	ModelSecondary           string                `json:"model_secondary"`
	FallbackSecondaryEnabled bool                  `json:"fallback_secondary_enabled"`
	FallbackRules            []config.FallbackRule `json:"fallback_rules,omitempty"`
	AccountPriority          []string              `json:"account_priority,omitempty"`
	ContinueWith             []string              `json:"continue_with,omitempty"`
	ForcePrimary             *bool                 `json:"force_primary,omitempty"`
	PeerSync                 *PeerSyncSummary      `json:"peer_sync,omitempty"`
}

// ConfigUpdateRequest represents the payload for POST /api/config.
type ConfigUpdateRequest struct {
	ModelPrimary             *string                `json:"model_primary,omitempty"`
	ModelSecondary           *string                `json:"model_secondary,omitempty"`
	FallbackSecondaryEnabled *bool                  `json:"fallback_secondary_enabled,omitempty"`
	FallbackRules            *[]config.FallbackRule `json:"fallback_rules,omitempty"`
	AccountPriority          *[]string              `json:"account_priority,omitempty"`
	ContinueWith             *[]string              `json:"continue_with,omitempty"`
	ForcePrimary             *bool                  `json:"force_primary,omitempty"`
}

func buildConfigResponse(cfg *config.Config) ConfigResponse {
	resp := ConfigResponse{
		ModelPrimary:             cfg.ModelPrimary,
		ModelSecondary:           cfg.ModelSecondary,
		FallbackSecondaryEnabled: cfg.FallbackSecondaryEnabled,
		FallbackRules:            cfg.FallbackRules,
		AccountPriority:          cfg.AccountPriority,
		ContinueWith:             cfg.ContinueWith,
		ForcePrimary:             cfg.ForcePrimary,
	}
	if cfg.PeerSync != nil {
		resp.PeerSync = &PeerSyncSummary{
			Listen:       cfg.PeerSync.Listen,
			Peers:        cfg.PeerSync.Peers,
			PullInterval: cfg.PeerSync.PullInterval,
		}
	}
	return resp
}

// HandleConfig serves GET and POST /api/config.
func (a *APIHandler) HandleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.getConfig(w, r)
	case http.MethodPost, http.MethodPut:
		a.updateConfig(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *APIHandler) getConfig(w http.ResponseWriter, _ *http.Request) {
	var cfgSnapshot *config.Config
	if _, statErr := os.Stat(config.ConfigFilePath()); statErr == nil {
		if diskCfg, err := config.LoadDiskConfig(); err == nil && diskCfg != nil {
			cfgSnapshot = diskCfg
		}
	}

	a.cfgMu.RLock()
	if cfgSnapshot == nil && a.appConfig != nil {
		cfgSnapshot = a.appConfig
	}
	if cfgSnapshot == nil {
		if diskCfg, err := config.Load(); err == nil && diskCfg != nil {
			cfgSnapshot = diskCfg
		} else {
			cfgSnapshot = config.DefaultConfig()
		}
	} else if a.appConfig != nil {
		if cfgSnapshot.ModelPrimary == "" {
			cfgSnapshot.ModelPrimary = a.appConfig.ModelPrimary
		}
		if cfgSnapshot.ModelSecondary == "" {
			cfgSnapshot.ModelSecondary = a.appConfig.ModelSecondary
		}
	}
	resp := buildConfigResponse(cfgSnapshot)
	a.cfgMu.RUnlock()

	writeJSON(w, http.StatusOK, resp)
}

func (a *APIHandler) updateConfig(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	var req ConfigUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid request body", err)
		return
	}

	a.cfgMu.Lock()
	// Always start from the config as it is on disk right now, so saving from the dashboard never wipes
	// edits made to config.json (rules, priority, peer sync...) after this process started.
	// Without a config.json the running settings (flags, environment) are the truth: LoadDiskConfig would
	// return bare defaults and drop them.
	var base *config.Config
	_, statErr := os.Stat(config.ConfigFilePath())
	if disk, err := config.LoadDiskConfig(); statErr == nil && err == nil && disk != nil {
		base = disk
	} else if a.appConfig != nil {
		base = a.appConfig
	} else {
		base = config.DefaultConfig()
	}
	// Edit a copy: the running config only changes once the update is valid and saved. (Fields set below are
	// replaced wholesale, never modified in place, so a shallow copy is enough.)
	working := *base
	currentCfg := &working

	if req.ModelPrimary != nil {
		if trimmed := strings.TrimSpace(*req.ModelPrimary); trimmed != "" {
			currentCfg.ModelPrimary = trimmed
		}
	}
	if req.ModelSecondary != nil {
		if trimmed := strings.TrimSpace(*req.ModelSecondary); trimmed != "" {
			currentCfg.ModelSecondary = trimmed
		}
	}
	if req.FallbackSecondaryEnabled != nil {
		currentCfg.FallbackSecondaryEnabled = *req.FallbackSecondaryEnabled
	}
	if req.FallbackRules != nil {
		currentCfg.FallbackRules = *req.FallbackRules
	}
	if req.AccountPriority != nil {
		currentCfg.AccountPriority = *req.AccountPriority
	}
	if req.ContinueWith != nil {
		currentCfg.ContinueWith = *req.ContinueWith
	}
	if req.ForcePrimary != nil {
		val := *req.ForcePrimary
		currentCfg.ForcePrimary = &val
	}

	if err := currentCfg.Validate(); err != nil {
		a.cfgMu.Unlock()
		writeErrorJSON(w, http.StatusBadRequest, "invalid configuration", err)
		return
	}

	// Preserve existing non-model fields from disk config
	if diskCfg, err := config.Load(); err == nil && diskCfg != nil {
		if currentCfg.AntigravityBin == "" && diskCfg.AntigravityBin != "" {
			currentCfg.AntigravityBin = diskCfg.AntigravityBin
		}
		if currentCfg.DBPath == "" && diskCfg.DBPath != "" {
			currentCfg.DBPath = diskCfg.DBPath
		}
		if currentCfg.UpstreamURL == "" && diskCfg.UpstreamURL != "" {
			currentCfg.UpstreamURL = diskCfg.UpstreamURL
		}
		if currentCfg.QuotaInterval == "" && diskCfg.QuotaInterval != "" {
			currentCfg.QuotaInterval = diskCfg.QuotaInterval
		}
	}

	if err := config.Save(currentCfg); err != nil {
		a.cfgMu.Unlock()
		writeErrorJSON(w, http.StatusInternalServerError, "could not save configuration", err)
		return
	}
	a.appConfig = currentCfg

	if a.fallbackConfigSetter != nil {
		a.fallbackConfigSetter.SetFallbackConfig(
			currentCfg.ModelPrimary,
			currentCfg.ModelSecondary,
			currentCfg.FallbackSecondaryEnabled,
		)
		if ruleSetter, ok := a.fallbackConfigSetter.(interface{ SetFallbackRules([]config.FallbackRule) }); ok && req.FallbackRules != nil {
			ruleSetter.SetFallbackRules(currentCfg.FallbackRules)
		}
		if routing, ok := a.fallbackConfigSetter.(interface {
			SetRouting(accountPriority, continueWith []string, forcePrimary bool)
		}); ok && (req.AccountPriority != nil || req.ContinueWith != nil || req.ForcePrimary != nil) {
			routing.SetRouting(currentCfg.AccountPriority, currentCfg.ContinueWith, currentCfg.ForcePrimaryEnabled())
		}
	}

	resp := buildConfigResponse(currentCfg)
	broadcaster := a.broadcaster
	a.cfgMu.Unlock()

	if broadcaster != nil {
		broadcaster.Broadcast(&domain.ProxyEvent{
			Type:    domain.EventTypeModelFallback,
			Message: fmt.Sprintf("Model fallback updated: Primary=%s, Secondary=%s, Enabled=%t", resp.ModelPrimary, resp.ModelSecondary, resp.FallbackSecondaryEnabled),
			Details: map[string]any{
				"model_primary":              resp.ModelPrimary,
				"model_secondary":            resp.ModelSecondary,
				"fallback_secondary_enabled": resp.FallbackSecondaryEnabled,
			},
			Timestamp: time.Now().UTC(),
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

// ModelsResponse models the JSON payload for GET /api/models.
type ModelsResponse struct {
	Models []*domain.ModelInfo `json:"models"`
	Source string              `json:"source"`
}

// HandleModels serves GET /api/models.
func (a *APIHandler) HandleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	models, source := a.discoverModels(ctx)

	writeJSON(w, http.StatusOK, ModelsResponse{
		Models: models,
		Source: source,
	})
}

func (a *APIHandler) discoverModels(ctx context.Context) ([]*domain.ModelInfo, string) {
	// 1. Try querying running language_server on localhost
	if lsModels, err := quota.QueryAvailableModels(ctx); err == nil && len(lsModels) > 0 {
		return a.ensureConfiguredModelsPresent(lsModels), "language_server"
	}

	// 2. Try querying Cloud Code PA directly if active account token exists
	if a.accountRepo != nil {
		if activeAcc, err := a.accountRepo.GetActive(ctx); err == nil && activeAcc != nil && activeAcc.AccessToken != "" {
			if ccModels, err := quota.FetchAvailableModelsFromCloudCode(ctx, activeAcc.AccessToken); err == nil && len(ccModels) > 0 {
				return a.ensureConfiguredModelsPresent(ccModels), "cloud_code_pa"
			}
		}
	}

	// 3. Fallback to comprehensive Antigravity model catalog
	return a.ensureConfiguredModelsPresent(quota.DefaultModelCatalog()), "catalog"
}

func (a *APIHandler) ensureConfiguredModelsPresent(models []*domain.ModelInfo) []*domain.ModelInfo {
	seen := make(map[string]bool, len(models))
	for _, m := range models {
		if m != nil {
			seen[m.ID] = true
		}
	}

	a.cfgMu.RLock()
	var primary, secondary string
	if a.appConfig != nil {
		primary = a.appConfig.ModelPrimary
		secondary = a.appConfig.ModelSecondary
	}
	a.cfgMu.RUnlock()

	if primary != "" && !seen[primary] {
		models = append(models, &domain.ModelInfo{
			ID:          primary,
			DisplayName: primary,
			Category:    "gemini",
			Recommended: true,
		})
		seen[primary] = true
	}
	if secondary != "" && !seen[secondary] {
		models = append(models, &domain.ModelInfo{
			ID:          secondary,
			DisplayName: secondary,
			Category:    "gemini",
			Recommended: true,
		})
	}

	return models
}
