package workflow

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/workspace"
)

func directoryReply(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if len(text) > 1 && (text[0] == '"' || text[0] == '\'') && text[len(text)-1] == text[0] {
		text = text[1 : len(text)-1]
	}
	if strings.ContainsAny(text, "\n\r\x00") {
		return "", false
	}
	return text, filepath.IsAbs(text) || strings.HasPrefix(text, "~/") || strings.HasPrefix(text, "./") || strings.HasPrefix(text, "../")
}

func continuationReply(text string) bool {
	switch strings.ToLower(strings.TrimRight(strings.TrimSpace(text), ".!")) {
	case "продолжи", "продолжай", "продолжи работу", "дальше", "continue", "resume", "continue working":
		return true
	}
	return false
}

// Recover the last project objective when a text-only conversation asked for
// project information. Keep the actual user replies in the conversation history.
func unexecutedProjectObjective(t *domain.Task) string {
	if t.Worktree != "" {
		return ""
	}
	for i := len(t.Turns) - 1; i >= 0; i-- {
		turn := t.Turns[i]
		if turn.Mode != domain.ExecutionFast {
			return ""
		}
		if _, ok := directoryReply(turn.Objective); ok || continuationReply(turn.Objective) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(turn.Objective)) {
		case "ок", "ok", "да", "yes", "хорошо":
			continue
		}
		kind, complexity := localIntent(turn.Objective)
		mode, _ := executionHint(turn.Objective, kind, complexity)
		if mode == domain.ExecutionDirect || mode == domain.ExecutionDeep || repositoryRead(kind) {
			return turn.Objective
		}
		if turn.Classification != nil && turn.Classification.Profile.RequiresContext && router.ProjectReference(turn.Objective) {
			return turn.Objective
		}
		return ""
	}
	return ""
}

func resolveDirectoryReply(ctx context.Context, hint, path string) (string, error) {
	if tail, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, tail)
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(hint, path)
	}
	root, _, err := workspace.LocateProject(ctx, path)
	return root, err
}

func clarifyProjectRequest(ctx context.Context, t *domain.Task, objective string) (string, string, error) {
	prior := unexecutedProjectObjective(t)
	if prior == "" {
		return objective, t.RepoHint, nil
	}
	if path, ok := directoryReply(objective); ok {
		root, err := resolveDirectoryReply(ctx, t.RepoHint, path)
		return prior, root, err
	}
	if continuationReply(objective) {
		// An older text-only route may have accepted the path as chat text
		// without binding the project. Honor that explicit directory now.
		for i := len(t.Turns) - 1; i >= 0; i-- {
			if t.Turns[i].Objective == prior {
				break
			}
			if path, ok := directoryReply(t.Turns[i].Objective); ok {
				root, err := resolveDirectoryReply(ctx, t.RepoHint, path)
				return prior, root, err
			}
		}
		return prior, t.RepoHint, nil
	}
	return objective, t.RepoHint, nil
}
