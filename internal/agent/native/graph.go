package native

import (
	"context"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"kapell/internal/benchtrace"
	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const graphFileLimit = 72
const graphPackageLimit = 8

var graphName = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}(?:\.[A-Za-z_][A-Za-z0-9_]*)?`)

type sourceFile struct {
	name, text string
	ast        *ast.File
}

type declaration struct {
	name string
	node ast.Node
	file *sourceFile
}

type sourcePackage struct {
	nodes      []*declaration
	info       *types.Info
	types      *types.Package
	incomplete bool
}

type symbolGraph struct {
	r           *repository
	ctx         context.Context
	module      string
	fset        *token.FileSet
	files       map[string]*sourceFile
	packages    map[string]*sourcePackage
	nodes       map[token.Pos]*declaration
	limits      []domain.NativeContextDecision
	fields      map[ast.Node]map[string]bool
	importDepth int
}

func (g *symbolGraph) note(name, symbol, reason string, required bool) {
	g.limits = append(g.limits, domain.NativeContextDecision{Path: name, Symbol: symbol, Reason: reason, Required: required})
}

func (g *symbolGraph) file(name string) *sourceFile {
	if f, exists := g.files[name]; exists {
		return f
	}
	if len(g.files) >= graphFileLimit || g.ctx.Err() != nil {
		return nil
	}
	g.files[name] = nil
	text, err := g.r.read(name)
	if err != nil {
		return nil
	}
	f, _ := parser.ParseFile(g.fset, name, text, parser.SkipObjectResolution|parser.AllErrors)
	if f == nil || f.Name == nil {
		return nil
	}
	if benchtrace.Enabled {
		g.r.index(name, text)
	}
	source := &sourceFile{name, text, f}
	g.files[name] = source
	return source
}

func (g *symbolGraph) declarations(f *sourceFile) []*declaration {
	var nodes []*declaration
	add := func(id *ast.Ident, name string, node ast.Node) {
		d := &declaration{name, node, f}
		if previous := g.nodes[id.Pos()]; previous != nil {
			d = previous
		} else {
			g.nodes[id.Pos()] = d
		}
		nodes = append(nodes, d)
	}
	for _, decl := range f.ast.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			add(d.Name, symbolName(d), d)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					add(s.Name, s.Name.Name, d)
				case *ast.ValueSpec:
					for _, id := range s.Names {
						add(id, id.Name, d)
					}
				}
			}
		}
	}
	return nodes
}

func (g *symbolGraph) packageAt(dir, name string) *sourcePackage {
	key := dir + ":" + name
	if p := g.packages[key]; p != nil {
		return p
	}
	if len(g.packages) >= graphPackageLimit {
		g.note(dir, name, "package traversal limit", false)
		return nil
	}
	p := &sourcePackage{}
	g.packages[key] = p
	var files []*ast.File
	for _, file := range g.r.files {
		if path.Dir(file) != dir || !strings.HasSuffix(file, ".go") {
			continue
		}
		buildContext := build.Default
		buildContext.OpenFile = func(name string) (io.ReadCloser, error) {
			if err := g.r.regular(name, false); err != nil {
				return nil, err
			}
			return g.r.root.Open(name)
		}
		active, err := buildContext.MatchFile(dir, path.Base(file))
		if err == nil && !active {
			continue
		}
		f := g.file(file)
		if f == nil {
			p.incomplete = true
			g.note(file, "", "Go source unavailable or file traversal limit", false)
			continue
		}
		if f.ast.Name.Name != name {
			continue
		}
		p.nodes = append(p.nodes, g.declarations(f)...)
		files = append(files, f.ast)
	}
	p.info = &types.Info{Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	cfg := types.Config{Importer: g, Error: func(error) {}}
	pkgPath := g.module
	if dir != "." {
		pkgPath += "/" + dir
	}
	g.importDepth++
	p.types, _ = cfg.Check(pkgPath, g.fset, files, p.info)
	g.importDepth--
	return p
}

// Import only this module from tracked source. Stub standard/external packages
// for partial type information. Never invoke go list, compiler, or network.
func (g *symbolGraph) importDir(importPath string) (string, bool) {
	if g.module != "" {
		if importPath == g.module {
			return ".", true
		}
		if dir, ok := strings.CutPrefix(importPath, g.module+"/"); ok {
			return dir, true
		}
	}
	return "", false
}

func (g *symbolGraph) Import(importPath string) (*types.Package, error) {
	if dir, ok := g.importDir(importPath); ok && g.importDepth <= 2 {
		for _, name := range g.r.files {
			if path.Dir(name) != dir || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if file := g.file(name); file != nil {
				p := g.packageAt(dir, file.ast.Name.Name)
				if p != nil && p.types != nil {
					return p.types, nil
				}
				break
			}
		}
	}
	stub := types.NewPackage(importPath, path.Base(importPath))
	stub.MarkComplete()
	return stub, nil
}

func importsFor(f *sourceFile) map[string]string {
	imports := map[string]string{}
	for _, spec := range f.ast.Imports {
		value, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		alias := path.Base(value)
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		imports[alias] = value
	}
	return imports
}

func simpleName(name string) string {
	if _, tail, ok := strings.Cut(name, "."); ok {
		return tail
	}
	return name
}

type dependency struct {
	decl     *declaration
	inferred bool
}

func (g *symbolGraph) dependencies(p *sourcePackage, d *declaration, record bool) []dependency {
	var result []dependency
	var selected = map[*ast.Ident]bool{}
	imports := importsFor(d.file)
	add := func(dep *declaration, inferred bool) {
		if dep == nil || dep == d {
			return
		}
		index := slices.IndexFunc(result, func(item dependency) bool { return item.decl == dep })
		if index < 0 {
			result = append(result, dependency{dep, inferred})
		} else if !inferred {
			result[index].inferred = false
		}
	}
	var addType func(types.Type, int)
	addType = func(typ types.Type, depth int) {
		if depth >= 3 || typ == nil {
			return
		}
		switch t := typ.(type) {
		case *types.Named:
			add(g.nodes[t.Obj().Pos()], true)
		case *types.Alias:
			add(g.nodes[t.Obj().Pos()], true)
		case *types.Pointer:
			addType(t.Elem(), depth+1)
		case *types.Slice:
			addType(t.Elem(), depth+1)
		case *types.Map:
			addType(t.Key(), depth+1)
			addType(t.Elem(), depth+1)
		}
	}
	lookup := func(id *ast.Ident) {
		if obj := p.info.Uses[id]; obj != nil {
			add(g.nodes[obj.Pos()], false)
			addType(obj.Type(), 0)
		}
	}
	ast.Inspect(d.node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			selected[x.Sel] = true
			if sel := p.info.Selections[x]; sel != nil {
				add(g.nodes[sel.Obj().Pos()], false)
				if record && sel.Kind() == types.FieldVal {
					receiver := sel.Recv()
					if ptr, ok := receiver.(*types.Pointer); ok {
						receiver = ptr.Elem()
					}
					if named, ok := receiver.(*types.Named); ok {
						if dep := g.nodes[named.Obj().Pos()]; dep != nil {
							if g.fields[dep.node] == nil {
								g.fields[dep.node] = map[string]bool{}
							}
							g.fields[dep.node][x.Sel.Name] = true
							add(dep, true)
						}
					}
				}
			}
			lookup(x.Sel)
			id, ok := x.X.(*ast.Ident)
			if !ok {
				return true
			}
			if dir, ok := g.importDir(imports[id.Name]); ok {
				// Type-checking can be incomplete when unrelated external packages
				// are stubbed. A qualified selector still names a package member.
				if obj := p.info.Uses[x.Sel]; obj != nil && g.nodes[obj.Pos()] != nil {
					return true
				}
				pkg, _ := g.Import(imports[id.Name])
				var choices []*declaration
				if imported := g.packages[dir+":"+pkg.Name()]; imported != nil {
					for _, candidate := range imported.nodes {
						if candidate.name == x.Sel.Name {
							choices = append(choices, candidate)
						}
					}
				}
				if len(choices) == 1 {
					add(choices[0], false)
				} else if record {
					g.note(dir, x.Sel.Name, "local import member unresolved or ambiguous", true)
				}
			}
		case *ast.Ident:
			if !selected[x] {
				lookup(x)
			}
		}
		return true
	})
	return result
}

func (g *symbolGraph) evidence(d *declaration, full bool, reason string, required bool) fragment {
	end := d.node.End()
	marker := ""
	if f, ok := d.node.(*ast.FuncDecl); ok && !full && f.Body != nil {
		end = f.Body.Pos()
		marker = " // signature only"
	}
	startByte, endByte := g.fset.Position(d.node.Pos()).Offset, g.fset.Position(end).Offset
	text := strings.TrimRight(d.file.text[startByte:endByte], " \t")
	projected := false
	if declaration, ok := d.node.(*ast.GenDecl); !full && ok && len(declaration.Specs) == 1 && len(g.fields[d.node]) > 0 {
		if spec, ok := declaration.Specs[0].(*ast.TypeSpec); ok && spec.TypeParams == nil {
			if structure, ok := spec.Type.(*ast.StructType); ok {
				var fields []string
				for _, field := range structure.Fields.List {
					if len(field.Names) == 0 || slices.ContainsFunc(field.Names, func(id *ast.Ident) bool {
						return g.fields[d.node][id.Name]
					}) {
						a, b := g.fset.Position(field.Pos()).Offset, g.fset.Position(field.End()).Offset
						fields = append(fields, "\t"+d.file.text[a:b])
					}
				}
				if len(fields) > 0 && len(fields) < len(structure.Fields.List) {
					text = "type " + spec.Name.Name + " struct {\n" + strings.Join(fields, "\n") + "\n\t// remaining fields omitted\n}"
					projected = true
				}
			}
		}
	}
	aliases := importsFor(d.file)
	var localImports []string
	ast.Inspect(d.node, func(n ast.Node) bool {
		if n != nil && n.Pos() >= end {
			return false
		}
		if s, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := s.X.(*ast.Ident); ok && aliases[id.Name] != "" {
				spec := id.Name + " " + strconv.Quote(aliases[id.Name])
				if !slices.Contains(localImports, spec) {
					localImports = append(localImports, spec)
				}
			}
		}
		return true
	})
	slices.Sort(localImports)
	if len(localImports) != 0 {
		text = "import " + strings.Join(localImports, "\nimport ") + "\n\n" + text
	}
	return fragment{path: d.file.name, text: text + marker, fingerprint: digest(d.file.text), signature: marker != "" || projected,
		required: required, symbol: d.name, reason: reason}
}

func (r *repository) newGraph(ctx context.Context) *symbolGraph {
	g := &symbolGraph{r: r, ctx: ctx, fset: token.NewFileSet(), files: map[string]*sourceFile{},
		packages: map[string]*sourcePackage{}, nodes: map[token.Pos]*declaration{}, fields: map[ast.Node]map[string]bool{}}
	if text, err := r.read("go.mod"); err == nil {
		for line := range strings.SplitSeq(text, "\n") {
			if parts := strings.Fields(line); len(parts) >= 2 && parts[0] == "module" {
				g.module = strings.Trim(parts[1], "\"")
				break
			}
		}
	}

	return g
}

func (r *repository) graphContext(ctx context.Context, objective string) ([]fragment, []domain.NativeContextDecision) {
	defer benchtrace.Start("symbol_dependency_graph")()
	g := r.newGraph(ctx)

	var terms, plain []string
	for _, word := range graphName.FindAllString(objective, -1) {
		if strings.HasSuffix(word, ".go") || slices.Contains([]string{"Fix", "Add", "Change", "Use", "Report", "Native", "Preserve", "Only", "Check", "The"}, word) {
			continue
		}
		if word != strings.ToLower(word) || strings.Contains(word, ".") {
			if !slices.Contains(terms, word) {
				terms = append(terms, word)
			}
		} else if !slices.Contains(plain, word) {
			plain = append(plain, word)
		}
	}
	if len(terms) == 0 {
		terms = plain
	}
	if len(terms) == 0 {
		return nil, nil
	}
	var candidates []string
	explicit := map[string]bool{}
	for _, name := range r.files {
		if strings.HasSuffix(name, ".go") && (strings.Contains(objective, name) || strings.Contains(objective, path.Base(name))) {
			explicit[name] = true
			candidates = append(candidates, name)
		}
	}
	selection, err := workspace.SelectContext(ctx, r.dir, workspace.ContextQuery{Objective: objective, MaxFiles: 64})
	if err == nil {
		for _, file := range selection.Files {
			if r.allowed[file.Path] && strings.HasSuffix(file.Path, ".go") && !slices.Contains(candidates, file.Path) {
				candidates = append(candidates, file.Path)
			}
		}
	} else {
		for _, term := range terms[:min(len(terms), 16)] {
			for _, name := range r.search(ctx, simpleName(term)) {
				if strings.HasSuffix(name, ".go") && !slices.Contains(candidates, name) {
					candidates = append(candidates, name)
				}
			}
		}
	}
	if benchtrace.Enabled {
		r.ranked = candidates
	}
	var nodes []*declaration
	for _, name := range candidates[:min(len(candidates), 32)] {
		if f := g.file(name); f != nil {
			nodes = append(nodes, g.declarations(f)...)
		}
	}
	choose := func(term string) []*declaration {
		var exact, matching []*declaration
		for _, d := range nodes {
			if term != d.name && term != simpleName(d.name) {
				continue
			}
			matching = append(matching, d)
			if explicit[d.file.name] {
				exact = append(exact, d)
			}
		}
		if len(exact) != 0 {
			return exact
		}
		return matching
	}
	var roots, named []*declaration
	for _, term := range terms[:min(len(terms), 16)] {
		found := choose(term)
		if len(found) > 1 {
			g.note("", term, "objective symbol ambiguous; qualify it or give the file path", true)
			continue
		}
		if len(found) != 1 || slices.Contains(named, found[0]) {
			continue
		}
		d := found[0]
		named = append(named, d)
		if _, ok := d.node.(*ast.FuncDecl); ok && (len(explicit) == 0 || explicit[d.file.name]) {
			roots = append(roots, d)
		}
	}
	if len(roots) == 0 {
		if len(named) == 0 {
			return nil, g.limits
		}
		roots = named[:1]
	}
	included := map[ast.Node]bool{}
	type evidenceItem struct {
		d              *declaration
		full, required bool
		reason         string
	}
	var evidence []evidenceItem
	add := func(d *declaration, full bool, reason string, required bool) {
		if !included[d.node] {
			included[d.node] = true
			evidence = append(evidence, evidenceItem{d, full, required, reason})
		}
	}
	for _, d := range roots {
		add(d, true, "target declaration", true)
	}
	for _, d := range named {
		add(d, false, "declaration named in objective", true)
	}
	direct := []*declaration{}
	var inferred []*declaration
	objectiveWords := words.FindAllString(strings.ToLower(objective), -1)
	focusedType := func(d *declaration) bool {
		name := strings.ToLower(d.name)
		return slices.ContainsFunc(objectiveWords, func(word string) bool { return strings.HasPrefix(name, word) })
	}
	for _, d := range roots {
		p := g.packageAt(path.Dir(d.file.name), d.file.ast.Name.Name)
		if p == nil {
			g.note(d.file.name, d.name, "target package unavailable", true)
			continue
		}
		if p.incomplete {
			g.note(d.file.name, d.name, "target package is incomplete within the local traversal budget", true)
		}
		for _, dep := range g.dependencies(p, d, true) {
			node := dep.decl
			if dep.inferred && !focusedType(node) {
				inferred = append(inferred, node)
				continue
			}
			direct = append(direct, node)
			add(node, node.node.End()-node.node.Pos() <= 150, "direct reference from "+d.name, true)
		}
		for _, test := range p.nodes {
			if !strings.HasSuffix(test.file.name, "_test.go") {
				continue
			}
			if strings.HasPrefix(test.name, "Test") && (strings.Contains(test.name, simpleName(d.name)) || slices.ContainsFunc(g.dependencies(p, test, false), func(dep dependency) bool { return dep.decl == d })) {
				add(test, true, "test for "+d.name, true)
			}
			if strings.HasPrefix(test.name, "Example"+simpleName(d.name)) {
				add(test, true, "example for "+d.name, false)
			}
		}
	}
	// Include types used by the signatures of direct dependencies. Do not
	// descend into implementation bodies for this second level.
	for _, d := range direct {
		if f, ok := d.node.(*ast.FuncDecl); ok {
			p := g.packageAt(path.Dir(d.file.name), d.file.ast.Name.Name)
			if p == nil {
				continue
			}
			ast.Inspect(f.Type, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if obj := p.info.Uses[id]; obj != nil && g.nodes[obj.Pos()] != nil {
						add(g.nodes[obj.Pos()], false, "dependency signature type for "+d.name, true)
					}
				}
				return true
			})
		}
	}
	for _, d := range inferred {
		add(d, false, "inferred type outside the objective's focus", false)
	}

	if len(g.files) >= graphFileLimit {
		g.note("", "", fmt.Sprintf("symbol discovery reached %d-file limit", graphFileLimit), false)
	}
	var fragments []fragment
	for _, item := range evidence {
		fragments = append(fragments, g.evidence(item.d, item.full, item.reason, item.required))
	}
	return fragments, slices.CompactFunc(g.limits, func(a, b domain.NativeContextDecision) bool { return a == b })
}

func exactEvidence(text string) bool { return workspace.Clean(text) == text }

func (r *repository) symbolTool(ctx context.Context, req domain.NativeRequest) (fragment, error) {
	f := fragment{path: req.Path, symbol: req.Symbol}
	g := r.newGraph(ctx)
	names := []string{req.Path}
	if req.Type == "find_symbol" {
		names = r.search(ctx, simpleName(req.Symbol))
	}
	if len(names) > 32 {
		return f, fmt.Errorf("too many symbol candidates; specify the Go file")
	}
	var matches []*declaration
	for _, name := range names {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		if source := g.file(name); source != nil {
			for _, d := range g.declarations(source) {
				if d.name == req.Symbol || simpleName(d.name) == req.Symbol {
					matches = append(matches, d)
				}
			}
		}
	}
	if len(matches) != 1 {
		return f, fmt.Errorf("symbol has %d matches; give the exact file and qualified name", len(matches))
	}
	target := matches[0]
	switch req.Type {
	case "read_type":
		if d, ok := target.node.(*ast.GenDecl); !ok || d.Tok != token.TYPE {
			return f, fmt.Errorf("requested symbol is not a Go type")
		}
	case "read_signature":
		if _, ok := target.node.(*ast.FuncDecl); !ok {
			return f, fmt.Errorf("requested symbol is not a Go function or method")
		}
	case "related_tests":
		p := g.packageAt(path.Dir(target.file.name), target.file.ast.Name.Name)
		if p == nil {
			return f, fmt.Errorf("cannot inspect target package")
		}
		var names []string
		for _, d := range p.nodes {
			if strings.HasSuffix(d.file.name, "_test.go") && strings.HasPrefix(d.name, "Test") &&
				(strings.Contains(d.name, simpleName(target.name)) ||
					slices.ContainsFunc(g.dependencies(p, d, false), func(e dependency) bool { return e.decl == target })) {
				names = append(names, d.file.name+":"+d.name)
			}
		}
		f.text = strings.Join(names, "\n")
		if f.text == "" {
			f.text = "No related tests in the package."
		}
		return f, nil
	}
	return g.evidence(target, req.Type != "read_signature", "requested "+req.Type, true), nil
}
