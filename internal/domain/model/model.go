// Package model is the model-call domain: the Message and ModelInfo
// entities plus the decision policies around one call — candidate
// ordering (Candidates), eligibility (Eligible), failure disposition
// (DispositionOf) and protection verdicts (InterpretProtectionOutcome).
// The capability interfaces a call needs — inference, protection
// probing, quota snapshot — are defined by their consumer
// (application, ports.go) and implemented by infrastructure/ai and
// infrastructure/persistence.
package model

// Message is a conversation message entity; infrastructure/ai serializes
// it into the upstream protocol format.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ModelInfo is one usable Text model row from the quota database
// (main.model_quotas of the quota tool's sqlite file).
type ModelInfo struct {
	Model     string  `json:"model"`
	Remaining float64 `json:"remaining"`
	Total     float64 `json:"total"`
	Expires   string  `json:"expires"`
}
