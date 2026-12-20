package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"
	"kapell/internal/workflow"
)

const optimizationCheckInterval = time.Hour

func backgroundOptimizationCommand(state stateCommand, policy func() string) *cobra.Command {
	c := &cobra.Command{Use: "background", Short: "Schedule bounded optimization while Kapell is closed"}
	var tickInterval, startInterval time.Duration
	tick := &cobra.Command{Use: "tick", Short: "Perform one scheduled optimization check", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			result, err := e.OptimizeBackground(cmd.Context(), cfg, tickInterval)
			return errors.Join(err, printJSON(cmd.OutOrStdout(), result))
		})}
	tick.Flags().DurationVar(&tickInterval, "advisor-interval", 0, "minimum elapsed time between background advisor reservations; zero disables inference")
	start := &cobra.Command{Use: "start", Short: "Install and start the macOS user LaunchAgent", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			if startInterval < 0 || (startInterval > 0 && startInterval < 24*time.Hour) {
				return errors.New("advisor interval must be zero or at least 24h")
			}
			if _, err := readAutoConfig(policy(), cmd.Flags().Changed("config")); err != nil {
				return err
			}
			agent, err := newOptimizationAgent(e.Dir)
			if err != nil {
				return err
			}
			binary, err := os.Executable()
			if err != nil {
				return err
			}
			args := []string{binary, "--state-dir", e.Dir}
			if cmd.Flags().Changed("config") {
				path, err := filepath.Abs(policy())
				if err != nil {
					return err
				}
				args = append(args, "--config", path)
			}
			args = append(args, "self", "optimize", "background", "tick", "--advisor-interval", startInterval.String())
			if err := agent.start(cmd.Context(), args); err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"scheduled": true, "check_interval": optimizationCheckInterval.String(), "advisor_interval": startInterval.String()})
		})}
	start.Flags().DurationVar(&startInterval, "advisor-interval", 0, "authorize one background advisor per interval (minimum 24h); zero is local-only")
	stop := &cobra.Command{Use: "stop", Short: "Unload the background schedule", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			agent, err := newOptimizationAgent(e.Dir)
			if err != nil {
				return err
			}
			if err := agent.stop(cmd.Context()); err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), map[string]bool{"scheduled": false})
		})}
	status := &cobra.Command{Use: "status", Short: "Show the schedule, last check and last reserved advisor", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			check, err := e.Store.OptimizationBackgroundCheck()
			if err != nil {
				return err
			}
			last, err := e.Store.LastBackgroundAdvisor()
			if err != nil {
				return err
			}
			result := map[string]any{}
			if !check.CheckedAt.IsZero() {
				result["last_check"] = check
			}
			if !last.IsZero() {
				result["last_advisor_reservation"] = last
			}
			if runtime.GOOS == "darwin" {
				agent, err := newOptimizationAgent(e.Dir)
				if err != nil {
					return err
				}
				loaded, err := agent.loaded(cmd.Context())
				if err != nil {
					return err
				}
				result["scheduled"] = loaded
				result["check_interval"] = optimizationCheckInterval.String()
				interval, err := agent.advisorInterval(cmd.Context())
				if err != nil {
					return err
				}
				if interval != "" {
					result["advisor_interval"] = interval
					if duration, err := time.ParseDuration(interval); err == nil && duration > 0 && !last.IsZero() {
						result["next_advisor_eligible_at"] = last.Add(duration)
					}
				}
			}
			return printJSON(cmd.OutOrStdout(), result)
		})}
	c.AddCommand(tick, start, stop, status)
	return c
}

type optimizationAgent struct {
	label  string
	domain string
	path   string
}

func newOptimizationAgent(stateDir string) (optimizationAgent, error) {
	if runtime.GOOS != "darwin" {
		return optimizationAgent{}, errors.New("background scheduling uses macOS LaunchAgents; use background tick with your local scheduler")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return optimizationAgent{}, err
	}
	digest := sha256.Sum256([]byte(stateDir))
	label := fmt.Sprintf("com.kapell.optimize.%x", digest[:8])
	return optimizationAgent{label: label, domain: fmt.Sprintf("gui/%d", os.Getuid()), path: filepath.Join(home, "Library", "LaunchAgents", label+".plist")}, nil
}

func (a optimizationAgent) target() string { return a.domain + "/" + a.label }

func (a optimizationAgent) loaded(ctx context.Context) (bool, error) {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", "print", a.target()).CombinedOutput()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 113 && bytes.Contains(out, []byte("Could not find service")) {
		return false, nil
	}
	return false, fmt.Errorf("launchctl print: %w: %s", err, bytes.TrimSpace(out))
}

func launchctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w: %s", args[0], err, bytes.TrimSpace(out))
	}
	return nil
}

func optimizationPlist(label string, args []string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>`)
	_ = xml.EscapeText(&buf, []byte(label))
	buf.WriteString("</string><key>ProgramArguments</key><array>")
	for _, arg := range args {
		buf.WriteString("<string>")
		_ = xml.EscapeText(&buf, []byte(arg))
		buf.WriteString("</string>")
	}
	fmt.Fprintf(&buf, "</array><key>RunAtLoad</key><true/><key>StartInterval</key><integer>%d</integer>", int(optimizationCheckInterval.Seconds()))
	buf.WriteString("<key>ProcessType</key><string>Background</string></dict></plist>\n")
	return buf.Bytes()
}

func (a optimizationAgent) start(ctx context.Context, args []string) error {
	if err := os.MkdirAll(filepath.Dir(a.path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(a.path), ".kapell-optimize-*.plist")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(optimizationPlist(a.label, args))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	loaded, err := a.loaded(ctx)
	if err != nil {
		return err
	}
	if loaded {
		if err := launchctl(ctx, "bootout", a.target()); err != nil {
			return err
		}
	}
	if err := os.Rename(file.Name(), a.path); err != nil {
		return err
	}
	return launchctl(ctx, "bootstrap", a.domain, a.path)
}

func (a optimizationAgent) stop(ctx context.Context) error {
	loaded, err := a.loaded(ctx)
	if err != nil {
		return err
	}
	if loaded {
		if err := launchctl(ctx, "bootout", a.target()); err != nil {
			return err
		}
	}
	if err := os.Remove(a.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (a optimizationAgent) advisorInterval(ctx context.Context) (string, error) {
	if _, err := os.Stat(a.path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "ProgramArguments", "json", "-o", "-", a.path).Output()
	if err != nil {
		return "", err
	}
	var args []string
	if err := json.Unmarshal(out, &args); err != nil {
		return "", err
	}
	for i, arg := range args {
		if arg == "--advisor-interval" && i+1 < len(args) {
			return args[i+1], nil
		}
	}
	return "", errors.New("background schedule has no advisor interval")
}
