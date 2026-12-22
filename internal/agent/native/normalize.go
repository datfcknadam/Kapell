package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

// NormalizeGo is called by the local validation engine when task policy allows
// formatting Codex output. It reuses the bounded, rollback-aware file publisher.
func NormalizeGo(ctx context.Context, t *domain.Task, before workspace.Snapshot) (*domain.Normalization, error) {
	record := &domain.Normalization{OriginalDiff: before.Diff, NormalizedDiff: before.Diff,
		OriginalFingerprint: before.Fingerprint, Fingerprint: before.Fingerprint}
	r, err := openRepository(ctx, t.Worktree, before.Files)
	if err != nil {
		return record, err
	}
	defer r.root.Close()
	var edits []fileEdit
	for _, name := range before.Files {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		if err := r.regular(name, false); os.IsNotExist(err) {
			continue // deleting a Go file does not leave anything to format
		} else if err != nil {
			return record, err
		}
		if !editable(name, t.SelfHosting) {
			continue
		}
		f, err := r.editableFile(ctx, name, false)
		if err != nil {
			return record, err
		}
		f.text, err = workspace.FormatGo(name, f.old)
		if err != nil {
			return record, err
		}
		if f.text != f.old {
			edits = append(edits, f)
			record.FormattedFiles = append(record.FormattedFiles, name)
		}
	}
	if len(edits) == 0 {
		return record, nil
	}
	err = r.publish(ctx, edits, func() error {
		current, err := workspace.Changes(ctx, t.Worktree, t.Revision, false, t.DirectoryBaseline)
		if err == nil && current.Fingerprint != before.Fingerprint {
			return errors.New("worktree changed before formatting")
		}
		return err
	}, func() error {
		after, err := workspace.Changes(ctx, t.Worktree, t.Revision, true, t.DirectoryBaseline)
		if err == nil {
			record.NormalizedDiff, record.Fingerprint = after.Diff, after.Fingerprint
		}
		return err
	})
	return record, err
}

func stagedDiff(ctx context.Context, files []fileEdit) (string, error) {
	dir, err := os.MkdirTemp("", "kapell-validation-diff-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	var out strings.Builder
	for _, f := range files {
		a, b := "before/"+f.name, "after/"+f.name
		for name, content := range map[string]string{a: f.old, b: f.text} {
			if f.create && name == a {
				continue
			}
			target := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return "", err
			}
			if err := os.WriteFile(target, []byte(content), 0600); err != nil {
				return "", err
			}
		}
		if f.create {
			a = os.DevNull
		}
		report, err := workspace.Check(ctx, dir, []string{"git", "diff", "--no-index", "--no-ext-diff", "--", a, b})
		if err != nil && !strings.HasPrefix(report, "git: exit status 1\n") {
			return "", fmt.Errorf("cannot record staged edit diff: %w", err)
		}
		_, diff, _ := strings.Cut(report, "\n")
		out.WriteString(diff)
	}
	return workspace.Limit(workspace.Clean(out.String()), 24000), nil
}
