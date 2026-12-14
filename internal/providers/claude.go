package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func (a *adapter) claude(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	var response domain.Response
	if !r.PaidAuthorized || r.PaidReservation <= 0 {
		return response, errors.New("paid inference was not authorized")
	}
	index := slices.IndexFunc(a.config.Models, func(m domain.Model) bool { return m.ID == r.Model })
	if index < 0 {
		return response, errors.New("unknown Claude Code model")
	}
	model := a.config.Models[index]
	key := os.Getenv(a.config.KeyEnv)
	if key == "" {
		return response, domain.UnavailableError{Reason: "Claude Code requires an explicit API key"}
	}
	dir, err := os.MkdirTemp("", "kapell-claude-")
	if err != nil {
		return response, err
	}
	defer os.RemoveAll(dir)
	budget := strconv.FormatFloat(float64(r.PaidReservation)/1e6, 'f', 6, 64)
	args := []string{"--bare", "--print", "--verbose", "--output-format", "stream-json",
		"--tools", "", "--disallowed-tools", "*", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--setting-sources", "", "--disable-slash-commands", "--no-session-persistence", "--model", model.ID,
		"--max-budget-usd", budget, "--system-prompt", "Respond to the provided task as a text-only collaborator.",
	}
	switch r.Effort {
	case "low", "medium", "high", "xhigh", "max":
		if slices.Contains(model.Efforts, r.Effort) {
			args = append(args, "--effort", r.Effort)
		}
	}
	cmd := workspace.Command(ctx, a.config.Command, args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(r.Prompt)
	cmd.Env = append(workspace.Env(false), "ANTHROPIC_API_KEY="+key, "CLAUDE_CONFIG_DIR="+dir,
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.FormatInt(model.MaxOutput, 10), "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return response, err
	}
	stderr := &tail{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return response, domain.UnavailableError{Reason: "Claude Code could not be started"}
	}
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 16<<10), 4<<20)
	complete, quota := false, false
	for scanner.Scan() {
		var event struct {
			Type, Subtype, Result string
			Session               string   `json:"session_id"`
			Error                 bool     `json:"is_error"`
			Total                 *float64 `json:"total_cost_usd"`
			Usage                 *struct {
				Input      *int64 `json:"input_tokens"`
				Output     *int64 `json:"output_tokens"`
				Cached     *int64 `json:"cache_read_input_tokens"`
				CacheWrite *int64 `json:"cache_creation_input_tokens"`
			}
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if event.Session != "" {
			response.Session = event.Session
		}
		switch event.Type {
		case "system":
			if event.Subtype == "init" {
				emit(domain.ProviderEvent{Kind: "turn.started", Session: response.Session})
			}
		case "result":
			complete = event.Subtype == "success" && !event.Error
			quota = quota || (event.Error && limitMessage(event.Result))
			response.Text = workspace.Limit(workspace.Clean(event.Result), 32768)
			if event.Usage != nil {
				usage := event.Usage
				response.Usage = domain.Usage{Input: usage.Input, Output: usage.Output, Cached: usage.Cached}
				if usage.Input != nil {
					total := *usage.Input
					if usage.Cached != nil {
						total += *usage.Cached
					}
					if usage.CacheWrite != nil {
						total += *usage.CacheWrite
					}
					response.Usage.Input = &total
				}
			}
			if event.Total != nil && *event.Total >= 0 && *event.Total <= 10000 {
				cost := int64(math.Ceil(*event.Total * 1e6))
				response.Usage.EstimatedMicros = &cost
			}
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return response, ctx.Err()
	}
	if quota || (!complete && limitMessage(stderr.s)) {
		return response, domain.LimitError{}
	}
	if scanErr != nil || waitErr != nil || !complete {
		return response, errors.New("Claude Code exited without a successful turn")
	}
	emit(domain.ProviderEvent{Kind: "turn.completed", Session: response.Session})
	return response, nil
}
