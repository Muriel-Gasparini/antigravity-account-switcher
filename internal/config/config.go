package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultPort                     = 8080
	DefaultUpstreamURL              = "https://daily-cloudcode-pa.googleapis.com"
	DefaultInterval                 = "5m"
	ConfigFileName                  = "config.json"
	DefaultDBFileName               = "accounts.db"
	DefaultModelPrimary             = "gemini-2.5-pro"
	DefaultModelSecondary           = "claude-3-5-sonnet"
	DefaultFallbackSecondaryEnabled = false
)

// Config holds persistent user configuration.
type Config struct {
	Port                     int    `json:"port"`
	DBPath                   string `json:"db_path"`
	AntigravityBin           string `json:"antigravity_bin"`
	UpstreamURL              string `json:"upstream_url"`
	QuotaInterval            string `json:"quota_interval"`
	OpenBrowser              bool   `json:"open_browser"`
	ModelPrimary             string `json:"model_primary"`
	ModelSecondary           string `json:"model_secondary"`
	FallbackSecondaryEnabled bool   `json:"fallback_secondary_enabled"`
	ClientID                 string `json:"client_id,omitempty"`
	ClientSecret             string `json:"client_secret,omitempty"`

	// FallbackRules maps a requested model family to the model it should fall back to when its
	// quota is exhausted, e.g. {"match": "hydrogen", "target": "claude-sonnet-5-5-medium"}.
	// Rules are evaluated in order; "match" is a case-insensitive substring of the requested model ID.
	FallbackRules []FallbackRule `json:"fallback_rules,omitempty"`
	// ContinueWith is the last-resort model list: when a request's model (and its fallback chain) cannot be
	// served by any account, continue with the first of these models that some account can serve.
	// It is part of priority routing, so it only applies once AccountPriority or FallbackRules is set.
	ContinueWith []string `json:"continue_with,omitempty"`
	// AccountPriority lists e-mails in the order accounts should be preferred. Unlisted accounts follow,
	// least recently used first. Preferred accounts are returned to as soon as they have capacity again.
	AccountPriority []string `json:"account_priority,omitempty"`
	// PeerSync shares account exhaustion knowledge with switcher instances on other machines.
	PeerSync *PeerSyncConfig `json:"peer_sync,omitempty"`
	// ExternalProxy makes `launch` attach Antigravity to an already running pool service
	// (e.g. "http://127.0.0.1:1831") so the IDE and other clients share one pool and one routing state.
	ExternalProxy string `json:"external_proxy,omitempty"`
	// ForcePrimary rewrites every request to model_primary before dispatch (legacy behaviour).
	// nil means enabled. Set to false to honour the model chosen in the Antigravity UI.
	ForcePrimary *bool `json:"force_primary,omitempty"`
	// AIStudio serves Gemini models through Gemini API keys when no pool account can.
	AIStudio *AIStudioConfig `json:"aistudio,omitempty"`
}

// AIStudioConfig configures the AI Studio (Gemini API key) backend.
type AIStudioConfig struct {
	Enabled  bool     `json:"enabled"`
	KeysFile string   `json:"keys_file"`          // JSON list of {"name","key"}; keep it 0600
	Models   []string `json:"models,omitempty"`   // AI Studio model IDs it may serve; default carbon, neon, hydrogen
	BaseURL  string   `json:"base_url,omitempty"` // default https://generativelanguage.googleapis.com/v1beta
}

// PeerSyncConfig configures cross-machine sharing of exhaustion marks.
type PeerSyncConfig struct {
	Listen       string   `json:"listen"`                  // e.g. "192.0.2.10:1839" (private network address)
	Token        string   `json:"token"`                   // shared secret, identical on all peers (>= 16 chars)
	Peers        []string `json:"peers"`                   // e.g. ["http://192.0.2.20:1839"]
	PullInterval string   `json:"pull_interval,omitempty"` // default "30s"
}

// FallbackRule is a per-model-family fallback mapping.
type FallbackRule struct {
	Match  string   `json:"match"`
	Target string   `json:"target"`
	Then   []string `json:"then,omitempty"` // further fallbacks, tried in order when Target is unavailable too
	// PaidOnly routes the matched model only to paid accounts (accounts whose model list has Claude enabled).
	// Free accounts are never tried for it; they can still serve fallback targets.
	PaidOnly bool `json:"paid_only,omitempty"`
}

// ForcePrimaryEnabled reports whether requests are rewritten to model_primary (default true).
func (c *Config) ForcePrimaryEnabled() bool {
	return c.ForcePrimary == nil || *c.ForcePrimary
}

// ConfigDir returns the default configuration directory (~/.config/antigravity-account-switcher).
func ConfigDir() string {
	if custom := os.Getenv("ANTIGRAVITY_CONFIG_DIR"); custom != "" {
		return custom
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".antigravity-account-switcher"
	}
	return filepath.Join(home, ".config", "antigravity-account-switcher")
}

// ConfigFilePath returns the absolute path to the configuration file.
func ConfigFilePath() string {
	return filepath.Join(ConfigDir(), ConfigFileName)
}

// DefaultDBPath returns the default SQLite database path.
func DefaultDBPath() string {
	if env := os.Getenv("ANTIGRAVITY_DB_PATH"); env != "" {
		return env
	}
	return filepath.Join(ConfigDir(), DefaultDBFileName)
}

// DefaultConfig returns an initialized Config struct with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Port:                     DefaultPort,
		DBPath:                   DefaultDBPath(),
		AntigravityBin:           "",
		UpstreamURL:              DefaultUpstreamURL,
		QuotaInterval:            DefaultInterval,
		OpenBrowser:              false,
		ModelPrimary:             DefaultModelPrimary,
		ModelSecondary:           DefaultModelSecondary,
		FallbackSecondaryEnabled: DefaultFallbackSecondaryEnabled,
	}
}

// LoadDiskConfig reads the configuration strictly from disk without applying environment variable overrides.
func LoadDiskConfig() (*Config, error) {
	cfg := DefaultConfig()
	path := ConfigFilePath()

	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to read config file at %s: %w", path, err)
	}

	if err == nil {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("failed to parse config JSON at %s: %w", path, err)
		}
	}

	// Defensive defaults if unmarshaled JSON contained explicit empty strings
	if cfg.ModelPrimary == "" {
		cfg.ModelPrimary = DefaultModelPrimary
	}
	if cfg.ModelSecondary == "" {
		cfg.ModelSecondary = DefaultModelSecondary
	}

	return cfg, nil
}

// Load reads the configuration from disk, applying environment variable overrides.
func Load() (*Config, error) {
	cfg, err := LoadDiskConfig()
	if err != nil {
		return nil, err
	}

	// Environment variable overrides
	if envPort := os.Getenv("ANTIGRAVITY_PORT"); envPort != "" {
		var p int
		if _, err := fmt.Sscanf(envPort, "%d", &p); err == nil && p > 0 {
			cfg.Port = p
		}
	}
	if envDB := os.Getenv("ANTIGRAVITY_DB_PATH"); envDB != "" {
		cfg.DBPath = envDB
	}
	if envBin := os.Getenv("ANTIGRAVITY_BIN"); envBin != "" {
		cfg.AntigravityBin = envBin
	}
	if envUpstream := os.Getenv("ANTIGRAVITY_UPSTREAM_URL"); envUpstream != "" {
		cfg.UpstreamURL = envUpstream
	}
	if envPrimary := os.Getenv("ANTIGRAVITY_MODEL_PRIMARY"); envPrimary != "" {
		if trimmed := strings.TrimSpace(envPrimary); trimmed != "" {
			cfg.ModelPrimary = trimmed
		}
	}
	if envSecondary := os.Getenv("ANTIGRAVITY_MODEL_SECONDARY"); envSecondary != "" {
		if trimmed := strings.TrimSpace(envSecondary); trimmed != "" {
			cfg.ModelSecondary = trimmed
		}
	}
	if envFallback := os.Getenv("ANTIGRAVITY_FALLBACK_SECONDARY_ENABLED"); envFallback != "" {
		if b, err := ParseBool(envFallback); err == nil {
			cfg.FallbackSecondaryEnabled = b
		}
	}
	if envForce := os.Getenv("ANTIGRAVITY_FORCE_PRIMARY"); envForce != "" {
		if b, err := ParseBool(envForce); err == nil {
			cfg.ForcePrimary = &b
		}
	}
	if envClientID := os.Getenv("ANTIGRAVITY_CLIENT_ID"); envClientID != "" {
		cfg.ClientID = strings.TrimSpace(envClientID)
	}
	if envClientSecret := os.Getenv("ANTIGRAVITY_CLIENT_SECRET"); envClientSecret != "" {
		cfg.ClientSecret = strings.TrimSpace(envClientSecret)
	}

	return cfg, nil
}

// Save writes the configuration to disk, ensuring directory creation and restrictive 0600 file permissions.
func Save(cfg *Config) error {
	dir := ConfigDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create config directory %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode config: %w", err)
	}

	path := ConfigFilePath()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("failed to write config to %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)

	return nil
}

// ParseBool parses string representations of boolean values.
// Recognizes truthy values: "1", "t", "true", "yes", "y", "on" (case-insensitive).
// Recognizes falsy values: "0", "f", "false", "no", "n", "off" (case-insensitive).
// Any other string returns an error.
func ParseBool(val string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "t", "true", "yes", "y", "on":
		return true, nil
	case "0", "f", "false", "no", "n", "off":
		return false, nil
	default:
		return false, fmt.Errorf("cannot parse %q as boolean", val)
	}
}

// Validate verifies configuration boundaries, network URLs, and model fallback invariants.
func (c *Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid port %d: must be between 1 and 65535", c.Port)
	}
	if c.UpstreamURL != "" {
		parsed, err := url.Parse(c.UpstreamURL)
		if err != nil {
			return fmt.Errorf("invalid upstream_url %q: %w", c.UpstreamURL, err)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return fmt.Errorf("invalid upstream_url %q: scheme must be http or https", c.UpstreamURL)
		}
	}
	if c.QuotaInterval != "" {
		if _, err := time.ParseDuration(c.QuotaInterval); err != nil {
			return fmt.Errorf("invalid quota_interval %q: %w", c.QuotaInterval, err)
		}
	}
	if c.FallbackSecondaryEnabled {
		primary := strings.TrimSpace(c.ModelPrimary)
		secondary := strings.TrimSpace(c.ModelSecondary)
		if primary == "" {
			return errors.New("model_primary cannot be empty when fallback_secondary_enabled is true")
		}
		if secondary == "" {
			return errors.New("model_secondary cannot be empty when fallback_secondary_enabled is true")
		}
		if strings.EqualFold(primary, secondary) {
			return fmt.Errorf("model_primary and model_secondary cannot be identical (%q)", c.ModelPrimary)
		}
	}
	for i, r := range c.FallbackRules {
		match := strings.TrimSpace(r.Match)
		target := strings.TrimSpace(r.Target)
		if match == "" || target == "" {
			return fmt.Errorf("fallback_rules[%d]: match and target are required", i)
		}
		if strings.Contains(strings.ToLower(target), strings.ToLower(match)) {
			return fmt.Errorf("fallback_rules[%d]: target %q matches its own rule %q (infinite fallback)", i, target, match)
		}
	}
	return nil
}

// CandidateAntigravityPaths returns standard probing locations across Linux and macOS.
func CandidateAntigravityPaths() []string {
	home, _ := os.UserHomeDir()
	candidates := []string{}

	if home != "" {
		candidates = append(candidates,
			// 1. Standard XDG user application directories (Recommended, no sudo)
			filepath.Join(home, ".local", "bin", "antigravity"),
			filepath.Join(home, ".local", "share", "antigravity", "antigravity"),
			filepath.Join(home, ".local", "share", "antigravity", "Antigravity-x64", "antigravity"),
			filepath.Join(home, ".local", "share", "Antigravity", "antigravity"),
			filepath.Join(home, ".local", "share", "Antigravity", "Antigravity-x64", "antigravity"),
			// 2. Custom tools & user development directories
			filepath.Join(home, "tools", "Antigravity", "Antigravity-x64", "antigravity"),
			filepath.Join(home, "tools", "Antigravity", "antigravity"),
			filepath.Join(home, "tools", "antigravity", "Antigravity-x64", "antigravity"),
			filepath.Join(home, "tools", "antigravity", "antigravity"),
			filepath.Join(home, "tools", "Antigravity-2.0", "antigravity"),
			filepath.Join(home, "Antigravity", "antigravity"),
			filepath.Join(home, "Antigravity", "Antigravity-x64", "antigravity"),
			filepath.Join(home, ".antigravity", "bin", "antigravity"),
			// 3. macOS Application Support
			filepath.Join(home, "Applications", "Antigravity.app", "Contents", "MacOS", "Antigravity"),
		)
	}

	// 4. System-wide FHS locations (Installed via sudo into /opt or /usr/local/bin)
	candidates = append(candidates,
		"/usr/local/bin/antigravity",
		"/opt/antigravity/antigravity",
		"/opt/antigravity/Antigravity-x64/antigravity",
		"/opt/Antigravity/antigravity",
		"/opt/Antigravity/Antigravity-x64/antigravity",
		"/Applications/Antigravity.app/Contents/MacOS/Antigravity",
	)

	return candidates
}

// ResolveAntigravityBin determines the binary to run following priority:
// 1. Explicit override argument (if provided)
// 2. ANTIGRAVITY_BIN environment variable
// 3. Saved config file setting (`antigravity_bin`)
// 4. Candidate probing paths in filesystem
// 5. PATH lookups (`antigravity`, then `agy`)
func ResolveAntigravityBin(explicitOverride string) (string, error) {
	if explicitOverride != "" {
		if _, err := os.Stat(explicitOverride); err == nil {
			return filepath.Abs(explicitOverride)
		}
		// Check if it's a command in PATH
		if path, err := exec.LookPath(explicitOverride); err == nil {
			return path, nil
		}
		return "", fmt.Errorf("specified antigravity binary not found: %s", explicitOverride)
	}

	if env := os.Getenv("ANTIGRAVITY_BIN"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return filepath.Abs(env)
		}
		if path, err := exec.LookPath(env); err == nil {
			return path, nil
		}
	}

	cfg, _ := Load()
	if cfg != nil && cfg.AntigravityBin != "" {
		if _, err := os.Stat(cfg.AntigravityBin); err == nil {
			return filepath.Abs(cfg.AntigravityBin)
		}
		if path, err := exec.LookPath(cfg.AntigravityBin); err == nil {
			return path, nil
		}
	}

	// Probe candidate filesystem locations
	for _, candidate := range CandidateAntigravityPaths() {
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			if fi.Mode()&0o111 != 0 {
				return filepath.Abs(candidate)
			}
		}
	}

	// Look up in PATH
	for _, cmdName := range []string{"antigravity", "agy"} {
		if path, err := exec.LookPath(cmdName); err == nil {
			return path, nil
		}
	}

	return "", errors.New("could not automatically locate Antigravity binary; specify it via 'antigravity-account-switcher config set antigravity_bin <path>' or flag '--bin'")
}

// FindAntigravityIcon searches for an icon in the directory of the resolved binary.
func FindAntigravityIcon(resolvedBin string) string {
	if resolvedBin == "" {
		return ""
	}

	dir := filepath.Dir(resolvedBin)
	searchDirs := []string{
		dir,
		filepath.Dir(dir), // Parent dir (e.g. ~/tools/Antigravity if bin is in Antigravity-x64)
		filepath.Join(dir, "resources"),
	}

	for _, d := range searchDirs {
		for _, name := range []string{"icon.png", "logo.png", "antigravity.png"} {
			p := filepath.Join(d, name)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Size() > 0 {
				return p
			}
		}
	}

	return ""
}
