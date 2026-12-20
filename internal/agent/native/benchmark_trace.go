package native

import (
	"slices"
	"strings"

	"kapell/internal/benchtrace"
	"kapell/internal/workspace"
)

type measuredFragment struct {
	Path    string   `json:"path"`
	Bytes   int      `json:"bytes"`
	Symbols []string `json:"symbols"`
}

func (r *repository) reportContext(prompt string, sent []fragment) {
	var fragments []measuredFragment
	var found, transmitted []string
	var sourceBytes, constraintBytes int
	for name, syms := range r.symbols {
		for _, sym := range syms {
			found = append(found, name+":"+sym.name)
		}
	}
	for _, f := range sent {
		m := measuredFragment{Path: f.path, Bytes: len(f.text)}
		if f.required && (f.path == "AGENTS.md" || f.path == "CONTRIBUTING.md") {
			constraintBytes += m.Bytes
		}
		if f.fingerprint != "" || strings.HasSuffix(f.path, ".go") {
			sourceBytes += m.Bytes
			for _, sym := range r.symbols[f.path] {
				if strings.Contains(f.text, workspace.Clean(sym.source)) {
					m.Symbols = append(m.Symbols, sym.name)
					transmitted = append(transmitted, f.path+":"+sym.name)
				}
			}
		}
		fragments = append(fragments, m)
	}
	slices.Sort(found)
	slices.Sort(transmitted)
	budget := promptBudget(prompt, 0)
	benchtrace.Emit("context", map[string]any{
		"tracked_files": r.tracked, "ranked_files": r.ranked,
		"found_symbols": slices.Compact(found), "sent_symbols": slices.Compact(transmitted),
		"fragments": fragments, "source_bytes": sourceBytes,
		"instruction_bytes": len(instructions), "repository_constraint_bytes": constraintBytes, "prompt_bytes": len(prompt),
		"estimated_prompt_tokens": budget.EstimatedPrompt, "input_envelope_headroom": budget.InputHeadroom,
		"raw_request_bytes": budget.RawBytes, "serialized_request_bytes": budget.SerializedBytes,
		"reserved_output_tokens": budget.ReservedOutput, "estimated_total_budget": budget.Total,
		"conservative_input_upper_bound": budget.UpperBound, "estimation_method": budget.Method,
	})
}
