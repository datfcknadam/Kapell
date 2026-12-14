package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"kapell/internal/domain"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAPIExplicitPermissionUsageAndPricing(t *testing.T) {
	t.Setenv("KAPELL_TEST_API_KEY", "test-fixture")
	cached := int64(100000)
	model := domain.Model{ID: "test", Context: 5000, InputPrice: 1000000, OutputPrice: 2000000, CachedPrice: &cached, MaxOutput: 32}
	a := &adapter{config: domain.ProviderConfig{KeyEnv: "KAPELL_TEST_API_KEY", Models: []domain.Model{model}}}
	if err := a.configureAPI(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	a.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "https://api.openai.com/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer test-fixture" {
			t.Fatal("unexpected request")
		}
		var args map[string]any
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil || args["max_completion_tokens"] != float64(32) || args["reasoning_effort"] != nil {
			t.Fatalf("invalid request settings %v %v", args, err)
		}
		data := "data: {\"choices\":[{\"delta\":{\"content\":\"response\"},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":40}}}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	emit := func(domain.ProviderEvent) {}
	r := domain.Request{Model: "test", Prompt: "synthetic", Effort: "high"}
	if _, err := a.apiChat(context.Background(), r, emit); err == nil || calls != 0 {
		t.Fatal("unauthorized call was executed")
	}
	r.PaidAuthorized = true
	result, err := a.apiChat(context.Background(), r, emit)
	if err != nil || calls != 1 || result.Text != "response" || result.Usage.EstimatedMicros == nil || *result.Usage.EstimatedMicros != 74 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestOllamaCatalogAndStreaming(t *testing.T) {
	a := &adapter{config: domain.ProviderConfig{Endpoint: "http://127.0.0.1:11434"}}
	calls := 0
	a.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		text := `{"models":[{"name":"test:local"},{"name":"test:cloud","remote_host":"https://example.test"}]}`
		if req.URL.Path == "/api/chat" {
			text = "{\"message\":{\"content\":\"fixture\"}}\n{\"done\":true,\"prompt_eval_count\":4,\"eval_count\":1}\n"
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(text))}, nil
	})}
	emit := func(domain.ProviderEvent) {}
	if _, err := a.ollama(context.Background(), domain.Request{Model: "test:cloud"}, emit); err == nil || calls != 1 {
		t.Fatal("cloud model should be denied before inference")
	}
	r, err := a.ollama(context.Background(), domain.Request{Model: "test:local"}, emit)
	if err != nil || calls != 3 || r.Text != "fixture" || r.Usage.Input == nil || *r.Usage.Input != 4 {
		t.Fatalf("result=%+v, err=%v", r, err)
	}
}
