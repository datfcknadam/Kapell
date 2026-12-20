package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"

	"kapell/internal/benchtrace"
	"kapell/internal/domain"
	"kapell/internal/workspace"
)

var portablePath = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
var words = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}`)

func safePath(name string) bool {
	if !portablePath.MatchString(name) || path.Clean(name) != name || workspace.Sensitive(name) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.EqualFold(part, "auth") || strings.EqualFold(part, "credentials") {
			return false
		}
	}
	return len(name) <= 256
}

type repository struct {
	allowed map[string]bool
	dir     string
	root    *os.Root
	files   []string
	tracked int
	ranked  []string
	symbols map[string][]goSymbol
}

func openRepository(ctx context.Context, dir string, modified []string) (*repository, error) {
	defer benchtrace.Start("discover_files")()
	out, err := workspace.Git(ctx, dir, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	r := &repository{dir: dir, root: root, allowed: map[string]bool{}}
	for _, name := range append(strings.Split(out, "\x00"), modified...) {
		if safePath(name) && r.regular(name, false) == nil {
			r.files = append(r.files, name)
			r.allowed[name] = true
		}
	}
	if benchtrace.Enabled {
		r.tracked = strings.Count(out, "\x00")
		r.symbols = make(map[string][]goSymbol)
	}
	slices.Sort(r.files)
	r.files = slices.Compact(r.files)
	return r, nil
}

// Reject symlinks in every component and special files. Missing leaves are
// accepted only for additions to an existing directory.
func (r *repository) regular(name string, newFile bool) error {
	if !safePath(name) {
		return fmt.Errorf("unsafe path %q", name)
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		info, err := r.root.Lstat(strings.Join(parts[:i+1], "/"))
		if i == len(parts)-1 && newFile && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if i == len(parts)-1 && (newFile || !info.Mode().IsRegular()) || i < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("unexpected file type at %q", name)
		}
	}
	return nil
}

func (r *repository) read(name string) (string, error) {
	defer benchtrace.Start("read_files")()
	if !r.allowed[name] {
		return "", fmt.Errorf("file is outside the tracked context: %q", name)
	}
	if err := r.regular(name, false); err != nil {
		return "", err
	}
	f, err := r.root.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 131073))
	if err != nil {
		return "", err
	}
	if len(data) > 131072 || !workspace.IsText(string(data)) {
		return "", errors.New("file exceeds text read limit")
	}
	return string(data), nil
}

type goSymbol struct {
	name    string
	source  string
	related []string
}

func (r *repository) index(name, source string) ([]goSymbol, string) {
	defer benchtrace.Start("find_symbols")()
	symbols, preamble := goSymbols(name, source)
	if benchtrace.Enabled {
		r.symbols[name] = symbols
	}
	return symbols, preamble
}

func goSymbols(name, source string) ([]goSymbol, string) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, source, parser.SkipObjectResolution|parser.AllErrors)
	if f == nil || f.Name == nil {
		return nil, ""
	}
	_ = err // retain declarations when the file contains a syntax error
	preamble := "package " + f.Name.Name
	for _, im := range f.Imports {
		alias := ""
		if im.Name != nil {
			alias = im.Name.Name + " "
		}
		preamble += "\nimport " + alias + im.Path.Value
	}
	result := []goSymbol{{name: f.Name.Name, source: "package " + f.Name.Name}}
	for _, im := range f.Imports {
		importPath := strings.Trim(im.Path.Value, `"`)
		name := path.Base(importPath)
		spec := "import " + im.Path.Value
		if im.Name != nil {
			name = im.Name.Name
			spec = "import " + name + " " + im.Path.Value
		}
		result = append(result, goSymbol{name: name, source: spec})
	}
	for _, decl := range f.Decls {
		var names []string
		switch d := decl.(type) {
		case *ast.FuncDecl:
			names = append(names, d.Name.Name)
			if d.Recv != nil && len(d.Recv.List) > 0 {
				receiver := d.Recv.List[0].Type
				if star, ok := receiver.(*ast.StarExpr); ok {
					receiver = star.X
				}
				if id, ok := receiver.(*ast.Ident); ok {
					names = append(names, id.Name+"."+d.Name.Name)
				}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if typ, ok := spec.(*ast.TypeSpec); ok {
					names = append(names, typ.Name.Name)
				}
				if val, ok := spec.(*ast.ValueSpec); ok {
					for _, id := range val.Names {
						names = append(names, id.Name)
					}
				}
			}
		}
		start, end := fset.Position(decl.Pos()).Offset, fset.Position(decl.End()).Offset
		if len(names) == 0 || start < 0 || end <= start || end > len(source) {
			continue
		}
		var related []string
		ast.Inspect(decl, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && len(related) < 32 {
				related = append(related, id.Name)
			}
			return true
		})
		for _, n := range names {
			result = append(result, goSymbol{n, source[start:end], related})
		}
	}
	return result, preamble
}

func (r *repository) search(ctx context.Context, query string) []string {
	defer benchtrace.Start("find_files")()
	out, err := workspace.Git(ctx, r.dir, "grep", "--untracked", "--exclude-standard", "-I", "--no-textconv", "-z", "-l", "-i", "-F", "-e", query, "--")
	var matches []string
	if err == nil {
		for _, name := range strings.Split(out, "\x00") {
			if r.allowed[name] {
				matches = append(matches, name)
			}
		}
	}
	return matches
}

type fragment struct {
	path, text                  string
	required                    bool
	fingerprint, symbol, reason string
	signature                   bool
}

// Use exact text evidence for explicitly named files or an unambiguous matching
// declaration/filename. The Go graph is a specialization for Go targets.
func (r *repository) textContext(selection workspace.ContextSelection, objective string) ([]fragment, []domain.NativeContextDecision, bool) {
	var targets []string
	for _, candidate := range selection.Files {
		if candidate.Score >= 900 && r.allowed[candidate.Path] {
			targets = append(targets, candidate.Path)
		}
	}
	if len(targets) == 0 && len(selection.Files) > 0 {
		first := selection.Files[0]
		if first.Score >= 350 && r.allowed[first.Path] && !strings.HasSuffix(first.Path, ".go") {
			if selection.SearchLimited || len(selection.Files) > 1 && selection.Files[1].Score == first.Score {
				return nil, []domain.NativeContextDecision{{Path: first.Path, Required: true, Reason: "target file is ambiguous; give its exact path"}}, true
			}
			targets = append(targets, first.Path)
		}
	}
	if !slices.ContainsFunc(targets, func(name string) bool { return !strings.HasSuffix(name, ".go") }) {
		return nil, nil, false
	}
	for _, name := range targets {
		if strings.HasSuffix(name, ".go") || slices.ContainsFunc(targets, func(other string) bool {
			return name != other && path.Base(name) == path.Base(other)
		}) {
			return nil, []domain.NativeContextDecision{{Path: name, Required: true, Reason: "mixed or ambiguous targets require broader context"}}, true
		}
	}
	var fragments []fragment
	var notes []domain.NativeContextDecision
	for _, candidate := range selection.Files {
		name := candidate.Path
		required := slices.Contains(targets, name)
		if !r.allowed[name] || (!required && len(fragments) >= 6) {
			continue
		}
		text, err := r.read(name)
		if err != nil || !exactEvidence(text) || strings.TrimSpace(text) == "" {
			if required {
				notes = append(notes, domain.NativeContextDecision{Path: name, Required: true, Reason: "target file has no safe bounded text evidence"})
			}
			continue
		}
		reason := "related text evidence"
		if required {
			reason = "target file"
		}
		fragments = append(fragments, fragment{path: name, text: workspace.TextExcerpt(text, objective, 2400),
			fingerprint: digest(text), required: required, reason: reason})
	}
	return fragments, notes, true
}

func (r *repository) initial(ctx context.Context, objective string, snap workspace.Snapshot) []fragment {
	var fragments []fragment

	var terms []string
	objectiveWords := words.FindAllString(objective, -1)
	for _, s := range objectiveWords {
		if s[0] >= 'A' && s[0] <= 'Z' && !slices.Contains([]string{"Fix", "Add", "Change", "Update", "Implement", "Test", "Regression", "Edit", "Make", "Return", "The"}, s) && !slices.Contains(terms, s) {
			terms = append(terms, s)
		}
	}
	scores := map[string]int{}
	explicit := map[string]bool{}
	for _, name := range r.files {
		if strings.Contains(objective, name) || strings.Contains(objective, path.Base(name)) {
			scores[name] += 100
			explicit[name] = true
		}
	}
	for _, term := range terms[:min(len(terms), 12)] {
		for _, name := range r.search(ctx, term) {
			if strings.HasSuffix(name, ".go") {
				scores[name] += 10
			}
		}
	}
	if len(scores) == 0 {
		for _, term := range words.FindAllString(strings.ToLower(objective), 12) {
			if slices.Contains([]string{"fix", "add", "change", "the", "and", "for", "with", "from", "should", "when", "return"}, term) {
				continue
			}
			for _, name := range r.search(ctx, term) {
				if strings.HasSuffix(name, ".go") {
					scores[name]++
				}
			}
		}
	}
	var ranked []string
	for name := range scores {
		ranked = append(ranked, name)
	}
	slices.SortFunc(ranked, func(a, b string) int {
		if scores[a] != scores[b] {
			return scores[b] - scores[a]
		}
		if strings.HasSuffix(a, "_test.go") != strings.HasSuffix(b, "_test.go") {
			if strings.HasSuffix(b, "_test.go") {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	if benchtrace.Enabled {
		r.ranked = ranked
	}
	ranked = ranked[:min(len(ranked), 24)]
	var resolved []string
	for _, name := range ranked {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		text, err := r.read(name)
		if err != nil {
			continue
		}
		syms, imports := r.index(name, text)
		var selected []string
		var related []string
		for _, sym := range syms {
			if slices.Contains(objectiveWords, sym.name) || slices.ContainsFunc(terms, func(term string) bool { return strings.HasPrefix(sym.name, "Test") && strings.Contains(sym.name, term) }) {
				if !slices.Contains(selected, sym.source) {
					selected = append(selected, sym.source)
				}
				related = append(related, sym.related...)
			}
		}
		if len(selected) > 0 {
			fragments = append(fragments, fragment{path: name, text: imports + "\n\n" + strings.Join(selected, "\n\n"), required: explicit[name] && !strings.HasSuffix(name, "_test.go"), fingerprint: digest(text)})
			var dependencies []string
			for _, sym := range syms {
				if slices.Contains(related, sym.name) && !slices.Contains(selected, sym.source) && !slices.Contains(dependencies, sym.source) {
					dependencies = append(dependencies, sym.source)
				}
			}
			if len(dependencies) > 0 {
				fragments = append(fragments, fragment{path: name, text: strings.Join(dependencies, "\n\n"), fingerprint: digest(text)})
			}
			for _, symbol := range related {
				if len(resolved) >= 4 {
					break
				}
				if slices.Contains(resolved, symbol) || len(symbol) < 4 || slices.ContainsFunc(syms, func(s goSymbol) bool { return s.name == symbol }) {
					continue
				}
				resolved = append(resolved, symbol)
				for _, sibling := range r.search(ctx, symbol) {
					if sibling == name || path.Dir(sibling) != path.Dir(name) || !strings.HasSuffix(sibling, ".go") || strings.HasSuffix(sibling, "_test.go") {
						continue
					}
					source, err := r.read(sibling)
					if err != nil {
						continue
					}
					siblingSymbols, preamble := r.index(sibling, source)
					if index := slices.IndexFunc(siblingSymbols, func(s goSymbol) bool { return s.name == symbol }); index >= 0 {
						fragments = append(fragments, fragment{path: sibling, text: preamble + "\n\n" + siblingSymbols[index].source, fingerprint: digest(source)})
						break
					}
				}
			}
		} else if explicit[name] || len(terms) == 0 {
			fragments = append(fragments, fragment{path: name, text: workspace.Limit(text, 1800), fingerprint: digest(text)})
		}
	}
	endRead := benchtrace.Start("read_context_snippets")
	selection, err := workspace.SelectContext(ctx, r.dir, workspace.ContextQuery{Objective: objective, Changed: snap.Files, Bytes: 1600, MaxFiles: 24})
	endRead()
	if err == nil {
		for _, candidate := range selection.Files {
			name := candidate.Path
			if text, ok := selection.Snippets[name]; ok && r.allowed[name] && !slices.ContainsFunc(fragments, func(f fragment) bool { return f.path == name }) {
				fragments = append(fragments, fragment{path: name, text: text})
			}
		}
	}
	return fragments
}

func (r *repository) tool(ctx context.Context, req domain.NativeRequest, snap workspace.Snapshot) (fragment, error) {
	f := fragment{path: req.Path}
	switch req.Type {
	case "list_files":
		var names []string
		for _, name := range r.files {
			if strings.Contains(strings.ToLower(name), strings.ToLower(req.Query)) {
				names = append(names, name)
			}
			if len(names) == 64 {
				break
			}
		}
		f.text = strings.Join(names, "\n")
	case "search_text":
		for _, name := range r.search(ctx, req.Query) {
			data, err := r.read(name)
			if err != nil {
				continue
			}
			f.path = name
			if rg, err := exec.LookPath("rg"); err == nil {
				args := []string{rg, "--no-config", "--fixed-strings", "--ignore-case", "--line-number", "--max-count", "8", "-e", req.Query, "--", name}
				if report, err := workspace.Check(ctx, r.dir, args); err == nil {
					_, text, _ := strings.Cut(report, "\n")
					f.text = workspace.Limit(text, 2400)
					break
				}
			}
			var matches []string
			for i, line := range strings.Split(data, "\n") {
				if strings.Contains(strings.ToLower(line), strings.ToLower(req.Query)) {
					matches = append(matches, fmt.Sprintf("%d: %s", i+1, workspace.Limit(line, 200)))
				}
				if len(matches) == 8 {
					break
				}
			}
			if len(matches) > 0 {
				f.text = strings.Join(matches, "\n")
				break
			}
		}
	case "git_diff":
		f.path, f.text = "git diff", snap.Diff
	case "read_file":
		text, err := r.read(req.Path)
		if err != nil {
			return f, err
		}
		f.text, f.fingerprint = text, digest(text)
	case "read_symbol", "find_symbol", "read_signature", "read_type", "related_tests":
		return r.symbolTool(ctx, req)
	}
	if f.text == "" {
		f.text = "No matches."
	}
	return f, nil
}

// Legacy conservative admission ceiling. This measures a JSON string plus
// headroom. It is not the token estimator or a guarantee about server usage.
func estimate(prompt string) int {
	return serializedPromptBytes(prompt) + inputEnvelopeHeadroom
}

const inputEnvelopeHeadroom = 128

func serializedPromptBytes(prompt string) int {
	b, _ := json.Marshal(prompt)
	return len(b)
}
