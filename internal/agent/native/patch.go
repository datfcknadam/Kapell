package native

import (
	"context"
	"errors"
	"fmt"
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
	case "agents.md", "contributing.md", "config.yaml", "config.yml", "package.json", "go.mod", "go.sum", "go.work", "go.work.sum",
		"dockerfile", "makefile", "cmakelists.txt", "cargo.toml", "pyproject.toml", "requirements.txt", "pipfile", "pom.xml",
		"build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts", "gradle.properties", "gemfile", "composer.json",
		"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "pubspec.yaml", "packages.config":
		return false
	}
	return !strings.HasSuffix(base, ".lock") && !strings.HasSuffix(base, ".lock.json")
}

func (r *repository) planPatch(ctx context.Context, patch string, modified []string, maxFiles int, self bool) ([]fileEdit, error) {
	if len(patch) > 32768 || !workspace.IsText(patch) || !strings.HasSuffix(patch, "\n") || strings.ContainsRune(patch, '\r') {
		return nil, errors.New("patch must be a bounded newline-terminated Git diff")
	}
	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	var touched []string
	var files []fileEdit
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
		f, err := r.editableFile(ctx, name, newFile)
		if err != nil {
			return nil, err
		}
		oldHeader := "--- a/" + name
		var old, after []string
		if newFile {
			oldHeader = "--- /dev/null"
		} else if f.old != "" {
			if !strings.HasSuffix(f.old, "\n") {
				return nil, errors.New("patch base has no final newline")
			}
			old = strings.Split(strings.TrimSuffix(f.old, "\n"), "\n")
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
			after = append(after, old[oldEnd:oldPos]...)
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
						after = append(after, line[1:])
					}
				case '+':
					newUsed++
					after = append(after, line[1:])
				default:
					return nil, errors.New("invalid diff line")
				}
				if newUsed > newCount {
					return nil, errors.New("hunk length differs from its header")
				}
				i++
			}
			if oldUsed != oldCount || newUsed != newCount || (!newFile && len(old) > 0 && contextLines == 0) {
				return nil, fmt.Errorf("%s hunk %d: consumed old/new lines %d/%d, expected %d/%d; context lines %d", name, hunks+1, oldUsed, newUsed, oldCount, newCount, contextLines)
			}
			oldEnd, delta = oldPos+oldCount, delta+newCount-oldCount
			hunks++
		}
		if hunks == 0 {
			return nil, errors.New("diff file has no hunks")
		}
		after = append(after, old[oldEnd:]...)
		if len(after) > 0 {
			f.text = strings.Join(after, "\n") + "\n"
		}
		files = append(files, f)
	}
	if _, err := workspace.GitInput(ctx, r.dir, strings.NewReader(patch), "apply", "--check", "--whitespace=nowarn", "-"); err != nil {
		return nil, err
	}
	return files, nil
}
