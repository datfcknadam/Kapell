package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"slices"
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
			var reviewedID, fingerprint, diffText string
			diffOffset := 0
			project, _, _ := workspace.Locate(session, repo)
			var running chan error
			defer func() {
				if running != nil {
					stop()
					<-running
				}
			}()
			if len(args) > 0 {
				selected = args[0]
				task, err := e.Store.Get(selected)
				if err != nil {
					return err
				}
				if task.Repo != "" {
					project, repo = task.Repo, task.Repo
				} else if task.RepoHint != "" {
					project, repo = task.RepoHint, task.RepoHint
				}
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
				if project != "" {
					tasks = slices.DeleteFunc(tasks, func(t domain.Task) bool {
						return t.Repo != project && t.RepoHint != project && t.ID != selected
					})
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
				frame := buildFrame(tasks, index, view)
				if view == "diff" && reviewedID == selected {
					lines := strings.Split(diffText, "\n")
					var page strings.Builder
					writeLines(&page, strings.Join(lines[diffOffset:], "\n"), 20)
					frame += page.String()
				}
				frame += termText(notice, 240) + "\n> "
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
					case "diff":
						if len(tasks) == 0 {
							continue
						}
						snap, err := taskDiff(cmd, tasks[index])
						if err != nil {
							notice = err.Error()
							continue
						}
						view, reviewedID, fingerprint, diffOffset = "diff", selected, snap.Fingerprint, 0
						diffText = strings.Join(snap.Files, "\n") + "\n" + snap.Diff
						notice = fmt.Sprintf("%d changed files · next/prev to page · full changes in %s", snap.FileCount, tasks[index].Worktree)
					case "next", "prev":
						if view == "diff" && reviewedID == selected {
							if key == "next" && diffOffset+20 <= strings.Count(diffText, "\n") {
								diffOffset += 20
							}
							if key == "prev" {
								diffOffset = max(0, diffOffset-20)
							}
						}
					case "/accept", "/reject":
						if len(tasks) == 0 {
							continue
						}
						outcome, reviewed := "rejected", ""
						if key == "/accept" {
							outcome = "accepted"
							if reviewedID == selected {
								reviewed = fingerprint
							}
						}
						if err := e.Review(session, selected, outcome, reviewed); err != nil {
							notice = err.Error()
						} else {
							notice = "Result " + outcome
						}
					case "/cancel":
						id := active
						if id == "" && len(tasks) > 0 && !tasks[index].Terminal() {
							id = selected
						}
						if id != "" {
							if err := e.Store.Cancel(id); err != nil {
								notice = err.Error()
							} else if active == "" {
								_, err := e.Run(session, id, workflow.Options{})
								if err != nil {
									notice = err.Error()
								}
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
							if model == "" {
								notice = "Use /model chatgpt|codex <slug|auto>"
								continue
							}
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
						if strings.HasPrefix(name, "/") && !slices.Contains([]string{"/ask", "/new", "/send", "/resume"}, name) {
							notice = "Unknown command"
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
						if name == "/resume" {
							if selected == "" || tasks[index].Terminal() {
								notice = "Select an unfinished task."
								continue
							}
							switch arg {
							case "accept":
								opts.AcceptInterrupted = true
							case "retry":
								opts.RetryInterrupted = true
							case "":
							default:
								notice = "Use /resume [accept|retry]"
								continue
							}
						}
						if name == "/ask" || name == "/new" || selected == "" || name != "/resume" && !tasks[index].Automatic {
							prompt := key
							if name == "/ask" || name == "/new" || name == "/send" {
								prompt = arg
							}
							if name == "/ask" && prompt != "" {
								prompt = "Explain this codebase. " + prompt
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
						reviewedID, fingerprint = "", ""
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
		if len(t.Turns) > 0 {
			turn := t.Turns[len(t.Turns)-1]
			line("Mode %s · %s", known(string(turn.Mode)), termText(turn.Reason, 160))
			if n := turn.Eligibility; n != nil {
				line("Native eligible %t · required context complete %t", n.Eligible, n.ContextComplete)
				if len(n.Targets) > 0 {
					line("Targets %s", termText(strings.Join(n.Targets, ", "), 140))
				}
				if b := n.Budget; b != nil {
					line("Input estimate ~%d · local upper bound %d · required %d", b.EstimatedPrompt, b.UpperBound, b.Required)
				}
			}
		}
		if len(t.Escalations) > 0 {
			line("Escalation · %s", termText(t.Escalations[len(t.Escalations)-1].Reason, 160))
		}
		usage := taskMetrics(t)
		line("Provider turns %d · observed input %s · output %s", usage.ProviderTurns, observed(usage.Input), observed(usage.Output))
		if len(t.Decisions) > 0 && t.Decisions[len(t.Decisions)-1].Turn == len(t.Turns) {
			line("Result %s", t.Decisions[len(t.Decisions)-1].Outcome)
		}
		if t.State == "testing" {
			line("Stage tester · local")
		} else {
			line("Stage %s", t.State)
		}
		if len(t.Attempts) > 0 {
			a := t.Attempts[len(t.Attempts)-1]
			line("%s/%s · effort %s · transport %s · %s", a.Provider, termText(known(a.Model), 60), known(a.Effort), known(a.Transport), a.Status)
			if a.ReportedModel != "" && a.ReportedModel != a.Model || a.ReportedEffort != "" && a.ReportedEffort != a.Effort {
				line("Provider reported model %s · effort %s", termText(known(a.ReportedModel), 60), termText(known(a.ReportedEffort), 24))
			}
			line("%s", termText(a.Reason, 160))
			quota := a.QuotaAfter
			if quota == nil || quota.State == "unknown" && len(quota.Windows) == 0 && quota.ResetsAt.IsZero() {
				quota = a.QuotaBefore
			}
			if quota == nil {
				line("Quota unknown")
			} else {
				line("Quota %s · %s", known(quota.State), known(string(quota.Scope)))
				if !quota.ResetsAt.IsZero() {
					line("Reset %s", quota.ResetsAt.Local().Format(time.RFC3339))
				}
				var names []string
				for name := range quota.Windows {
					names = append(names, name)
				}
				slices.Sort(names)
				for _, name := range names {
					window := quota.Windows[name]
					used := "unknown"
					if window.UsedPercent != nil {
						used = fmt.Sprintf("%d%%", *window.UsedPercent)
					}
					reset := "unknown"
					if !window.ResetsAt.IsZero() {
						reset = window.ResetsAt.Local().Format(time.RFC3339)
					}
					line("%s · reported used %s · reset %s", termText(name, 60), used, reset)
				}
			}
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
			for _, run := range t.SelfTests[max(0, len(t.SelfTests)-3):] {
				line("Self tests · passed=%t · %dms · %s", run.Passed, run.DurationMS, termText(run.Digest, 12))
			}
			for i, s := range t.Config.Workflow {
				if r, ok := t.Results[i]; ok && s.Role == "tester" && !r.Skipped {
					line("Step %d  passed=%t", i+1, r.Passed)
					writeLines(&out, r.Text, 5)
				}
			}
		case "diff":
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
	line("\nTask number · result · events · tests · usage · diff · /accept · /reject · /ask <question> · /new <prompt> · /send <prompt> · /resume [accept|retry] · /cancel · /model <provider> <slug|auto> · q")
	return out.String()
}

func known(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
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
