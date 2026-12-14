//go:build livebench

package workflow

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

func TestR13Live(t *testing.T) {
	output, auth := os.Getenv("KAPELL_R13_REPORT_DIR"), os.Getenv("KAPELL_R13_AUTH_DIR")
	resume := os.Getenv("KAPELL_R13_RESUME") == "yes"
	if os.Getenv("KAPELL_R13_DESCRIBE") == "yes" {
		if !resume || output == "" {
			t.Fatal("resume requires a report directory")
		}
		v, err := r13ResumeState(output)
		if err != nil {
			t.Fatal(err)
		}
		if err := v.requireResumeBudget(); err != nil {
			t.Fatal(err)
		}
		remaining, review := v.stagesRemaining()
		if review && os.Getenv("KAPELL_R13_REPEAT_REVIEW") != "yes" {
			t.Fatal("one replacement review is required; use --repeat-review to authorize it separately")
		}
		t.Logf("Resume plan: %d turns already dispatched; at most %d more, including replacement review: %t.", v.turnsUsed(), remaining, review)
		return
	}
	if os.Getenv("KAPELL_R13_CONFIRM") != "yes" {
		t.Skip("run scripts/live-validation.sh from a regular macOS terminal")
	}
	if runtime.GOOS != "darwin" || os.Getenv("CODEX_SANDBOX") != "" || os.Getenv("CODEX_SANDBOX_NETWORK_DISABLED") == "1" {
		t.Fatal("R13 live inference requires macOS outside the Codex sandbox")
	}
	if output == "" || auth == "" {
		t.Fatal("R13 report and authorization directories are required")
	}
	lock, err := os.OpenFile(filepath.Join(output, ".r13.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal("R13 is already active for this report directory")
	}

	source := "unavailable"
	if os.Getenv("KAPELL_R13_SOURCE_GIT") == "available" {
		source = "available"
	}
	v := r13Validation{SourceGit: source, Profile: "economy", Planned: 6, TurnCeiling: r13Ceiling,
		Preflight: "incomplete", Scenarios: []*r13Scenario{}, checkpointDir: output}
	if resume {
		v, err = r13ResumeState(output)
		if err != nil {
			t.Fatal(err)
		}
		if err := v.requireResumeBudget(); err != nil {
			t.Fatal(err)
		}
		remaining, review := v.stagesRemaining()
		if remaining == 0 {
			t.Log("R13 has no dispatchable stages remaining")
			return
		}
		v.allowReview = review && os.Getenv("KAPELL_R13_REPEAT_REVIEW") == "yes"
		if review && !v.allowReview {
			t.Fatal("review requires --repeat-review")
		}
		if v.legacyReview {
			for _, name := range []string{"report.json", "report.md"} {
				path := filepath.Join(output, "original-"+name)
				if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
					data, err := os.ReadFile(filepath.Join(output, name))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
	defer func() {
		if err := v.report(output); err != nil {
			t.Error("could not write both R13 reports")
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 21*time.Minute)
	defer cancel()
	if err := r13ExistingQuota(ctx, auth); err != nil {
		v.Preflight = err.Error()
		t.Fatal(err)
	}
	scratch := filepath.Join(output, "run")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(scratch, "fixture")
	if _, err := os.Stat(repo); errors.Is(err, os.ErrNotExist) {
		if _, err := r13Fixture(ctx, scratch); err != nil {
			t.Fatal("independent Git fixture could not be created")
		}
	}
	_, revision, err := workspace.Locate(ctx, repo)
	if err != nil {
		t.Fatal("fixture Git revision unavailable")
	}
	stateDir := filepath.Join(scratch, "state")
	store, err := storage.Open(stateDir)
	if err != nil {
		t.Fatal("could not open isolated validation state")
	}
	defer store.Close()

	executable, err := os.Executable()
	if err != nil {
		t.Fatal("local fixture checker unavailable")
	}
	check := []string{executable, "-test.run=^TestR13FixtureCheck$", "--", "kapell-r13-fixture", revision, filepath.Join(runtime.GOROOT(), "bin", "go")}
	registry, err := providers.RegistryWithState(map[string]domain.ProviderConfig{
		chatGPTPlan: {Kind: chatGPTPlan}, "codex": {Kind: "codex", Transport: "app-server"},
	}, auth)
	if err != nil {
		t.Fatal("could not initialize the subscription transports")
	}
	plan, codex := registry[chatGPTPlan], registry["codex"]
	v.codexModel, err = r13Catalog(ctx, plan, codex, v.codexModel)
	if err != nil {
		v.Preflight = err.Error()
		t.Fatal(err)
	}
	v.Preflight = "authorization, catalog slugs and isolated Git fixture verified"
	if err := v.save(); err != nil {
		t.Fatal(err)
	}
	t.Logf("Selected Codex implementation model: %s (%s).", v.codexModel, r13Effort)
	if err := v.run(ctx, Engine{Store: store, Dir: stateDir}, repo, plan, codex, check); err != nil {
		t.Fatal(err)
	}
}

func r13ResumeState(dir string) (r13Validation, error) {
	v, err := r13Load(dir)
	if errors.Is(err, os.ErrNotExist) {
		return r13ReadLegacy(dir)
	}
	return v, err
}

func r13ExistingQuota(ctx context.Context, state string) error {
	path := filepath.Join(state, "state.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return errors.New("saved quota state unavailable")
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_pragma=busy_timeout(3000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return errors.New("saved quota state unavailable")
	}
	defer db.Close()
	for _, name := range []string{domain.SubscriptionQuota, "chatgpt-plan", "chatgpt-plan-responses"} {
		var reset int64
		err := db.QueryRowContext(ctx, "SELECT reset FROM quotas WHERE name=?", name).Scan(&reset)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return errors.New("saved quota state could not be read")
		}
		if reset == 0 || time.Now().Before(time.UnixMilli(reset)) {
			return errors.New("existing subscription quota pause; zero inference turns")
		}
	}
	return nil
}
