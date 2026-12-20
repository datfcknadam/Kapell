package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func editRepo(t *testing.T, files map[string]string) (string, string, workspace.Snapshot) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := workspace.Git(ctx, dir, args...)
		if err != nil {
			t.Fatal(args, err)
		}
		return strings.TrimSpace(out)
	}
	git("init", "-q")
	for name, text := range files {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "--", ".")
	git("-c", "user.name=Kapell Tests", "-c", "user.email=tests@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "Fixture")
	rev := git("rev-parse", "HEAD")
	snap, err := workspace.Changes(ctx, dir, rev, false)
	if err != nil {
		t.Fatal(err)
	}
	return dir, rev, snap
}

func TestStructuredEditOperations(t *testing.T) {
	const code = "package fixture\n\ntype Counter struct{}\n\nfunc (Counter) Count() int { return 1 }\n\nfunc Limit() int { return 2 }\n"
	const notes = "alpha beta gamma"
	dir, rev, snap := editRepo(t, map[string]string{"value.go": code, "notes.txt": notes})
	task := &domain.Task{Worktree: dir, Revision: rev, Native: &domain.NativeState{
		Fingerprint: snap.Fingerprint, Tools: map[string]int{},
	}}
	a := Action{Action: "edit", Summary: "Change declarations and add a test", Edits: []Edit{
		{Type: "replace_exact", Path: "notes.txt", Fingerprint: digest(notes), Old: "alpha", Text: "ALPHA"},
		{Type: "insert_before", Path: "notes.txt", Fingerprint: digest(notes), Old: "beta", Text: "["},
		{Type: "insert_after", Path: "notes.txt", Fingerprint: digest(notes), Old: "beta", Text: "]"},
		{Type: "replace_symbol", Path: "value.go", Fingerprint: digest(code), Symbol: "Counter.Count", Text: "func (Counter) Count()int{return 3}"},
		{Type: "replace_symbol", Path: "value.go", Fingerprint: digest(code), Symbol: "Limit", Text: "func Limit()int{return 4}"},
		{Type: "create_file", Path: "value_test.go", Text: "package fixture\nimport \"testing\"\nfunc TestCounter(t *testing.T){if (Counter{}).Count()!=3 {t.Fatal(\"count\")}}\n"},
	}}
	d := domain.NativeDiagnostic{}
	if err := applyAction(t.Context(), task, domain.NativeConfig{}.Defaults(), a, &d, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"notes.txt": "ALPHA [beta] gamma", "value.go": "func (Counter) Count() int { return 3 }\n\nfunc Limit() int { return 4 }", "value_test.go": "func TestCounter(t *testing.T) {\n\tif (Counter{}).Count() != 3 {"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !strings.Contains(string(got), want) {
			t.Errorf("%s contents = %q, err=%v", name, got, err)
		}
	}
	if d.Before == d.After || d.After != task.Native.Fingerprint || !task.Native.Validate {
		t.Fatalf("edit was not checkpointed: %+v", d)
	}
}

func TestStructuredEditRejectedWithoutWrites(t *testing.T) {
	const dup = "aaa"
	dir, rev, snap := editRepo(t, map[string]string{"notes.txt": dup, "policy/config.go": "package policy\n", "blob.data": "before\x00after"})
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	r, err := openRepository(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.root.Close()
	for _, tc := range []struct {
		name string
		ops  []Edit
		want string
	}{
		{"ambiguous overlapping match", []Edit{{Type: "replace_exact", Path: "notes.txt", Old: "aa", Text: "b", Fingerprint: digest(dup)}}, "must match once"},
		{"conflict", []Edit{
			{Type: "replace_exact", Path: "notes.txt", Old: dup, Text: "one", Fingerprint: digest(dup)},
			{Type: "insert_before", Path: "notes.txt", Old: dup, Text: "two", Fingerprint: digest(dup)},
		}, "overlapping operations"},
		{"traversal", []Edit{{Type: "create_file", Path: "../outside.txt", Text: "changed"}}, "invalid"},
		{"symlink", []Edit{{Type: "replace_exact", Path: "escape.txt", Old: "outside", Text: "changed", Fingerprint: digest("outside")}}, "unexpected file type"},
		{"protected", []Edit{{Type: "replace_exact", Path: "policy/config.go", Old: "policy", Text: "elsewhere", Fingerprint: digest("package policy\n")}}, "unauthorized"},
		{"new protected dependency", []Edit{{Type: "create_file", Path: "go.mod", Text: "module changed"}}, "unauthorized"},
		{"new dependency lock", []Edit{{Type: "create_file", Path: "Cargo.lock", Text: "changed"}}, "unauthorized"},
		{"binary target", []Edit{{Type: "replace_exact", Path: "blob.data", Old: "before", Text: "later", Fingerprint: digest("before\x00after")}}, "text read limit"},
		{"binary creation", []Edit{{Type: "create_file", Path: "new.data", Text: "\x01\x02"}}, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.planEdits(t.Context(), tc.ops, nil, 3, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
	if err := os.Remove(filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("user change"), 0600); err != nil {
		t.Fatal(err)
	}
	task := &domain.Task{Worktree: dir, Revision: rev, Native: &domain.NativeState{Fingerprint: snap.Fingerprint, Tools: map[string]int{}}}
	// The edited path is untouched, but the context's Git fingerprint is stale.
	a := Action{Action: "edit", Edits: []Edit{{Type: "create_file", Path: "new.txt", Text: "candidate"}}}
	err = applyAction(t.Context(), task, domain.NativeConfig{}.Defaults(), a, &domain.NativeDiagnostic{}, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "worktree changed") {
		t.Fatalf("unexpected result for stale context: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale edit created a file: %v", err)
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "outside" {
		t.Fatal("outside file changed")
	}
}

func TestStructuredEditRollsBackOnCheckpointFailure(t *testing.T) {
	dir, rev, snap := editRepo(t, map[string]string{"a.txt": "before", "b.txt": "before"})
	task := &domain.Task{Worktree: dir, Revision: rev, Native: &domain.NativeState{Fingerprint: snap.Fingerprint, Tools: map[string]int{}}}
	a := Action{Action: "edit", Edits: []Edit{
		{Type: "replace_exact", Path: "a.txt", Old: "before", Text: "after", Fingerprint: digest("before")},
		{Type: "replace_exact", Path: "b.txt", Old: "before", Text: "after", Fingerprint: digest("before")},
		{Type: "create_file", Path: "new.txt", Text: "candidate\n"},
	}}
	failure := errors.New("injected checkpoint failure")
	err := applyAction(t.Context(), task, domain.NativeConfig{}.Defaults(), a, &domain.NativeDiagnostic{}, func() error {
		applied, err := workspace.Changes(t.Context(), dir, rev, false)
		if err != nil || applied.FileCount != 3 {
			t.Fatalf("checkpoint did not see three applied edits: %v, %v", applied, err)
		}
		return failure
	})
	after, readErr := workspace.Changes(t.Context(), dir, rev, false)
	if !errors.Is(err, failure) || readErr != nil || after.Fingerprint != snap.Fingerprint || task.Native.Validate {
		t.Fatalf("rollback failed: %v, %v, %+v", err, readErr, after)
	}
	a.Edits[2] = Edit{Type: "create_file", Path: "bad.go", Text: "package fixture\nfunc {"}
	err = applyAction(t.Context(), task, domain.NativeConfig{}.Defaults(), a, &domain.NativeDiagnostic{}, func() error { return nil })
	after, readErr = workspace.Changes(t.Context(), dir, rev, false)
	if err == nil || !strings.Contains(err.Error(), "gofmt") || readErr != nil || after.Fingerprint != snap.Fingerprint {
		t.Fatalf("invalid Go touched the worktree: %v, %v, %+v", err, readErr, after)
	}
}

func TestNativeDiagnosticBodyPermissionsAndRetention(t *testing.T) {
	const id = "39b215b0-6a18-4c72-80aa-cbf989ecf616"
	dir := t.TempDir()
	if saveBody(dir, id, 1, `{"authorization":"Bearer sample-secret-value"}`) != "" {
		t.Fatal("authorization text was stored")
	}
	body := saveBody(dir, id, 2, `{"action":"complete","summary":"sample response"}`)
	if body == "" {
		t.Fatal("body was not saved")
	}
	parent := filepath.Join(dir, diagnosticDirectory)
	full := filepath.Join(parent, body)
	for p, perm := range map[string]os.FileMode{parent: 0700, full: 0600} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != perm {
			t.Fatalf("unexpected diagnostic permissions for %s: %v, %v", p, info, err)
		}
	}
	pruneBodies(dir, time.Now().Add(diagnosticTTL+time.Hour))
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatalf("expired response retained: %v", err)
	}
}

func TestNativeDiagnosticsRetainParseAndUsage(t *testing.T) {
	dir, rev, snap := editRepo(t, map[string]string{"value.go": "package fixture\n\nfunc Clamp(n int) int { return n }\n"})
	cfg := domain.NativeConfig{}.Defaults()
	task := &domain.Task{Worktree: dir, Revision: rev, Handoff: domain.Handoff{Objective: "Fix Clamp in value.go."},
		Native: &domain.NativeState{}, Config: domain.Config{Native: &cfg, Resources: domain.ResourceBudget{MaxTurns: 1}}}
	input := int64(17)
	state, _, err := Run(t.Context(), task, Loop{
		Infer: func(context.Context, string, int, string) (domain.Response, error) {
			return domain.Response{ID: "resp_test123", Text: `{"version":2,"action":"edit","edits":[{"type":"create_file","text":"package fixture"}]}`, Usage: domain.Usage{Input: &input}}, nil
		},
	})
	if err != nil || state != "waiting_for_user" || len(task.Native.Diagnostics) != 1 {
		t.Fatalf("invalid action result: %v %v %+v", state, err, task.Native.Diagnostics)
	}
	d := task.Native.Diagnostics[0]
	if d.Parse != "rejected" || d.ResponseID != "resp_test123" || d.Attempt != 1 || d.Version != 2 ||
		d.Before != snap.Fingerprint || d.After != snap.Fingerprint || d.Usage.Input == nil || *d.Usage.Input != 17 || d.Body != "" ||
		!strings.Contains(d.Reason, "invalid native action") {
		t.Fatalf("incomplete diagnostic: %+v", d)
	}
}

func TestStructuredEditRequiresExplicitText(t *testing.T) {
	fingerprint := digest("remove this")
	base := `{"version":2,"action":"edit","edits":[{"type":"replace_exact","path":"notes.txt","old":"remove","fingerprint":"` + fingerprint + `"`
	for _, suffix := range []string{"", `,"text":null`, `,"text":"","unexpected":true`} {
		if _, err := Parse(base + suffix + `}],"summary":"remove text"}`); err == nil {
			t.Errorf("accepted invalid replacement %q", suffix)
		}
	}
	a, err := Parse(base + `,"text":""}],"summary":"remove text"}`)
	if err != nil || len(a.Edits) != 1 || a.Edits[0].Text != "" {
		t.Fatalf("explicit empty replacement rejected: %+v, %v", a, err)
	}
}
