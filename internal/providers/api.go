package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

var credentialEnv = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func (a *adapter) configureAPI() error {
	if a.config.Endpoint == "" {
		a.config.Endpoint = "https://api.openai.com/v1"
	}
	u, err := url.Parse(a.config.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("API endpoint requires HTTPS without embedded credentials or query parameters")
	}
	if a.config.KeyEnv == "" {
		a.config.KeyEnv = "OPENAI_API_KEY"
	}
	if !credentialEnv.MatchString(a.config.KeyEnv) {
		return errors.New("invalid API credential environment variable name")
	}
	if err := validatePaidModels(a.config.Models); err != nil {
		return err
	}
	a.config.Endpoint = strings.TrimRight(a.config.Endpoint, "/")
	a.client = &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return nil
}

func validatePaidModels(models []domain.Model) error {
	if len(models) == 0 {
		return errors.New("configure priced API models explicitly")
	}
	seen := map[string]bool{}
	for _, m := range models {
		if m.ID == "" || seen[m.ID] || m.InputPrice <= 0 || m.OutputPrice <= 0 || m.InputPrice > 1e10 || m.OutputPrice > 1e10 || m.MaxOutput <= 0 || m.MaxOutput > 262144 || m.Context <= int(m.MaxOutput) {
			return errors.New("each paid model requires a unique id, context window, bounded output and positive rates")
		}
		if m.CachedPrice != nil && (*m.CachedPrice < 0 || *m.CachedPrice > m.InputPrice) {
			return errors.New("invalid cached input rate")
		}
		seen[m.ID] = true
	}
	return nil
}

// Price estimates are in USD millionths. The rates have the same unit per million tokens.
func Price(model domain.Model, input, output, cached int64) int64 {
	cached = min(max(0, cached), input)
	cachedRate := model.InputPrice
	if model.CachedPrice != nil {
		cachedRate = *model.CachedPrice
	}
	return ((input-cached)*model.InputPrice + cached*cachedRate + output*model.OutputPrice + 999999) / 1000000
}

func (a *adapter) apiChat(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	var result domain.Response
	if !r.PaidAuthorized {
		return result, errors.New("paid inference was not authorized")
	}
	index := slices.IndexFunc(a.config.Models, func(m domain.Model) bool { return m.ID == r.Model })
	if index < 0 {
		return result, errors.New("unknown paid model")
	}
	model := a.config.Models[index]
	key := os.Getenv(a.config.KeyEnv)
	if key == "" {
		return result, errors.New("API credential environment variable is empty")
	}
	payload := map[string]any{
		"model": model.ID, "messages": []map[string]string{{"role": "user", "content": r.Prompt}},
		"max_completion_tokens": model.MaxOutput, "stream": true, "stream_options": map[string]bool{"include_usage": true},
	}
	if r.Effort != "" && slices.Contains(model.Efforts, r.Effort) {
		payload["reasoning_effort"] = r.Effort
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return result, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", a.config.Endpoint+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return result, errors.New("API transport request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		var reset time.Time
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 && seconds <= 86400 {
			reset = time.Now().Add(time.Duration(seconds) * time.Second)
		}
		return result, domain.LimitError{Reset: reset}
	}
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("API HTTP %d", resp.StatusCode)
	}
	emit(domain.ProviderEvent{Kind: "turn.started"})
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 16<<20))
	scanner.Buffer(make([]byte, 16<<10), 1<<20)
	var out strings.Builder
	var finished bool
	for scanner.Scan() {
		line, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			if !finished {
				return result, errors.New("API ended without a complete answer")
			}
			result.Text = workspace.Clean(out.String())
			emit(domain.ProviderEvent{Kind: "turn.completed"})
			return result, nil
		}
		var chunk struct {
			Choices []struct {
				Finish string `json:"finish_reason"`
				Delta  struct{ Content string }
			}
			Error json.RawMessage
			Usage *struct {
				Input   *int64 `json:"prompt_tokens"`
				Output  *int64 `json:"completion_tokens"`
				Details struct {
					Cached *int64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			}
		}
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			return result, errors.New("invalid API stream event")
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return result, errors.New("API reported an inference error")
		}
		if len(chunk.Choices) > 0 {
			choice := chunk.Choices[0]
			finished = finished || choice.Finish == "stop"
			out.WriteString(workspace.Limit(choice.Delta.Content, 32768-out.Len()))
		}
		if chunk.Usage != nil {
			m := chunk.Usage
			result.Usage = domain.Usage{Input: m.Input, Output: m.Output, Cached: m.Details.Cached}
			if m.Input != nil && m.Output != nil && *m.Input >= 0 && *m.Input <= 4e6 && *m.Output >= 0 && *m.Output <= 4e6 {
				var cached int64
				if m.Details.Cached != nil {
					cached = *m.Details.Cached
				}
				n := Price(model, *m.Input, *m.Output, cached)
				result.Usage.EstimatedMicros = &n
			}
		}
	}
	return result, errors.New("API stream closed before completion")
}
