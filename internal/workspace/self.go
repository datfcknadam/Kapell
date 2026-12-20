package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// IsKapell identifies the original source at the pinned revision.
func IsKapell(ctx context.Context, dir, revision string) (bool, error) {
	if revision == DirectoryRevision {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return false, err
		}
		defer root.Close()
		if !regularContextFile(root, "go.mod") {
			return false, nil
		}
		module, err := root.ReadFile("go.mod")
		return strings.HasPrefix(strings.TrimSpace(string(module)), "module kapell\n"), err
	}
	file, err := Git(ctx, dir, "ls-tree", "--name-only", revision, "--", "go.mod")
	if err != nil || strings.TrimSpace(file) == "" {
		return false, err
	}
	module, err := Git(ctx, dir, "show", revision+":go.mod")
	return strings.HasPrefix(strings.TrimSpace(module), "module kapell\n"), err
}

// SelfChanges permits routine UI, test and documentation edits. Runtime policy
// changes must go through a separately approved developer change and release.
func SelfChanges(ctx context.Context, dir, revision string) error {
	if revision == DirectoryRevision {
		snap, err := Changes(ctx, dir, revision, false)
		if err != nil {
			return err
		}
		if snap.FileCount != len(snap.Files) {
			return fmt.Errorf("self-hosting changes to protected files require separate approval")
		}
		for _, name := range snap.Files {
			if !SelfPathAllowed(name) {
				return fmt.Errorf("self-hosting changes to %q require separate approval", name)
			}
		}
		return nil
	}
	changed, err := Git(ctx, dir, "diff", "--name-only", "--no-renames", "-z", revision, "--")
	if err != nil {
		return err
	}
	ignored, err := Git(ctx, dir, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	if ignored != "" {
		return fmt.Errorf("self-hosting worktree contains ignored files")
	}
	untracked, err := Git(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	for _, name := range append(paths(changed), paths(untracked)...) {
		if !SelfPathAllowed(name) {
			return fmt.Errorf("self-hosting changes to %q require separate approval", name)
		}
		info, err := os.Lstat(filepath.Join(dir, name))
		if !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular()) {
			return fmt.Errorf("self-hosting requires regular files: %q", name)
		}
	}
	return nil
}

func SelfPathAllowed(name string) bool {
	return name == "cmd/orchestrator/tui.go" ||
		strings.HasPrefix(name, "docs/") && strings.HasSuffix(name, ".md") ||
		strings.HasPrefix(name, "cmd/orchestrator/") && strings.HasSuffix(name, "_test.go")
}
