package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"kapell/internal/domain"
	"kapell/internal/workflow"
	"kapell/internal/workspace"
)

func tuiCommand(state stateCommand, policy func() string) *cobra.Command {
	var repo string
	c := &cobra.Command{Use: "tui [task-id]", Short: "Open the interactive workflow monitor", Args: cobra.MaximumNArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			session, stop := context.WithCancel(cmd.Context())
			defer stop()
			var selected, active, notice string
			var models workflow.ModelOverride
			var running chan error
			defer func() {
				if running != nil {
					_ = e.Store.Cancel(active)
					stop()
					<-running
				}
			}()
			if len(args) > 0 {
				selected = args[0]
			}
			commands := make(chan string)
			go func() {
				defer close(commands)
				s := bufio.NewScanner(cmd.InOrStdin())
				for s.Scan() {
					select {
					case commands <- strings.TrimSpace(s.Text()):
					case <-session.Done():
						return
					}
				}
			}()
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			out := cmd.OutOrStdout()
			dirty, last := true, ""
			view := "events"
			for {
				tasks, err := e.Store.List()
				if err != nil {
					return err
				}
				index := 0
				for i, t := range tasks {
					if t.ID == selected {
						index = i
						break
					}
				}
				if len(tasks) > 0 {
					selected = tasks[index].ID
				}
				frame := buildFrame(tasks, index, view) + termText(notice, 240) + "\n> "
				if dirty || frame != last {
					fmt.Fprint(out, "\x1b[2J\x1b[H", frame)
					last, dirty = frame, false
				}
				select {
				case <-session.Done():
					return nil
				case <-ticker.C:
				case err := <-running:
					running, active = nil, ""
					notice = ""
					if err != nil {
						notice = err.Error()
					}
				case key, ok := <-commands:
					if !ok || key == "q" || key == "quit" {
						return nil
					}
					switch key {
					case "events", "tests", "usage", "result":
						view = key
					case "/cancel":
						id := active
						if id == "" && len(tasks) > 0 && !tasks[index].Terminal() {
							id = selected
						}
						if id != "" {
							if err := e.Store.Cancel(id); err != nil {
								notice = err.Error()
							}
						}
					default:
						number, err := strconv.Atoi(key)
						if err == nil && number > 0 && number <= len(tasks) {
							selected = tasks[number-1].ID
							continue
						}
						name, arg, _ := strings.Cut(key, " ")
						arg = strings.TrimSpace(arg)
						switch name {
						case "/model":
							provider, model, _ := strings.Cut(arg, " ")
							model = strings.TrimSpace(model)
							if model == "auto" {
								model = ""
							}
							switch provider {
							case "chatgpt":
								models.ChatGPT = model
							case "codex":
								models.Codex = model
							default:
								notice = "Use /model chatgpt|codex <slug|auto>"
								continue
							}
							notice = "Model override updated"
							continue
						}
						if key == "" {
							continue
						}
						if running != nil {
							notice = "A task is running. Use /cancel to stop it."
							continue
						}
						opts := workflow.Options{Models: models}
						if name == "/resume" && selected == "" {
							continue
						}
						if name == "/new" || selected == "" || name != "/resume" && !tasks[index].Automatic {
							prompt := key
							if name == "/new" || name == "/send" {
								prompt = arg
							}
							cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
							if err != nil {
								notice = err.Error()
								continue
							}
							t, err := e.NewAuto(session, repo, prompt, cfg, models)
							if err != nil {
								notice = err.Error()
								continue
							}
							selected = t.ID
						} else if name != "/resume" {
							opts.FollowUp = key
							if name == "/send" {
								opts.FollowUp = arg
							}
							if opts.FollowUp == "" {
								continue
							}
						}
						active = selected
						running = make(chan error, 1)
						notice, view = "Running", "result"
						taskEngine := e
						taskEngine.Log = nil
						go func(id string, opts workflow.Options, done chan<- error) {
							_, err := taskEngine.Run(session, id, opts)
							done <- err
						}(active, opts, running)
					}
					dirty = true
				}
			}
		})}
	c.Flags().StringVar(&repo, "repo", ".", "target Git repository for new tasks")
	return c
}

func buildFrame(tasks []domain.Task, index int, view string) string {
	var out strings.Builder
	line := func(format string, values ...any) { fmt.Fprintf(&out, format+"\n", values...) }
	line("Kapell")
	for i, t := range tasks {
		if i >= 12 && i != index {
			continue
		}
		marker := " "
		if i == index {
			marker = ">"
		}
		line("%s %2d  %-18s  %s", marker, i+1, t.State, termText(workspace.Clean(t.Handoff.Objective), 85))
	}
	line("")
	if len(tasks) > 0 {
		t := tasks[index]
		line("%s  %d/%d steps", t.ID, len(t.Results), len(t.Config.Workflow))
		line("%s", termText(t.Message, 160))
		if t.State == "testing" {
			line("tester  local")
		} else if len(t.Attempts) > 0 {
			a := t.Attempts[len(t.Attempts)-1]
			line("%s  %s/%s  %s", t.Config.Workflow[a.Step].Role, a.Provider, termText(a.Model, 60), a.Status)
			line("%s", termText(a.Reason, 160))
		}
		line("")
		switch view {
		case "result":
			for i := len(t.Config.Workflow) - 1; i >= 0; i-- {
				r, ok := t.Results[i]
				if ok && !r.Skipped && t.Config.Workflow[i].Role != "tester" {
					writeLines(&out, r.Text, 16)
					break
				}
			}
		case "tests":
			for i, s := range t.Config.Workflow {
				if r, ok := t.Results[i]; ok && s.Role == "tester" && !r.Skipped {
					line("Step %d  passed=%t", i+1, r.Passed)
					writeLines(&out, r.Text, 5)
				}
			}
		case "usage":
			for _, a := range t.Attempts[max(0, len(t.Attempts)-10):] {
				line("%s  %s  in %s  out %s  cache %s  reasoning %s  %dms", a.Provider, termText(a.Model, 60), observed(a.Usage.Input), observed(a.Usage.Output), observed(a.Usage.Cached), observed(a.Usage.Reasoning), a.DurationMS)
			}
			if t.Config.AllowPaid {
				line("Task API budget %d µUSD", t.Config.Budget)
			}
		default:
			for _, ev := range t.Events[max(0, len(t.Events)-10):] {
				line("%s  %s", ev.At.Format("15:04:05"), termText(ev.Message, 160))
			}
		}
	}
	line("\nTask number · result · events · tests · usage · /new <prompt> · /send <prompt> · /resume · /cancel · /model <provider> <slug|auto> · q")
	return out.String()
}

func observed(value *int64) string {
	if value == nil {
		return "unknown"
	}
	return strconv.FormatInt(*value, 10)
}

func termText(s string, size int) string {
	return workspace.Limit(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s), size)
}

func writeLines(out io.Writer, text string, maxLines int) {
	lines := strings.Split(text, "\n")
	for _, line := range lines[:min(maxLines, len(lines))] {
		fmt.Fprintln(out, termText(line, 160))
	}
}
