package workflow

import (
	"fmt"

	"kapell/internal/storage"
)

func modelReason(provider, model, kind string, bytes int, effort, override string, stats storage.ModelStats) string {
	if effort == "" {
		effort = "provider default"
	}
	source := "catalog"
	if override != "" {
		source = "explicit override checked against catalog"
	}
	return fmt.Sprintf("%s/%s for %s (%s, context=%d bytes, effort=%s, comparable history: %d succeeded, %d failed, %d ms, %d tokens; 0 averages can mean unavailable)",
		provider, model, kind, source, bytes, effort, stats.Success, stats.Failure, stats.LatencyMS, stats.Tokens)
}
