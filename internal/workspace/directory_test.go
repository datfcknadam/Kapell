package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDirectoryWorkspaceWithoutGit(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	for name, data := range map[string]string{
		"README.md": "Current milestone\n", "main.txt": "before\n", "CredentialStore.kt": "class CredentialStore\n", ".env": "SECRET=private\n",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// No Git or ripgrep on PATH exercises the portable directory implementation.
	t.Setenv("PATH", t.TempDir())
	root, revision, err := LocateProject(ctx, source)
	if err != nil || revision != DirectoryRevision {
		t.Fatalf("root=%q revision=%q: %v", root, revision, err)
	}
	tree := filepath.Join(t.TempDir(), "workspace")
	if err := Prepare(ctx, root, revision, tree); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tree, ".env")); !os.IsNotExist(err) {
		t.Fatalf("secret copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tree, "CredentialStore.kt")); err != nil {
		t.Fatal(err)
	}
	before, err := Changes(ctx, tree, revision, true)
	if err != nil || before.FileCount != 0 {
		t.Fatalf("initial: %+v %v", before, err)
	}
	if err := os.WriteFile(filepath.Join(tree, "main.txt"), []byte("after\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "new.txt"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(tree, "README.md")); err != nil {
		t.Fatal(err)
	}
	after, err := Changes(ctx, tree, revision, true)
	if err != nil || after.FileCount != 3 || !slices.Equal(after.Files, []string{"README.md", "main.txt", "new.txt"}) || before.Fingerprint == after.Fingerprint || !strings.Contains(after.Diff, "after") {
		t.Fatalf("changes: %+v %v", after, err)
	}
	if err := CheckDiff(ctx, tree, revision); err != nil {
		t.Fatal(err)
	}
	if err := Prepare(ctx, root, revision, tree); err != nil {
		t.Fatal(err)
	}
	resumed, err := Changes(ctx, tree, revision, false)
	if err != nil || resumed.Fingerprint != after.Fingerprint {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	if err := os.WriteFile(filepath.Join(source, "main.txt"), []byte("user change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	if err := RestoreDirectory(ctx, tree, restored); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(restored, "main.txt"))
	if err != nil || string(data) != "before\n" {
		t.Fatalf("restore: %q %v", data, err)
	}
	selection, err := SelectContext(ctx, restored, ContextQuery{Directory: true, Architecture: true, Bytes: 4096})
	if err != nil || !strings.Contains(selection.Snippets["README.md"], "Current milestone") {
		t.Fatalf("context: %+v %v", selection, err)
	}
	if err := os.WriteFile(filepath.Join(restored, "main.txt"), []byte("bad \n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CheckDiff(ctx, restored, revision); err == nil {
		t.Fatal("whitespace change accepted")
	}
}

func TestLocateProjectDoesNotDowngradeBrokenGit(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, ".git"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LocateProject(t.Context(), source); err == nil {
		t.Fatal("broken Git metadata accepted")
	}
}

func TestRuntimeTemporaryFilesDoNotAlterWorkspaceFingerprint(t *testing.T) {
	for _, git := range []bool{false, true} {
		name := "directory"
		if git {
			name = "git"
		}
		t.Run(name, func(t *testing.T) {
			var dir, revision string
			if git {
				dir = contextFixture(t, map[string]string{"source.txt": "old\n"})
				_, revision, _ = Locate(t.Context(), dir)
			} else {
				source := t.TempDir()
				if err := os.WriteFile(filepath.Join(source, "source.txt"), []byte("old\n"), 0600); err != nil {
					t.Fatal(err)
				}
				dir = filepath.Join(t.TempDir(), "work")
				revision = DirectoryRevision
				if err := Prepare(t.Context(), source, revision, dir); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "source.txt"), []byte("new\n"), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := Changes(t.Context(), dir, revision, false)
			if err != nil {
				t.Fatal(err)
			}
			tmp, err := os.MkdirTemp(dir, RuntimeTempPrefix)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tmp, "cache"), []byte("scratch\n"), 0600); err != nil {
				t.Fatal(err)
			}
			after, err := Changes(t.Context(), dir, revision, false)
			if err != nil || after.Fingerprint != before.Fingerprint || after.FileCount != before.FileCount {
				t.Fatalf("temp changed fingerprint: before=%+v after=%+v err=%v", before, after, err)
			}
		})
	}
}
