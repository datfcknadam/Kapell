package workspace

// R20.1 retrieval is retained only as a reproducible offline benchmark baseline.
import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

func legacyRelevant(ctx context.Context, dir string) ([]string, error) {
	var list []string
	if rg, err := exec.LookPath("rg"); err == nil {
		cmd := Command(ctx, rg, "--files", "--hidden", "-0", "-g", "!.git")
		cmd.Dir, cmd.Env = dir, Env(false)
		out := bounded{remaining: 2 << 20}
		cmd.Stdout = &out
		if cmd.Run() == nil && !out.truncated {
			list = paths(out.buf.String())
		}
	}
	if list == nil {
		s, err := Git(ctx, dir, "ls-files", "-z")
		if err != nil {
			return nil, err
		}
		list = paths(s)
	}
	list = slices.DeleteFunc(list, func(path string) bool { return Sensitive(path) || !utf8.ValidString(path) })
	slices.Sort(list)
	return list[:min(len(list), 100)], nil
}

// ContextSnippets reads a bounded selection of source files relevant to a text stage.
type legacySnippetCache map[string]cachedSnippet

type cachedSnippet struct {
	version string
	value   string
}

var symbolWord = regexp.MustCompile(`\b[A-Z][A-Za-z0-9_]{2,63}\b|\b[A-Za-z][A-Za-z0-9_]+_[A-Za-z0-9_]+\b`)

// SymbolFiles searches tracked files already admitted to the context file list.
// Patterns come from user requests and are passed to Git as literal strings.
func legacySymbolFiles(ctx context.Context, dir string, files []string, requests ...string) []string {
	if len(files) == 0 {
		return nil
	}
	var words []string
	for _, request := range requests {
		for _, match := range symbolWord.FindAllStringIndex(request, 12) {
			// A capitalized sentence opener is usually prose.
			if match[0] == 0 && !strings.Contains(request[match[0]:match[1]], "_") {
				continue
			}
			word := request[match[0]:match[1]]
			if !slices.Contains(words, word) {
				words = append(words, word)
			}
		}
	}
	if len(words) == 0 {
		return nil
	}
	args := []string{"grep", "-l", "-z", "-I", "-F", "-w", "--no-textconv"}
	for _, word := range words[:min(len(words), 6)] {
		args = append(args, "-e", word)
	}
	args = append(args, "--")
	for _, file := range files {
		args = append(args, ":(literal)"+file)
	}
	raw, err := git(ctx, dir, 32<<10, args...)
	if err != nil {
		return nil
	}
	matches := paths(raw)
	return matches[:min(len(matches), 6)]
}

func (cache legacySnippetCache) ContextSnippets(ctx context.Context, dir, objective, revision string, snap Snapshot, paths, matched []string, budget int, architecture bool) map[string]string {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	objective = strings.ToLower(objective)
	result := make(map[string]string)
	for _, path := range paths {
		if ctx.Err() != nil || budget <= 0 || len(result) == 6 {
			break
		}
		base := strings.ToLower(filepath.Base(path))
		switch filepath.Ext(base) {
		case ".go", ".rs", ".kt", ".java", ".py", ".js", ".jsx", ".ts", ".tsx", ".md", ".mod", ".css", ".html":
		default:
			continue
		}
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		if !slices.Contains(matched, path) && !strings.Contains(objective, base) &&
			!(architecture && (base == "readme.md" || base == "agents.md" || base == "go.mod" || base == "architecture.md" ||
				(len(stem) >= 5 && strings.Contains(objective, stem)))) {
			continue
		}
		version := revision + ":" + snap.Digests[path]
		if cached, ok := cache[path]; ok && cached.version == version {
			value := Limit(cached.value, budget)
			result[path] = value
			budget -= len(value) + len(path)
			continue
		}
		info, err := root.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		f, err := root.Open(path)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, 1400))
		f.Close()
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		clean := Clean(string(data))
		if cache != nil {
			cache[path] = cachedSnippet{version: version, value: clean}
		}
		value := Limit(clean, budget)
		result[path] = value
		budget -= len(value) + len(path)
	}
	return result
}
