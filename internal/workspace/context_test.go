package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func contextFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "context fixture"}} {
		if _, err := Git(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestContextSelectionCurrentWorktreeAndSafety(t *testing.T) {
	dir := contextFixture(t, map[string]string{
		"a/ref.go":         "package a\n// calculateLimit is used here\n",
		"z/impl.go":        "package z\n" + strings.Repeat("// padding for context fixture\n", 200) + "func calculateLimit() int { return 73 }\n",
		"z/other.go":       "package z\nfunc calculateLimit() int { return 0 }\n",
		"z/credentials.go": "package z\nfunc calculateLimit() int { return 999 }\n",
		".gitignore":       "ignored.go\n",
	})
	if err := os.WriteFile(filepath.Join(dir, "z/impl.go"), []byte("package z\n"+strings.Repeat("// padding for context fixture\n", 200)+"func calculateLimit() int { return 81 }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ignored.go"), []byte("func calculateLimit() int { return 982 }"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("z/credentials.go", filepath.Join(dir, "alias.go")); err != nil {
		t.Fatal(err)
	}
	q := ContextQuery{Objective: "Locate calculateLimit in z/impl.go", Bytes: 1024, MaxFiles: 12}
	selection, err := SelectContext(t.Context(), dir, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(selection.Files) == 0 || selection.Files[0].Path != "z/impl.go" || !strings.Contains(selection.Snippets["z/impl.go"], "return 81") || strings.Contains(selection.Snippets["z/impl.go"], "return 73") {
		t.Fatalf("current target not selected: %+v", selection)
	}
	if selection.SnippetBytes > q.Bytes {
		t.Fatalf("budget exceeded: %d", selection.SnippetBytes)
	}
	for _, file := range selection.Files {
		if file.Path == "ignored.go" || file.Path == "alias.go" || Sensitive(file.Path) {
			t.Fatalf("unsafe candidate: %+v", file)
		}
	}
	q = ContextQuery{Objective: "Что делает эта функция?", Previous: "calculateLimit in z/impl.go", Bytes: 1024, MaxFiles: 4}
	selection, err = SelectContext(t.Context(), dir, q)
	if err != nil || len(selection.Files) == 0 || selection.Snippets["z/impl.go"] == "" {
		t.Fatalf("previous request not recovered: %+v %v", selection, err)
	}
	selection, err = SelectContext(t.Context(), dir, ContextQuery{Objective: "Locate calculateLimit", MaxFiles: 4})
	if err != nil || len(selection.Files) == 0 || len(selection.Snippets) != 0 {
		t.Fatalf("metadata-only selection: %+v %v", selection, err)
	}
}

func TestContextSelectionUsesTextRegardlessOfExtension(t *testing.T) {
	dir := contextFixture(t, map[string]string{
		"lib/limit.zig": "pub fn clamp(n: i32) i32 { return @max(0, n); }\n",
		"script":        "clamp() { return 0; }\n",
		"blob.data":     "clamp\x00\x01\x02",
		".npmrc":        "clamp-credential-fixture",
	})
	selection, err := SelectContext(t.Context(), dir, ContextQuery{Objective: "Explain clamp in limit.zig, script, blob.data and .npmrc", Bytes: 2048})
	if err != nil || !strings.Contains(selection.Snippets["lib/limit.zig"], "@max") || !strings.Contains(selection.Snippets["script"], "return 0") {
		t.Fatalf("missing text evidence: %+v %v", selection, err)
	}
	if _, ok := selection.Snippets["blob.data"]; ok {
		t.Fatal("binary evidence was included")
	}
	for _, candidate := range selection.Files {
		if candidate.Path == ".npmrc" {
			t.Fatal("credential file was selected")
		}
	}
}

func TestContextRetrievalComparison(t *testing.T) {
	files := make(map[string]string)
	for i := 0; i < 120; i++ {
		files[fmt.Sprintf("m/filler%03d.go", i)] = "package filler\n// unrelated fixture\n"
	}
	type sample struct{ objective, file, marker, previous string }
	var cases []sample
	for i := 0; i < 12; i++ {
		folder := "a"
		if i >= 6 {
			folder = "z"
		}
		name := fmt.Sprintf("%s/implementation%02d.go", folder, i)
		symbol := fmt.Sprintf("LookupItem%02d", i)
		if i%2 == 1 {
			symbol = fmt.Sprintf("lookupItem%02d", i)
		}
		marker := fmt.Sprintf("return %d", 100+i)
		prefix := "package fixture\n"
		if i%3 != 0 {
			prefix += strings.Repeat("// intervening documentation\n", 160)
		}
		files[name] = prefix + fmt.Sprintf("func %s() int { %s }\n", symbol, marker)
		cases = append(cases, sample{"Where is " + symbol + " declared?", name, marker, ""}, sample{"Explain " + symbol + " in " + name, name, marker, ""}, sample{"What does it return?", name, marker, "Locate " + symbol})
	}
	dir := contextFixture(t, files)
	_, rev, err := Locate(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := Changes(t.Context(), dir, rev, false)
	if err != nil {
		t.Fatal(err)
	}
	var baselineHits, engineHits, baselineBytes, engineBytes int
	var baselineTime, engineTime time.Duration
	for _, c := range cases {
		start := time.Now()
		list, err := legacyRelevant(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		matched := legacySymbolFiles(t.Context(), dir, list, c.objective, c.previous)
		old := legacySnippetCache{}.ContextSnippets(t.Context(), dir, c.objective, rev, snap, list, matched, 4000, true)
		baselineTime += time.Since(start)
		if strings.Contains(old[c.file], c.marker) {
			baselineHits++
		}
		for k, v := range old {
			baselineBytes += len(k) + len(v)
		}
		start = time.Now()
		selection, err := SelectContext(t.Context(), dir, ContextQuery{Objective: c.objective, Previous: c.previous, Bytes: 4000, MaxFiles: 12})
		engineTime += time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(selection.Snippets[c.file], c.marker) {
			engineHits++
		} else {
			t.Errorf("missing expected evidence %s for %q: %+v", c.file, c.objective, selection.Files)
		}
		engineBytes += selection.SnippetBytes
		if selection.SnippetBytes > 4000 {
			t.Fatal("context budget exceeded")
		}
	}
	t.Logf("scenarios=%d baseline_hits=%d engine_hits=%d baseline_excerpt_bytes=%d engine_excerpt_bytes=%d baseline_ms=%d engine_ms=%d", len(cases), baselineHits, engineHits, baselineBytes, engineBytes, baselineTime.Milliseconds(), engineTime.Milliseconds())
}

func TestContextExcerptMultipleDeclarations(t *testing.T) {
	text := "package sample\nfunc FirstValue() int { return 73 }\n" + strings.Repeat("// unrelated implementation\n", 200) + "func SecondValue() int { return 81 }\n"
	excerpt := contextExcerpt(text, []string{"FirstValue", "SecondValue"}, nil, 1024)
	if len(excerpt) > 1024 || !strings.Contains(excerpt, "return 73") || !strings.Contains(excerpt, "return 81") {
		t.Fatalf("multiple targets lost under the budget: %q", excerpt)
	}
}

func TestPinnedContextIgnoresUncommittedSource(t *testing.T) {
	dir := contextFixture(t, map[string]string{"value.go": "package sample\nfunc PinnedValue() int { return 73 }\n"})
	_, rev, err := Locate(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "value.go"), []byte("package sample\nfunc DirtyValue() int { return 81 }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.go"), []byte("package sample\nfunc PinnedValue() int { return 99 }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	selection, err := SelectContext(t.Context(), dir, ContextQuery{Objective: "Where is PinnedValue declared?", Revision: rev, MaxFiles: 4})
	if err != nil || len(selection.Files) != 1 || selection.Files[0].Path != "value.go" || len(selection.Snippets) != 0 {
		t.Fatalf("pinned source selection: %+v %v", selection, err)
	}
	selection, err = SelectContext(t.Context(), dir, ContextQuery{Objective: "Where is DirtyValue declared?", Revision: rev, MaxFiles: 4})
	if err != nil || len(selection.Files) != 0 {
		t.Fatalf("dirty source affected the pinned task: %+v %v", selection, err)
	}
}
