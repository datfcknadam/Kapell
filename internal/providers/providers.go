package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

var ErrManual = errors.New("waiting for manual ChatGPT reply")

type adapter struct {
	config domain.ProviderConfig
	caps   domain.Capabilities
	client *http.Client
}

func Registry(config map[string]domain.ProviderConfig) (map[string]domain.Provider, error) {
	return RegistryWithState(config, "")
}

func RegistryWithState(config map[string]domain.ProviderConfig, stateDir string) (map[string]domain.Provider, error) {
	result := make(map[string]domain.Provider, len(config))
	for name, c := range config {
		a := &adapter{config: c}
		switch c.Kind {
		case "codex":
			if c.Transport != "" && c.Transport != "exec" && c.Transport != "app-server" {
				return nil, fmt.Errorf("provider %s: invalid Codex transport %q", name, c.Transport)
			}
			a.caps = domain.Capabilities{Filesystem: true, Commands: true, Write: true, QuotaGroup: "chatgpt-plan"}
			if c.Command == "" {
				a.config.Command = "codex"
			}
		case "chatgpt-plan":
			if c.Endpoint != "" || c.KeyEnv != "" || c.Command != "" || c.Transport != "" || len(c.Models) > 0 || c.Expensive {
				return nil, fmt.Errorf("provider %s requires the SIWC account and live model catalog", name)
			}
			result[name] = ChatGPTPlan(stateDir)
			continue
		case "chatgpt":
			a.caps = domain.Capabilities{Manual: true, QuotaGroup: "chatgpt-plan"}
		case "mock":
			a.caps = domain.Capabilities{TestOnly: true, Tier: 5}
		case "claude-code":
			a.caps = domain.Capabilities{Paid: true, Tier: 3}
			if c.Expensive {
				a.caps.Tier = 4
			}
			if c.Command == "" {
				a.config.Command = "claude"
			}
			if c.KeyEnv == "" {
				a.config.KeyEnv = "ANTHROPIC_API_KEY"
			}
			if !credentialEnv.MatchString(a.config.KeyEnv) {
				return nil, fmt.Errorf("provider %s: invalid credential environment variable name", name)
			}
			if err := validatePaidModels(c.Models); err != nil {
				return nil, fmt.Errorf("provider %s: %w", name, err)
			}
		case "openai-compatible":
			a.caps = domain.Capabilities{Paid: true, Tier: 3}
			if c.Expensive {
				a.caps.Tier = 4
			}
			if err := a.configureAPI(); err != nil {
				return nil, fmt.Errorf("provider %s: %w", name, err)
			}
		case "ollama", "opencode":
			a.caps = domain.Capabilities{Tier: 2}
			if c.Kind == "opencode" && c.Command == "" {
				a.config.Command = "opencode"
			}
			if c.Endpoint == "" {
				a.config.Endpoint = "http://127.0.0.1:11434"
			}
			u, err := url.Parse(a.config.Endpoint)
			if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
				return nil, fmt.Errorf("provider %s requires a loopback HTTP endpoint", name)
			}
			ip := net.ParseIP(u.Hostname())
			if ip == nil || !ip.IsLoopback() {
				return nil, fmt.Errorf("provider %s requires a loopback IP", name)
			}
			a.config.Endpoint = strings.TrimRight(a.config.Endpoint, "/")
			a.client = &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		default:
			return nil, fmt.Errorf("unknown provider kind %q", c.Kind)
		}
		result[name] = a
	}
	return result, nil
}

func (a *adapter) Capabilities() domain.Capabilities { return a.caps }
func (a *adapter) Quota(ctx context.Context) domain.Quota {
	if a.config.Kind == "codex" {
		return a.codexQuota(ctx)
	}
	return domain.Quota{State: "unknown"}
}

func (a *adapter) Doctor(ctx context.Context) error {
	switch a.config.Kind {
	case "codex":
		return a.codexLogin(ctx, "")
	case "claude-code":
		if _, err := exec.LookPath(a.config.Command); err != nil {
			return errors.New("Claude Code binary is unavailable")
		}
		if os.Getenv(a.config.KeyEnv) == "" {
			return errors.New("Claude Code API credential environment variable is empty")
		}
	case "openai-compatible":
		if os.Getenv(a.config.KeyEnv) == "" {
			return errors.New("API credential environment variable is empty")
		}
	case "opencode":
		if _, err := exec.LookPath(a.config.Command); err != nil {
			return errors.New("OpenCode binary is unavailable")
		}
		_, err := a.ollamaModels(ctx)
		return err
	case "ollama":
		_, err := a.ollamaModels(ctx)
		return err
	}
	return nil
}

func (a *adapter) Models(ctx context.Context) ([]domain.Model, error) {
	if len(a.config.Models) > 0 {
		models := slices.Clone(a.config.Models)
		for i := range models {
			switch a.config.Kind {
			case "codex", "openai-compatible":
			case "claude-code":
				models[i].Efforts = slices.DeleteFunc(slices.Clone(models[i].Efforts), func(e string) bool {
					return !slices.Contains([]string{"low", "medium", "high", "xhigh", "max"}, e)
				})
			default:
				models[i].Efforts = nil
			}
		}
		return models, nil
	}
	if a.config.Kind == "ollama" || a.config.Kind == "opencode" {
		return a.ollamaModels(ctx)
	}
	if a.config.Kind == "codex" {
		return a.codexModels(ctx)
	}
	return []domain.Model{{ID: "default"}}, nil
}

func (a *adapter) Run(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	if domain.IsAstra(r.Model) && !r.ExplicitModel || (r.Effort != "" && domain.AutomaticEffortLevel(r.Effort) < 0) {
		return domain.Response{}, errors.New("request requires a permitted model and bounded reasoning effort")
	}

	switch a.config.Kind {
	case "chatgpt":
		return domain.Response{}, ErrManual
	case "claude-code":
		return a.claude(ctx, r, emit)
	case "openai-compatible":
		return a.apiChat(ctx, r, emit)
	case "opencode":
		return a.openCode(ctx, r, emit)
	case "ollama":
		return a.ollama(ctx, r, emit)
	case "mock":
		emit(domain.ProviderEvent{Kind: "mock.started"})
		return domain.Response{Text: "Mock fixture response\nVERDICT: PASS"}, nil
	default:
		return a.codex(ctx, r, emit)
	}
}

func codexPolicy() []string {
	return []string{
		"-c", "model_provider=\"openai\"", "-c", "web_search=\"disabled\"",
		"-c", "cli_auth_credentials_store=\"auto\"",
		"-c", "shell_environment_policy.inherit=\"none\"", "-c", "shell_environment_policy.include_only=[\"PATH\",\"TMPDIR\"]",
		"-c", "shell_environment_policy.set.PATH=" + strconv.Quote(os.Getenv("PATH")),
		"-c", "allow_login_shell=false", "-c", "mcp_servers={}", "-c", "notify=[]",
		"--disable", "hooks", "--disable", "apps", "--disable", "plugins",
	}
}

func codexPermissionDenied(s string) bool {
	for line := range strings.SplitSeq(s, "\n") {
		if strings.Contains(line, "Operation not permitted") && !strings.Contains(line, "could not create PATH aliases") {
			return true
		}
	}
	return false
}

type tail struct {
	mu sync.Mutex
	s  string
}

func (t *tail) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.s
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.s += string(b)
	if len(t.s) > 8192 {
		t.s = t.s[len(t.s)-8192:]
	}
	return len(b), nil
}

func limitMessage(s string) bool {
	s = strings.ToLower(s)
	for _, x := range []string{"usage limit", "rate limit", "too many requests", "insufficient_quota", "quota exceeded"} {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

func (a *adapter) ollamaModels(ctx context.Context) ([]domain.Model, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", a.config.Endpoint+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Ollama tags HTTP %d", resp.StatusCode)
	}
	var result struct {
		Models []struct {
			Name       string
			RemoteHost string `json:"remote_host"`
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return nil, err
	}
	var models []domain.Model
	for _, m := range result.Models {
		if m.RemoteHost == "" && m.Name != "" && !strings.Contains(strings.ToLower(m.Name), "cloud") {
			models = append(models, domain.Model{ID: m.Name})
		}
	}
	return models, nil
}

func (a *adapter) ollama(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	var response domain.Response
	models, err := a.ollamaModels(ctx)
	if err != nil {
		return response, err
	}
	local := false
	for _, model := range models {
		local = local || model.ID == r.Model
	}
	if !local {
		return response, errors.New("Ollama model is not in the local catalog")
	}
	payload, err := json.Marshal(map[string]any{"model": r.Model, "stream": true, "messages": []map[string]string{{"role": "user", "content": r.Prompt}}})
	if err != nil {
		return response, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", a.config.Endpoint+"/api/chat", bytes.NewReader(payload))
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return response, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		var reset time.Time
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 && seconds <= 86400 {
			reset = time.Now().Add(time.Duration(seconds) * time.Second)
		}
		return response, domain.LimitError{Reset: reset}
	}
	if resp.StatusCode != 200 {
		return response, fmt.Errorf("Ollama chat HTTP %d", resp.StatusCode)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 16<<20))
	emit(domain.ProviderEvent{Kind: "turn.started"})
	var out strings.Builder
	for {
		var chunk struct {
			Done    bool
			Error   string
			Message struct{ Content string }
			Input   *int64 `json:"prompt_eval_count"`
			Output  *int64 `json:"eval_count"`
		}
		if err := dec.Decode(&chunk); err != nil {
			return response, fmt.Errorf("Ollama stream: %w", err)
		}
		if chunk.Error != "" {
			return response, errors.New("Ollama reported a generation error")
		}
		out.WriteString(workspace.Limit(chunk.Message.Content, 32768-out.Len()))
		if chunk.Done {
			response.Text = workspace.Clean(out.String())
			response.Usage = domain.Usage{Input: chunk.Input, Output: chunk.Output}
			emit(domain.ProviderEvent{Kind: "turn.completed"})
			return response, nil
		}
	}
}
