package native

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"kapell/internal/workspace"
)

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]{1,6})(?:,([0-9]{1,6}))? \+([0-9]{1,6})(?:,([0-9]{1,6}))? @@(?: .*)?$`)
var indexHeader = regexp.MustCompile(`^index [0-9a-f]{4,64}\.\.[0-9a-f]{4,64}(?: 100644)?$`)

func editable(name string, self bool) bool {
	if !safePath(name) || workspace.Clean(name) != name || (self && !workspace.SelfPathAllowed(name)) {
		return false
	}
	for item := range strings.SplitSeq(strings.ToLower(name), "/") {
		switch item {
		case "auth", "authorization", "sandbox", "security", "policies", "policy", "permissions", "ci", "vendor":
			return false
		}
	}
	base := strings.ToLower(path.Base(name))
	switch base {
	case "agents.md", "config.yaml", "config.yml", "package.json", "go.mod", "go.sum", "go.work", "dockerfile", "makefile":
		return false
	}
	switch path.Ext(base) {
	case ".go", ".md", ".txt", ".yaml", ".yml", ".json", ".toml", ".py", ".js", ".ts", ".java", ".kt", ".rs", ".c", ".h", ".css", ".html":
		return !strings.HasSuffix(base, ".lock.json")
	}
	return false
}

func (r *repository) apply(ctx context.Context, revision, fingerprint, patch string, modified []string, maxFiles int, self bool) ([]string, error) {
	if len(patch) > 32768 || !strings.HasSuffix(patch, "\n") || strings.ContainsAny(patch, "\x00\r") {
		return nil, errors.New("patch must be a bounded newline-terminated Git diff")
	}
	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	var touched []string
	for i := 0; i < len(lines); {
		fields := strings.Split(lines[i], " ")
		if len(fields) != 4 || fields[0] != "diff" || fields[1] != "--git" || !strings.HasPrefix(fields[2], "a/") {
			return nil, errors.New("expected a Git diff file header")
		}
		name := strings.TrimPrefix(fields[2], "a/")
		if fields[3] != "b/"+name || !editable(name, self) || slices.Contains(touched, name) {
			return nil, fmt.Errorf("unauthorized or duplicate patch path %q", name)
		}
		touched = append(touched, name)
		union := append(slices.Clone(modified), touched...)
		slices.Sort(union)
		if len(slices.Compact(union)) > maxFiles {
			return nil, errors.New("changed-file budget exhausted")
		}
		i++
		newFile := i < len(lines) && lines[i] == "new file mode 100644"
		if newFile {
			i++
		}
		if i < len(lines) && indexHeader.MatchString(lines[i]) {
			i++
		}
		if err := r.regular(name, newFile); err != nil {
			return nil, err
		}
		oldHeader := "--- a/" + name
		var old []string
		if newFile {
			oldHeader = "--- /dev/null"
			_, err := workspace.Git(ctx, r.dir, "check-ignore", "--quiet", "--", name)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return nil, fmt.Errorf("cannot add ignored or unverified file %q", name)
			}
		} else {
			src, err := r.read(name)
			if err != nil {
				return nil, err
			}
			if src != "" && !strings.HasSuffix(src, "\n") {
				return nil, errors.New("patch base has no final newline")
			}
			if src != "" {
				old = strings.Split(strings.TrimSuffix(src, "\n"), "\n")
			}
		}
		if i+2 >= len(lines) || lines[i] != oldHeader || lines[i+1] != "+++ b/"+name {
			return nil, errors.New("invalid diff paths")
		}
		i += 2
		oldEnd, delta, hunks := 0, 0, 0
		for i < len(lines) && strings.HasPrefix(lines[i], "@@ ") {
			m := hunkHeader.FindStringSubmatch(lines[i])
			if m == nil {
				return nil, errors.New("invalid hunk header")
			}
			parse := func(n string) int {
				if n == "" {
					return 1
				}
				v, _ := strconv.Atoi(n)
				return v
			}
			oldStart, oldCount, newStart, newCount := parse(m[1]), parse(m[2]), parse(m[3]), parse(m[4])
			oldPos, newPos := oldStart, newStart
			if oldCount > 0 {
				oldPos--
			}
			if newCount > 0 {
				newPos--
			}
			if oldPos < oldEnd || oldPos+oldCount > len(old) || newPos != oldPos+delta {
				return nil, errors.New("hunk coordinates differ from the current file")
			}
			i++
			oldUsed, newUsed, contextLines := 0, 0, 0
			for i < len(lines) && (oldUsed < oldCount || newUsed < newCount) {
				line := lines[i]
				if line == "" {
					return nil, errors.New("missing diff line prefix")
				}
				switch line[0] {
				case ' ', '-':
					if oldUsed >= oldCount || old[oldPos+oldUsed] != line[1:] {
						return nil, errors.New("hunk preimage differs at its declared line")
					}
					oldUsed++
					if line[0] == ' ' {
						newUsed++
						contextLines++
					}
				case '+':
					newUsed++
				default:
					return nil, errors.New("invalid diff line")
				}
				if newUsed > newCount {
					return nil, errors.New("hunk length differs from its header")
				}
				i++
			}
			if oldUsed != oldCount || newUsed != newCount || (!newFile && len(old) > 0 && contextLines == 0) {
				return nil, errors.New("incomplete or context-free hunk")
			}
			oldEnd, delta = oldPos+oldCount, delta+newCount-oldCount
			hunks++
		}
		if hunks == 0 {
			return nil, errors.New("diff file has no hunks")
		}
	}
	check := func() error {
		snap, err := workspace.Changes(ctx, r.dir, revision, false)
		if err != nil {
			return err
		}
		if snap.Fingerprint != fingerprint {
			return errors.New("worktree changed since context was collected")
		}
		return nil
	}
	if err := check(); err != nil {
		return nil, err
	}
	if _, err := workspace.GitInput(ctx, r.dir, strings.NewReader(patch), "apply", "--check", "--whitespace=nowarn", "-"); err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	if _, err := workspace.GitInput(ctx, r.dir, strings.NewReader(patch), "apply", "--whitespace=nowarn", "-"); err != nil {
		return nil, err
	}
	return touched, nil
}
