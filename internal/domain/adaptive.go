package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ModelCohort describes comparable first-pass work. More complex workflows,
// continuation sessions and repair turns have different resource accounting.
type ModelCohort struct {
	Mode          ExecutionMode `json:"mode"`
	Kind          string        `json:"kind"`
	Role          string        `json:"role"`
	Complexity    int           `json:"complexity"`
	Repository    string        `json:"repository,omitempty"`
	Intent        Intent        `json:"intent,omitempty"`
	Scope         Scope         `json:"scope,omitempty"`
	Risk          string        `json:"risk,omitempty"`
	ContextBand   int           `json:"context_band_bytes"`
	ValidationKey string        `json:"validation_key,omitempty"`
}

func FirstPassCohort(t *Task, step, contextBytes int) (ModelCohort, bool) {
	if !t.Automatic || len(t.Turns) != 1 || step != 0 || len(t.Config.Workflow) == 0 || t.Complexity < 1 || contextBytes <= 0 {
		return ModelCohort{}, false
	}
	turn, role := t.Turns[0], t.Config.Workflow[step].Role
	if !(turn.Mode == ExecutionFast && (role == "analyst" || role == "reviewer") ||
		turn.Mode == ExecutionDirect && role == "implementer" ||
		turn.Mode == ExecutionNative && role == "implementer" && t.Native != nil && t.Native.SinglePass && t.Config.Native != nil) {
		return ModelCohort{}, false
	}
	band := 512
	for band < contextBytes && band < 1<<20 {
		band *= 2
	}
	cohort := ModelCohort{Mode: turn.Mode, Kind: t.Kind, Role: role, Complexity: t.Complexity,
		Repository: t.Repo, ContextBand: band}
	if turn.Mode == ExecutionDirect || turn.Mode == ExecutionNative {
		if t.SelfHosting || len(t.Config.Checks) == 0 {
			return ModelCohort{}, false
		}
		validation, _ := json.Marshal(struct {
			Checks      [][]string
			NormalizeGo bool
		}{t.Config.Checks, t.Config.Routing.NormalizeGo})
		if turn.Mode == ExecutionNative {
			// Single-pass Native has its own comparable validation and prompt limits.
			validation, _ = json.Marshal(struct {
				Checks [][]string
				Native NativeConfig
			}{t.Config.Checks, t.Native.ExecutionConfig(*t.Config.Native)})
		}
		digest := sha256.Sum256(validation)
		cohort.ValidationKey = hex.EncodeToString(digest[:])
	}
	if turn.Classification != nil {
		profile := turn.Classification.Profile
		cohort.Intent, cohort.Scope, cohort.Risk = profile.Intent, profile.Scope, profile.Risk
	}
	return cohort, true
}

// SavedFirstPassCohort uses the dispatch snapshot after conversation continues.
// Earlier single-turn checkpoints can derive the same cohort from their state.
func SavedFirstPassCohort(t *Task) (ModelCohort, bool) {
	if len(t.Attempts) == 0 || len(t.Turns) == 0 || !t.Automatic {
		return ModelCohort{}, false
	}
	a := t.Attempts[0]
	if a.SessionReused || a.ContextBytes <= 0 {
		return ModelCohort{}, false
	}
	if a.RoutingCohort != nil && a.RoutingCohort.Mode == t.Turns[0].Mode && a.Step == 0 {
		if a.RoutingCohort.Mode == ExecutionDirect && a.RoutingCohort.ValidationKey == "" && len(t.Turns) == 1 {
			return FirstPassCohort(t, a.Step, a.ContextBytes)
		}
		return *a.RoutingCohort, true
	}
	return FirstPassCohort(t, a.Step, a.ContextBytes)
}

// ModelEvidence counts only attributable first-pass outcomes. Usage is summed
// across successful and unsuccessful observations; missing measurements remain missing.
type ModelEvidence struct {
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	Transport        string `json:"transport"`
	Effort           string `json:"effort"`
	Samples          int64  `json:"samples"`
	Verified         int64  `json:"verified"`
	TokenSamples     int64  `json:"token_samples"`
	Tokens           int64  `json:"tokens"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheSamples     int64  `json:"cache_samples"`
	CachedTokens     int64  `json:"cached_tokens"`
	UncachedTokens   int64  `json:"uncached_tokens"`
	ReasoningSamples int64  `json:"reasoning_samples"`
	ReasoningTokens  int64  `json:"reasoning_tokens"`
	ResponseSamples  int64  `json:"response_samples"`
	ModelResponses   int64  `json:"model_responses"`
	LatencySamples   int64  `json:"latency_samples"`
	LatencyMS        int64  `json:"latency_ms"`
}
