package workspace

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ContextQuery describes local evidence needed by a task. It does not grant
// capabilities or authorize edits. A zero Bytes budget selects metadata only.
type ContextQuery struct {
	Objective, Previous string
	Revision            string // optional pinned-tree metadata for classification before worktree creation
	Changed             []string
	Architecture        bool
	Directory           bool
	Bytes, MaxFiles     int
}

type ContextCandidate struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Score  int    `json:"score"`
}

type ContextSelection struct {
	Files         []ContextCandidate `json:"files"`
	Snippets      map[string]string  `json:"snippets,omitempty"`
	SnippetBytes  int                `json:"snippet_bytes"`
	ListedFiles   int                `json:"listed_files"`
	SearchLimited bool               `json:"search_limited,omitempty"`
}

var contextWord = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,63}`)
var contextStop = strings.Fields("the and for from with what where which how why when this that these those about explain find show locate define declared declaration function method file code source project repository implement fix add update change make return test tests please use need must should only preserve current previous error does not into name named called review architecture module package")

func contextTerms(text string) []string {
	var terms []string
	for _, word := range contextWord.FindAllString(text, 64) {
		if !slices.Contains(contextStop, strings.ToLower(word)) && !slices.Contains(terms, word) {
			terms = append(terms, word)
		}
	}
	return terms[:min(len(terms), 12)]
}

func declarationPattern(terms []string) string {
	return `^[[:space:]]*((export|public|private|static|async|pub)[[:space:]]+)*(func|def|class|type|interface|struct|enum|function|fun|fn|const|var|let)[[:space:]]+(\([^)]*\)[[:space:]]+)?(` + strings.Join(terms, "|") + `)([^[:alnum:]_]|$)`
}

func contextGrep(ctx context.Context, dir, revision string, terms []string, declarations bool) []string {
	if len(terms) == 0 || ctx.Err() != nil {
		return nil
	}
	args := []string{"grep", "-l", "-z", "-I", "--no-textconv"}
	if revision == "" {
		args = append(args, "--untracked", "--exclude-standard")
	}
	if declarations {
		args = append(args, "-E", "-e", declarationPattern(terms))
	} else {
		args = append(args, "-F", "-w", "-i")
		for _, term := range terms {
			args = append(args, "-e", term)
		}
	}
	if revision != "" {
		args = append(args, revision)
	}
	raw, err := git(ctx, dir, 2<<20, append(args, "--")...)
	if err != nil {
		return nil
	}
	matches := paths(raw)
	if revision != "" {
		for i, match := range matches {
			matches[i] = strings.TrimPrefix(match, revision+":")
		}
	}
	return matches
}

func contextPath(name string) bool {
	return name != "" && utf8.ValidString(name) && path.Clean(name) == name && !strings.HasPrefix(name, "../") &&
		!strings.HasPrefix(name, "/") && !strings.ContainsFunc(name, unicode.IsControl) && !Sensitive(name) && Clean(name) == name
}

func mentionedPath(text, name string) bool {
	text, name = strings.ToLower(text), strings.ToLower(name)
	boundary := func(r byte) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("_-/.", rune(r)))
	}
	for offset := 0; offset < len(text); {
		i := strings.Index(text[offset:], name)
		if i < 0 {
			return false
		}
		i += offset
		end := i + len(name)
		if (i == 0 || boundary(text[i-1])) && (end == len(text) || boundary(text[end]) || text[end] == '.' && (end+1 == len(text) || boundary(text[end+1]))) {
			return true
		}
		offset = end
	}
	return false
}

func regularContextFile(root *os.Root, name string) bool {
	parts := strings.Split(name, "/")
	for i := range parts {
		info, err := root.Lstat(strings.Join(parts[:i+1], "/"))
		if err != nil || (i == len(parts)-1 && !info.Mode().IsRegular()) || (i < len(parts)-1 && !info.IsDir()) {
			return false
		}
	}
	return true
}

// IsText accepts UTF-8 repository text with normal line and tab characters.
func IsText(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && !strings.ContainsRune("\n\r\t", r)
	})
}

// SelectContext ranks the current worktree, using Git's tracked and non-ignored
// file set. Exact paths and declarations outrank mentions and prior context.
// Evidence is collected locally and bounded independently of model budgets.
func SelectContext(ctx context.Context, dir string, q ContextQuery) (ContextSelection, error) {
	var result ContextSelection
	args := []string{"ls-files", "-z", "--cached", "--others", "--exclude-standard"}
	if q.Revision != "" {
		if q.Bytes > 0 {
			return result, fmt.Errorf("pinned context supports metadata only")
		}
		args = []string{"ls-tree", "-r", "-z", q.Revision}
	}
	var names []string
	var err error
	if q.Directory {
		names, err = DirectoryFiles(ctx, dir)
	} else {
		var raw string
		raw, err = Git(ctx, dir, args...)
		names = paths(raw)
	}
	if err != nil {
		return result, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	current, previous := contextTerms(q.Objective), contextTerms(q.Previous)
	files := make(map[string]ContextCandidate)
	for _, name := range names {
		if q.Revision != "" {
			metadata, file, ok := strings.Cut(name, "\t")
			if !ok || !(strings.HasPrefix(metadata, "100644 blob ") || strings.HasPrefix(metadata, "100755 blob ")) {
				continue
			}
			name = file
		}
		if !contextPath(name) || files[name].Path != "" {
			continue
		}
		files[name] = ContextCandidate{Path: name}
	}
	result.ListedFiles = len(files)
	add := func(name, reason string, score int) {
		if file, ok := files[name]; ok && score > file.Score {
			file.Reason, file.Score = reason, score
			files[name] = file
		}
	}
	for name := range files {
		base := path.Base(name)
		switch {
		case mentionedPath(q.Objective, name):
			add(name, "explicit path", 1000)
		case mentionedPath(q.Objective, base):
			add(name, "explicit filename", 900)
		case slices.Contains(q.Changed, name):
			add(name, "current changes", 500)
		case mentionedPath(q.Previous, name) || mentionedPath(q.Previous, base):
			add(name, "previous request path", 400)
		case q.Architecture && projectDocument(base):
			add(name, "project structure", 200)
		default:
			for _, term := range current {
				if strings.EqualFold(strings.TrimSuffix(base, path.Ext(base)), term) {
					add(name, "matching filename", 350)
				}
			}
		}
	}
	searchCtx, cancelSearch := context.WithTimeout(ctx, 2*time.Second)
	defer cancelSearch()
	for _, search := range []struct {
		terms []string
		prior bool
	}{{current, false}, {previous, true}} {
		for _, name := range contextMatches(searchCtx, root, dir, q, names, search.terms, false) {
			if search.prior {
				add(name, "previous request reference", 100)
			} else {
				add(name, "symbol reference", 300)
			}
		}
		for _, name := range contextMatches(searchCtx, root, dir, q, names, search.terms, true) {
			if search.prior {
				add(name, "previous request declaration", 450)
			} else {
				add(name, "symbol declaration", 800)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.SearchLimited = searchCtx.Err() != nil
	cancelSearch()
	for _, file := range files {
		if file.Score > 0 {
			result.Files = append(result.Files, file)
		}
	}
	slices.SortFunc(result.Files, func(a, b ContextCandidate) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		if strings.HasSuffix(a.Path, "_test.go") != strings.HasSuffix(b.Path, "_test.go") {
			if strings.HasSuffix(a.Path, "_test.go") {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Path, b.Path)
	})
	limit := q.MaxFiles
	if limit <= 0 {
		limit = 32
	}
	selected := result.Files[:0]
	for _, file := range result.Files {
		if len(selected) == limit || ctx.Err() != nil {
			break
		}
		if q.Revision != "" || regularContextFile(root, file.Path) {
			selected = append(selected, file)
		}
	}
	result.Files = selected
	budget := q.Bytes
	if budget <= 0 {
		return result, ctx.Err()
	}
	result.Snippets = make(map[string]string)
	for _, file := range selected {
		if budget <= len(file.Path)+32 || len(result.Snippets) == 6 || ctx.Err() != nil {
			break
		}
		if !regularContextFile(root, file.Path) {
			continue
		}
		info, err := root.Lstat(file.Path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		f, err := root.Open(file.Path)
		if err != nil {
			continue
		}
		opened, statErr := f.Stat()
		if statErr != nil || !os.SameFile(info, opened) {
			f.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, 256<<10))
		f.Close()
		if err != nil || !IsText(string(data)) {
			continue
		}
		text := contextExcerpt(string(data), current, previous, min(budget-len(file.Path), 2400))
		if text == "" {
			continue
		}
		result.Snippets[file.Path] = text
		cost := len(file.Path) + len(text)
		budget -= cost
		result.SnippetBytes += cost
	}
	return result, ctx.Err()
}

// TextExcerpt selects bounded evidence for a request without assuming a source language.
func TextExcerpt(source, objective string, budget int) string {
	return contextExcerpt(source, contextTerms(objective), nil, budget)
}

func contextExcerpt(source string, current, previous []string, budget int) string {
	if len(source) <= budget {
		return Limit(Clean(source), budget)
	}
	lines := strings.Split(source, "\n")
	bestLine, bestScore := 0, 0
	var anchors []int
	for _, search := range []struct {
		terms  []string
		weight int
	}{{current, 2}, {previous, 1}} {
		if len(search.terms) == 0 {
			continue
		}
		decl := regexp.MustCompile(declarationPattern(search.terms))
		for i, line := range lines {
			score := 0
			if decl.MatchString(line) {
				score = 100 * search.weight
				if len(anchors) < 3 && !slices.ContainsFunc(anchors, func(other int) bool { return i-other < 10 && other-i < 10 }) {
					anchors = append(anchors, i)
				}
			} else {
				for _, term := range search.terms {
					if strings.Contains(strings.ToLower(line), strings.ToLower(term)) {
						score += search.weight
					}
				}
			}
			if score > bestScore {
				bestLine, bestScore = i, score
			}
		}
	}
	if len(anchors) == 0 || budget < len(anchors)*240 {
		anchors = []int{bestLine}
	}
	slices.Sort(anchors)
	var result strings.Builder
	for i, anchor := range anchors {
		remaining := (budget - result.Len()) / (len(anchors) - i)
		if i > 0 {
			result.WriteByte('\n')
			remaining--
		}
		start := max(0, anchor-3)
		end := len(lines)
		if i+1 < len(anchors) {
			end = anchors[i+1] - 3
		}
		label := fmt.Sprintf("[excerpt starting at line %d, match near line %d]\n", start+1, anchor+1)
		before := strings.Join(lines[start:anchor], "\n")
		if len(before) > remaining/4 {
			start = anchor
			label = fmt.Sprintf("[excerpt starting at line %d]\n", start+1)
		}
		result.WriteString(Limit(label+Clean(strings.Join(lines[start:end], "\n")), remaining))
	}
	return result.String()
}

func projectDocument(base string) bool {
	base = strings.ToLower(base)
	return slices.Contains([]string{"readme.md", "agents.md", "architecture.md", "go.mod", "package.json", "cargo.toml"}, base) ||
		strings.HasSuffix(base, ".md") && (strings.Contains(base, "roadmap") || strings.Contains(base, "progress") || strings.Contains(base, "context"))
}

func contextMatches(ctx context.Context, root *os.Root, dir string, q ContextQuery, names, terms []string, declarations bool) []string {
	if !q.Directory {
		return contextGrep(ctx, dir, q.Revision, terms, declarations)
	}
	if len(terms) == 0 {
		return nil
	}
	pattern := regexp.MustCompile("(?i)\\b(" + strings.Join(terms, "|") + ")\\b")
	if declarations {
		pattern = regexp.MustCompile("(?m)" + declarationPattern(terms))
	}
	var matches []string
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		if !contextPath(name) || !regularContextFile(root, name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || info.Size() > 256<<10 {
			continue
		}
		data, err := root.ReadFile(name)
		if err == nil && IsText(string(data)) && pattern.Match(data) {
			matches = append(matches, name)
		}
	}
	return matches
}
