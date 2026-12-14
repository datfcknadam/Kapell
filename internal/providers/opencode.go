package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func (a *adapter) openCode(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	var response domain.Response
	catalog, err := a.ollamaModels(ctx)
	if err != nil {
		return response, err
	}
	local := false
	for _, model := range catalog {
		local = local || model.ID == r.Model
	}
	if !local || strings.ContainsAny(r.Model, "/#") {
		return response, errors.New("OpenCode requires a verified local Ollama model")
	}
	dir, err := os.MkdirTemp("", "kapell-opencode-")
	if err != nil {
		return response, err
	}
	defer os.RemoveAll(dir)
	prompt := filepath.Join(dir, "task.txt")
	if err := os.WriteFile(prompt, []byte(r.Prompt), 0600); err != nil {
		return response, err
	}
	type rule struct {
		Action   string `json:"action"`
		Resource string `json:"resource"`
		Effect   string `json:"effect"`
	}
	policy := map[string]any{
		"providers": map[string]any{"ollama": map[string]any{"settings": map[string]string{"baseURL": a.config.Endpoint + "/v1"}}},
		"policies": []rule{
			{"provider.use", "*", "deny"}, {"provider.use", "ollama", "allow"},
			{"tool.use", "*", "deny"}, {"mcp.use", "*", "deny"}, {"skill.use", "*", "deny"},
			{"plugin.use", "*", "deny"}, {"websearch.use", "*", "deny"},
			{"integration.use", "*", "deny"}, {"integration.connect", "*", "deny"},
		},
		"permissions": []rule{{"*", "*", "deny"}},
	}
	data, err := json.Marshal(policy)
	if err != nil {
		return response, err
	}
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), data, 0600); err != nil {
		return response, err
	}
	cmd := workspace.Command(ctx, a.config.Command, "run", "--standalone", "--format", "json", "--model", "ollama/"+r.Model,
		"--file", prompt, "Respond to the attached text-only task handoff.")
	cmd.Dir = dir
	cmd.Env = append(workspace.Env(false), "HOME="+dir, "USERPROFILE="+dir, "XDG_CONFIG_HOME="+dir,
		"XDG_DATA_HOME="+dir, "XDG_STATE_HOME="+dir, "XDG_CACHE_HOME="+dir)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return response, err
	}
	stderr := &tail{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return response, domain.UnavailableError{Reason: "OpenCode could not be started"}
	}
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 16<<10), 4<<20)
	var out strings.Builder
	var finished, quota, failed bool
	for scanner.Scan() {
		var event struct {
			Type, SessionID string
			Error           json.RawMessage
			Part            struct {
				Text, Reason string
				Tokens       *struct {
					Input, Output int64
					Cache         struct{ Read int64 }
				}
			}
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if event.SessionID != "" {
			response.Session = event.SessionID
		}
		switch event.Type {
		case "step_start":
			emit(domain.ProviderEvent{Kind: "turn.started", Session: response.Session})
		case "text":
			out.WriteString(workspace.Limit(event.Part.Text, 32768-out.Len()))
		case "step_finish":
			finished = finished || event.Part.Reason == "stop"
			if t := event.Part.Tokens; t != nil {
				if response.Usage.Input == nil {
					var input, output, cached int64
					response.Usage = domain.Usage{Input: &input, Output: &output, Cached: &cached}
				}
				*response.Usage.Input += t.Input
				*response.Usage.Output += t.Output
				*response.Usage.Cached += t.Cache.Read
			}
		case "error":
			failed = true
			quota = quota || limitMessage(string(event.Error))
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
	if quota || (!finished && limitMessage(stderr.s)) {
		return response, domain.LimitError{}
	}
	if scanErr != nil || waitErr != nil || failed || !finished {
		return response, errors.New("OpenCode exited without a successful JSONL turn")
	}
	response.Text = workspace.Clean(out.String())
	emit(domain.ProviderEvent{Kind: "turn.completed", Session: response.Session})
	return response, nil
}
