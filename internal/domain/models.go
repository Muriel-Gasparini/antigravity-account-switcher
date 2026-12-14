package domain

import "time"

// ModelInfo represents an AI model available in Google Antigravity 2.0.
type ModelInfo struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Category    string `json:"category"` // "gemini" or "claude_gpt"
	Recommended bool   `json:"recommended"`
	Disabled    bool   `json:"disabled,omitempty"`
	// QuotaExhaustedUntil is set when the account has no quota left for this model until that time.
	QuotaExhaustedUntil time.Time `json:"quota_exhausted_until,omitempty"`
}
