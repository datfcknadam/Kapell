package workspace

import (
	"context"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"strings"
)

// FormatGo is the deterministic Go postprocessor shared by both harnesses.
func FormatGo(name, source string) (string, error) {
	out, err := format.Source([]byte(source))
	if err != nil {
		return "", fmt.Errorf("%s: gofmt: %w", name, err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), name, out, parser.SkipObjectResolution); err != nil {
		return "", fmt.Errorf("%s: Go syntax: %w", name, err)
	}
	return string(out), nil
}

// CheckDiff covers the tracked diff and regular, non-sensitive new files.
func CheckDiff(ctx context.Context, dir, revision string) error {
	if revision == DirectoryRevision {
		return checkDirectoryDiff(ctx, dir)
	}
	if _, err := Git(ctx, dir, "diff", "--check", "--no-ext-diff", revision, "--"); err != nil {
		return fmt.Errorf("git diff --check: %w", err)
	}
	out, err := Git(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range paths(out) {
		if Sensitive(name) || RuntimeTempPath(name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("git diff --check requires a regular new file: %q", name)
		}
		report, err := Check(ctx, dir, []string{"git", "-c", "core.hooksPath=" + os.DevNull, "diff", "--no-index",
			"--no-ext-diff", "--check", "--", os.DevNull, name})
		if err != nil && report != "git: exit status 1\n" {
			// git may print the offending source line. Preserve its location only.
			lines := strings.Split(report, "\n")
			return fmt.Errorf("%s: git diff --check: %s", name, strings.Join(lines[:min(2, len(lines))], " "))
		}
	}
	return nil
}
