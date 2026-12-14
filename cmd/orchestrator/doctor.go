package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"kapell/configs"
	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

func doctorCommand(policy func() string) *cobra.Command {
	var models []string
	var effort string
	var lifecycle, overhead bool
	cmd := &cobra.Command{Use: "doctor", Short: "Check local dependencies and provider transports", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(models) > 1 {
				return errors.New("choose one model per live diagnostic")
			}
			if (overhead && lifecycle) || ((lifecycle || overhead) && len(models) != 1) {
				return errors.New("choose --session-check or --overhead with exactly one --probe-model value")
			}
			cfg, err := readConfig(policy())
			if errors.Is(err, os.ErrNotExist) && !cmd.Flags().Changed("config") {
				err = yaml.Unmarshal(configs.Default, &cfg)
			}
			if err != nil {
				return errors.New("doctor could not read a valid configuration")
			}
			if len(models) == 1 {
				if err := cfg.Benchmarks.ValidateModel(cfg.Routing, models[0]); err != nil {
					return err
				}
				if effort != "" && (domain.AutomaticEffortLevel(effort) < 0 || domain.AutomaticEffortLevel(effort) > cfg.Routing.EffortLimit()) {
					return errors.New("probe effort exceeds the configured automatic reasoning policy")
				}
				total, configured := 0, 0
				for _, provider := range cfg.Providers {
					if provider.Kind != "codex" {
						continue
					}
					configured++
					total += diagnosticCalls(provider.Transport, lifecycle, overhead)
				}
				if configured == 0 {
					total = diagnosticCalls("exec", lifecycle, overhead)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "Live diagnostic: up to %d inference requests for %s\n", total, models[0])
			}
			dir, err := os.MkdirTemp("", "kapell-doctor-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			ctx := cmd.Context()
			localCtx, stop := context.WithTimeout(ctx, 10*time.Second)
			report := doctorLocal(localCtx, dir)
			stop()

			checks := map[string]any{}
			hasCodex, hasOllama := false, false
			for name, p := range cfg.Providers {
				switch p.Kind {
				case "codex":
					hasCodex = true
					checks[name] = providers.CodexDiagnostics(ctx, p, dir, models, effort, cfg.Routing, lifecycle, overhead)
				case "ollama":
					hasOllama = true
					checks[name] = doctorOllama(ctx, p)
				}
			}
			if !hasCodex {
				checks["default_codex"] = providers.CodexDiagnostics(ctx, domain.ProviderConfig{}, dir, models, effort, cfg.Routing, lifecycle, overhead)
			}
			if !hasOllama {
				checks["default_ollama"] = doctorOllama(ctx, domain.ProviderConfig{Kind: "ollama"})
			}
			report["providers"] = checks
			report["openai_endpoints"] = doctorOpenAI(ctx)
			return printJSON(cmd.OutOrStdout(), report)
		}}
	cmd.Flags().StringSliceVar(&models, "probe-model", nil, "run a real Codex turn with one explicit model")
	cmd.Flags().StringVar(&effort, "effort", "", "reasoning effort for live model probes")
	cmd.Flags().BoolVar(&overhead, "overhead", false, "compare empty, minimal, context, and session modes with live Codex")
	cmd.Flags().BoolVar(&lifecycle, "session-check", false, "cancel an additional turn and resume the session (one probe model)")
	return cmd
}

func diagnosticCalls(transport string, lifecycle, overhead bool) int {
	switch {
	case overhead && transport == "app-server":
		return 9
	case overhead:
		return 7
	case lifecycle:
		return 3
	default:
		return 1
	}
}

func doctorLocal(ctx context.Context, dir string) map[string]any {
	result := map[string]any{
		"os": runtime.GOOS, "arch": runtime.GOARCH,
		"codex_sandbox_indicator_set":      os.Getenv("CODEX_SANDBOX") != "",
		"codex_network_disabled_indicator": os.Getenv("CODEX_SANDBOX_NETWORK_DISABLED") == "1",
		"codex_session_indicator_set":      os.Getenv("CODEX_SESSION_ID") != "",
		"git_worktree":                     false,
	}
	// The current executable exits after parsing the built-in help flag.
	executable, err := os.Executable()
	result["subprocess"] = err == nil && workspace.Command(ctx, executable, "--help").Run() == nil
	_, err = exec.LookPath("git")
	result["git"] = err == nil
	if err == nil {
		cwd, cwdErr := os.Getwd()
		if cwdErr == nil {
			_, head, err := workspace.Locate(ctx, cwd)
			result["cwd_git_head"] = err == nil && head != ""
		}
		if _, err := workspace.Git(ctx, dir, "init", "-q"); err == nil {
			if _, err := workspace.Git(ctx, dir, "-c", "user.name=Kapell", "-c", "user.email=doctor@example.invalid",
				"commit", "-qm", "doctor", "--allow-empty"); err == nil {
				_, err = workspace.Git(ctx, dir, "worktree", "add", "-q", "--detach", filepath.Join(dir, "tree"), "HEAD")
				result["git_worktree"] = err == nil
			}
		}
	}
	db, err := storage.Open(dir)
	if err == nil {
		_, err = db.List()
		_ = db.Close()
	}
	result["sqlite"] = err == nil
	return result
}

func doctorOllama(ctx context.Context, cfg domain.ProviderConfig) map[string]any {
	cfg.Models = nil // Probe the server even when routing uses static model overrides.
	registry, err := providers.Registry(map[string]domain.ProviderConfig{"ollama": cfg})
	if err != nil {
		return map[string]any{"status": "invalid configuration"}
	}
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	models, err := registry["ollama"].Models(ctx)
	if err != nil {
		return map[string]any{"status": "unreachable"}
	}
	return map[string]any{"status": "reachable", "installed_models": models}
}

func doctorOpenAI(ctx context.Context) map[string]any {
	type endpoint struct{ name, method, url, body string }
	probes := []endpoint{
		{"siwc_discovery", http.MethodGet, "https://auth.openai.com/.well-known/openid-configuration", ""},
		{"siwc_jwks", http.MethodGet, "https://auth.openai.com/.well-known/jwks.json", ""},
		{"models", http.MethodGet, "https://api.openai.com/v1/models", ""},
		{"responses", http.MethodPost, "https://api.openai.com/v1/responses", "{}"},
	}
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	results := make([]map[string]any, len(probes))
	var wg sync.WaitGroup
	for i, probe := range probes {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(ctx, probe.method, probe.url, strings.NewReader(probe.body))
			if err != nil {
				results[i] = map[string]any{"status": "invalid request"}
				return
			}
			if probe.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			res, err := client.Do(req)
			if err != nil {
				results[i] = map[string]any{"status": "unreachable"}
				return
			}
			res.Body.Close()
			results[i] = map[string]any{"status": "http response", "http_status": res.StatusCode}
		})
	}
	wg.Wait()
	report := make(map[string]any, len(probes))
	for i, probe := range probes {
		report[probe.name] = results[i]
	}
	return report
}
