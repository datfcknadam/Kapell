package native

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"

	"kapell/internal/workspace"
)

type Edit struct {
	Type        string `json:"type"`
	Path        string `json:"path"`
	Old         string `json:"old,omitempty"`
	Symbol      string `json:"symbol,omitempty"`
	Text        string `json:"text"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

type fileEdit struct {
	name, old, text string
	mode            fs.FileMode
	create          bool
}

type editRange struct {
	start, end int
	text       string
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func symbolName(f *ast.FuncDecl) string {
	if f.Recv == nil {
		return f.Name.Name
	}
	x := f.Recv.List[0].Type
	for {
		switch expr := x.(type) {
		case *ast.StarExpr:
			x = expr.X
		case *ast.IndexExpr:
			x = expr.X
		case *ast.IndexListExpr:
			x = expr.X
		case *ast.Ident:
			return expr.Name + "." + f.Name.Name
		default:
			return ""
		}
	}
}

// A type in a grouped type declaration can be addressed independently.
func symbolRanges(name, src, symbol string) ([]editRange, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, errors.New("cannot locate symbol in invalid Go source")
	}
	var matches []editRange
	add := func(n ast.Node) {
		matches = append(matches, editRange{start: fset.Position(n.Pos()).Offset, end: fset.Position(n.End()).Offset})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if symbolName(d) == symbol || d.Name.Name == symbol {
				add(d)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name.Name == symbol {
						if d.Lparen.IsValid() {
							add(s)
						} else {
							add(d)
						}
					}
				case *ast.ValueSpec:
					if len(s.Names) == 1 && s.Names[0].Name == symbol {
						if d.Lparen.IsValid() {
							add(s)
						} else {
							add(d)
						}
					}
				}
			}
		}
	}
	return matches, nil
}

func resolveEdit(op Edit, src string) (editRange, error) {
	r := editRange{text: op.Text}
	if op.Type == "replace_symbol" {
		if path.Ext(op.Path) != ".go" {
			return r, errors.New("replace_symbol requires a Go file")
		}
		matches, err := symbolRanges(op.Path, src, op.Symbol)
		if err != nil {
			return r, err
		}
		if len(matches) != 1 {
			return r, fmt.Errorf("Go symbol has %d matches, need one", len(matches))
		}
		r.start, r.end = matches[0].start, matches[0].end
		return r, nil
	}
	idx := strings.Index(src, op.Old)
	if idx < 0 || strings.Contains(src[idx+1:], op.Old) {
		return r, errors.New("exact anchor must match once in the original file")
	}
	r.start, r.end = idx, idx+len(op.Old)
	switch op.Type {
	case "insert_before":
		r.end = r.start
	case "insert_after":
		r.start = r.end
	}
	return r, nil
}

func (r *repository) editableFile(ctx context.Context, name string, create bool) (fileEdit, error) {
	f := fileEdit{name: name, create: create, mode: 0644}
	if err := r.regular(name, create); err != nil {
		return f, err
	}
	if create {
		_, err := workspace.Git(ctx, r.dir, "check-ignore", "--quiet", "--", name)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return f, fmt.Errorf("cannot add ignored or unverified file %q", name)
		}
		return f, nil
	}
	info, err := r.root.Lstat(name)
	if err != nil {
		return f, err
	}
	f.mode = info.Mode().Perm()
	f.old, err = r.read(name)
	return f, err
}

func checkEditPaths(paths, modified []string, maxFiles int, self bool) error {
	union := append(slices.Clone(modified), paths...)
	slices.Sort(union)
	if len(slices.Compact(union)) > maxFiles {
		return errors.New("changed-file budget exhausted")
	}
	for _, name := range paths {
		if !editable(name, self) {
			return fmt.Errorf("unauthorized edit path %q", name)
		}
	}
	return nil
}

func (r *repository) planEdits(ctx context.Context, ops []Edit, modified []string, maxFiles int, self bool) ([]fileEdit, error) {
	var paths []string
	groups := map[string][]Edit{}
	for i, op := range ops {
		if !validEdit(op) {
			return nil, fmt.Errorf("operation %d has invalid type or fields", i+1)
		}
		if len(groups[op.Path]) == 0 {
			paths = append(paths, op.Path)
		}
		groups[op.Path] = append(groups[op.Path], op)
	}
	if err := checkEditPaths(paths, modified, maxFiles, self); err != nil {
		return nil, err
	}
	var files []fileEdit
	for _, name := range paths {
		group := groups[name]
		f, err := r.editableFile(ctx, name, group[0].Type == "create_file")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if f.create {
			if len(group) != 1 {
				return nil, fmt.Errorf("%s: create_file must be the only operation on this path", name)
			}
			f.text = group[0].Text
			files = append(files, f)
			continue
		}
		oldDigest := digest(f.old)
		var ranges []editRange
		for i, op := range group {
			if op.Fingerprint != oldDigest {
				return nil, fmt.Errorf("%s operation %d (%s): file fingerprint mismatch", name, i+1, op.Type)
			}
			resolved, err := resolveEdit(op, f.old)
			if err != nil {
				return nil, fmt.Errorf("%s operation %d (%s): %w", name, i+1, op.Type, err)
			}
			ranges = append(ranges, resolved)
		}
		slices.SortFunc(ranges, func(a, b editRange) int { return a.start - b.start })
		var out strings.Builder
		for i, e := range ranges {
			start := 0
			if i > 0 {
				prev := ranges[i-1]
				if e.start < prev.end || e.start == prev.start {
					return nil, fmt.Errorf("%s: overlapping operations", name)
				}
				start = prev.end
			}
			out.WriteString(f.old[start:e.start])
			out.WriteString(e.text)
		}
		out.WriteString(f.old[ranges[len(ranges)-1].end:])
		f.text = out.String()
		files = append(files, f)
	}
	return files, nil
}

func formatEdits(files []fileEdit) ([]fileEdit, error) {
	var changed []fileEdit
	for _, f := range files {
		if path.Ext(f.name) == ".go" && (f.create || f.old != f.text) {
			formatted, err := format.Source([]byte(f.text))
			if err != nil {
				return nil, fmt.Errorf("%s: gofmt: %w", f.name, err)
			}
			if _, err := parser.ParseFile(token.NewFileSet(), f.name, formatted, parser.SkipObjectResolution); err != nil {
				return nil, fmt.Errorf("%s: Go syntax: %w", f.name, err)
			}
			f.text = string(formatted)
		}
		if f.create || f.old != f.text {
			changed = append(changed, f)
		}
	}
	if len(changed) == 0 {
		return nil, errors.New("edit produced no change")
	}
	return changed, nil
}

func (r *repository) match(name, want string, mode fs.FileMode, create bool) error {
	if err := r.regular(name, create); err != nil {
		return err
	}
	if create {
		return nil
	}
	info, err := r.root.Lstat(name)
	if err != nil {
		return err
	}
	actual, err := r.root.ReadFile(name)
	if err != nil {
		return err
	}
	if string(actual) != want || info.Mode().Perm() != mode {
		return fmt.Errorf("%s changed before publication or rollback", name)
	}
	return nil
}

func (r *repository) stage(name, text string, mode fs.FileMode) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	staged := path.Join(path.Dir(name), ".kapell-edit-"+hex.EncodeToString(nonce[:]))
	f, err := r.root.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(text)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = r.root.Remove(staged)
		return "", err
	}
	return staged, nil
}

// Publish a prevalidated batch. Each file switch is atomic. If publication or
// the checkpoint fails, undo only our writes, in reverse order.
func (r *repository) publish(ctx context.Context, files []fileEdit, verify func() error, checkpoint func() error) (err error) {
	type stagedEdit struct {
		fileEdit
		before, after string
	}
	var staged []stagedEdit
	applied := 0
	defer func() {
		if err != nil {
			for i := applied - 1; i >= 0; i-- {
				f := staged[i]
				undoErr := r.match(f.name, f.text, f.mode, false)
				if undoErr == nil {
					if f.create {
						undoErr = r.root.Remove(f.name)
					} else {
						if _, statErr := r.root.Lstat(f.before); errors.Is(statErr, fs.ErrNotExist) {
							f.before, undoErr = r.stage(f.name, f.old, f.mode)
						}
						if undoErr == nil {
							undoErr = r.root.Rename(f.before, f.name)
							if undoErr != nil {
								_ = r.root.Remove(f.before)
							}
						}
					}
				}
				if undoErr != nil {
					err = errors.Join(err, fmt.Errorf("rollback %s: %w", f.name, undoErr))
				}
			}
		}
		for _, f := range staged {
			_ = r.root.Remove(f.after)
			if f.before != "" {
				_ = r.root.Remove(f.before)
			}
		}
	}()
	for _, f := range files {
		if err := r.match(f.name, f.old, f.mode, f.create); err != nil {
			return err
		}
	}
	if err := verify(); err != nil {
		return err
	}
	for _, f := range files {
		staged = append(staged, stagedEdit{fileEdit: f})
		s := &staged[len(staged)-1]
		if !f.create {
			s.before, err = r.stage(f.name, f.old, f.mode)
			if err != nil {
				return err
			}
		}
		s.after, err = r.stage(f.name, f.text, f.mode)
		if err != nil {
			return err
		}
	}
	for _, f := range staged {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.match(f.name, f.old, f.mode, f.create); err != nil {
			return err
		}
		if f.create {
			err = r.root.Link(f.after, f.name) // fails if another writer created it
		} else {
			err = r.root.Rename(f.after, f.name)
		}
		if err != nil {
			return err
		}
		applied++
	}
	// The checkpoint observes only final edits, not staging names.
	for _, f := range staged {
		if f.create {
			if err := r.root.Remove(f.after); err != nil {
				return err
			}
		}
		if f.before != "" {
			if err := r.root.Remove(f.before); err != nil {
				return err
			}
		}
	}
	return checkpoint()
}
