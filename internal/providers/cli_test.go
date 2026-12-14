package providers

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"kapell/internal/domain"
)

func fakeCLI(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixtures")
	}
	path := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeBudgetAndTextOnly(t *testing.T) {
	t.Setenv("KAPELL_CLAUDE_FIXTURE", "fixture-key")
	bin := fakeCLI(t, `
test "$ANTHROPIC_API_KEY" = fixture-key
test "$CLAUDE_CODE_MAX_OUTPUT_TOKENS" = 32
test "$CLAUDE_CONFIG_DIR" -ef .
case " $* " in
  *" --bare "*" --tools  "*" --max-budget-usd 0.001000 "*) ;;
  *) exit 9 ;;
esac
test "$(cat)" = fixture
printf '%s\n' '{"type":"system","subtype":"init","session_id":"fixture"}'
printf '%s\n' '{"type":"result","subtype":"success","result":"answer","session_id":"fixture","usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":3},"total_cost_usd":0.00002}'
`)
	registry, err := Registry(map[string]domain.ProviderConfig{"claude": {
		Kind: "claude-code", Command: bin, KeyEnv: "KAPELL_CLAUDE_FIXTURE",
		Models: []domain.Model{{ID: "fixture", Context: 4096, InputPrice: 1000000, OutputPrice: 1000000, MaxOutput: 32}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	p := registry["claude"]
	ctx := context.Background()
	emit := func(domain.ProviderEvent) {}
	request := domain.Request{Model: "fixture", Prompt: "fixture", PaidReservation: 1000}
	if _, err := p.Run(ctx, request, emit); err == nil {
		t.Fatal("Claude executed without paid authorization")
	}
	request.PaidAuthorized = true
	r, err := p.Run(ctx, request, emit)
	if err != nil || r.Text != "answer" || r.Usage.Input == nil || *r.Usage.Input != 13 || r.Usage.EstimatedMicros == nil || *r.Usage.EstimatedMicros != 20 {
		t.Fatalf("result=%+v err=%v", r, err)
	}
}

func TestOpenCodeIsolatesAndUsesLocalModel(t *testing.T) {
	bin := fakeCLI(t, `
test "$HOME" -ef .
test "$(cat task.txt)" = fixture
grep -q provider.use opencode.json
case " $* " in
  *" --standalone "*" --model ollama/local:latest "*) ;;
  *) exit 9 ;;
esac
printf '%s\n' '{"type":"step_start","sessionID":"fixture"}'
printf '%s\n' '{"type":"text","sessionID":"fixture","part":{"text":"response"}}'
printf '%s\n' '{"type":"step_finish","sessionID":"fixture","part":{"reason":"stop","tokens":{"input":3,"output":2,"cache":{"read":1}}}}'
`)
	reg, err := Registry(map[string]domain.ProviderConfig{"opencode": {Kind: "opencode", Command: bin}})
	if err != nil {
		t.Fatal(err)
	}
	p := reg["opencode"].(*adapter)
	p.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "http://127.0.0.1:11434/api/tags" {
			return nil, fmt.Errorf("unexpected URL")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"name":"local:latest"}]}`))}, nil
	})
	r, err := p.Run(context.Background(), domain.Request{Model: "local:latest", Prompt: "fixture"}, func(domain.ProviderEvent) {})
	if err != nil || r.Text != "response" || r.Usage.Cached == nil || *r.Usage.Cached != 1 {
		t.Fatalf("result=%+v err=%v", r, err)
	}
}
