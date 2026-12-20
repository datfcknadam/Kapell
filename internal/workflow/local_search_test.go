package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"kapell/internal/domain"
)

func TestLargestFileRouteWithoutRepository(t *testing.T) {
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{
		Classifier: domain.ClassifierConfig{Mode: "llm"},
	}}
	for _, objective := range []string{
		"найти самый большой файл на компьютере",
		"Найди самый большой файл на компьютере",
		"Покажи крупнейший файл на моём компьютере, пожалуйста!",
		"Какой самый тяжёлый файл на компьютере?",
		"Найди самый большой по размеру файл на моём ПК.",
		"Please find the largest file on my computer",
		"What is the biggest file on this machine?",
	} {
		turn, err := ExplainRoute(t.Context(), t.TempDir(), objective, cfg, "")
		if err != nil || turn.Mode != domain.ExecutionLocal || turn.Kind != domain.KindLargestFile {
			t.Fatalf("objective=%q route=%+v err=%v", objective, turn, err)
		}
	}
	for _, objective := range []string{
		"как найти самый большой файл на компьютере?",
		"напиши программу для поиска самого большого файла на компьютере",
		"найди самый большой файл на компьютере и удали его",
		"найди самый большой файл в репозитории",
		"how to find the biggest file on my computer",
	} {
		if kind, _ := localIntent(objective); kind == domain.KindLargestFile {
			t.Fatalf("unrelated objective was dispatched as local search: %q", objective)
		}
	}
	if _, err := ExplainRoute(t.Context(), t.TempDir(), "найти самый большой файл на компьютере", cfg, domain.ExecutionFast); err == nil {
		t.Fatal("explicit incompatible mode must be rejected")
	}
}

func TestLargestFileAutoRunsWithoutProviderOrProjectChecks(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("local disk search supports macOS and Linux")
	}
	e, _ := setup(t)
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		t.Fatal("system metadata search attempted to initialize a model provider")
		return nil, nil
	}
	// The production runtime enumerates local volumes with df. Point the
	// test's catalog at one disposable volume and use the real local find.
	mount := filepath.Join(t.TempDir(), "disk with spaces")
	if err := os.Mkdir(mount, 0700); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(mount, "largest.bin")
	for path, size := range map[string]int{large: 50, filepath.Join(mount, "small.bin"): 5} {
		if err := os.WriteFile(path, make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	df := "#!/bin/sh\nprintf '%s\\n' 'Filesystem 512-blocks Used Available Capacity Mounted on' " +
		"'" + strings.ReplaceAll(fmt.Sprintf("/dev/diskfixture 100 1 99 1%% %s", mount), "'", "'\"'\"'") + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "df"), []byte(df), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := domain.Config{
		ContextBytes: 8192,
		Routing:      domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "llm"}},
		// A system query must not run unrelated repository checks.
		Checks: [][]string{{"nonexistent-kapell-fixture-command"}},
	}
	const objective = "найти самый большой файл на компьютере"
	task, err := e.NewAuto(t.Context(), t.TempDir(), objective, cfg, ModelOverride{})
	if err != nil || task.Repo != "" || task.Worktree != "" || task.Turns[0].Mode != domain.ExecutionLocal ||
		task.Turns[0].Classification == nil || task.Turns[0].Classification.Requested {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || len(task.Attempts) != 0 || !task.Results[0].Passed ||
		!strings.Contains(task.Results[0].Text, large) || !strings.Contains(task.Results[0].Text, "50 bytes") {
		t.Fatalf("state=%s result=%+v attempts=%d err=%v", task.State, task.Results[0], len(task.Attempts), err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{FollowUp: objective})
	if err != nil || task.State != "completed" || len(task.Turns) != 2 || len(task.Attempts) != 0 || task.Worktree != "" {
		t.Fatalf("follow-up state=%s turns=%d err=%v", task.State, len(task.Turns), err)
	}
	if err := os.WriteFile(filepath.Join(bin, "df"), []byte("#!/bin/sh\nprintf '%s\\n' 'Filesystem 512-blocks Used Available Capacity Mounted on'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	failed, err := e.NewAuto(t.Context(), t.TempDir(), objective, cfg, ModelOverride{})
	if err == nil {
		failed, err = e.Run(t.Context(), failed.ID, Options{})
	}
	if err != nil || failed.State != "failed" || len(failed.Attempts) != 0 || !strings.Contains(failed.Message, "no local disk mounts") {
		t.Fatalf("local failure state=%s message=%s attempts=%d err=%v", failed.State, failed.Message, len(failed.Attempts), err)
	}
}
