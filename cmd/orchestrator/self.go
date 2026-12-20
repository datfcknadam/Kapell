package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"kapell/internal/domain"
	"kapell/internal/workflow"
	"kapell/internal/workspace"
)

type selfCandidate struct {
	Repo        string    `json:"repo"`
	Source      string    `json:"source"`
	Revision    string    `json:"revision"`
	Fingerprint string    `json:"fingerprint"`
	Task        string    `json:"task,omitempty"`
	Digest      string    `json:"sha256"`
	Validated   time.Time `json:"validated_at,omitzero"`
}

type selfRelease struct {
	Digest   string `json:"sha256"`
	Previous string `json:"previous_sha256,omitempty"`
}

func selfCommand(state stateCommand, stateDir, policy func() string) *cobra.Command {
	c := &cobra.Command{Use: "self", Short: "Build and install checked local Kapell releases"}
	var repo, taskID string
	for _, action := range []string{"status", "build", "validate", "promote", "rollback"} {
		sub := &cobra.Command{Use: action, Args: cobra.NoArgs}
		if action == "build" {
			sub.Flags().StringVar(&repo, "repo", "", "clean, developer-reviewed Kapell Git checkout")
			sub.Flags().StringVar(&taskID, "task", "", "accepted Kapell task ID")
			sub.MarkFlagsMutuallyExclusive("repo", "task")
			sub.MarkFlagsOneRequired("repo", "task")
		}
		if action == "promote" || action == "rollback" {
			sub.Use += " <sha256>"
			sub.Args = cobra.ExactArgs(1)
		}
		sub.RunE = state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			dir, err := filepath.Abs(filepath.Join(stateDir(), "self"))
			if err != nil {
				return err
			}
			return manageSelf(cmd, e, dir, action, repo, taskID, args)
		})
		c.AddCommand(sub)
	}
	c.AddCommand(optimizationCommand(state, policy))
	return c
}

func manageSelf(cmd *cobra.Command, e workflow.Engine, dir, action, repo, taskID string, args []string) error {
	path := filepath.Join(dir, "candidate.json")
	current := filepath.Join(dir, "current")
	var candidate selfCandidate
	var active selfRelease
	if action != "status" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		lock := filepath.Join(dir, "operation.lock")
		if err := os.Mkdir(lock, 0700); err != nil {
			return fmt.Errorf("acquire self operation lock: %w", err)
		}
		defer os.Remove(lock)
	}
	if action != "build" {
		if err := readSelfJSON(filepath.Join(current, "release.json"), &active); err != nil {
			return err
		}
		if action != "rollback" {
			if err := readSelfJSON(path, &candidate); err != nil {
				return err
			}
		}
	}
	ctx := cmd.Context()
	switch action {
	case "status":
		return printJSON(cmd.OutOrStdout(), map[string]any{
			"stable": filepath.Join(current, "kapell"), "active": active, "candidate": candidate,
		})
	case "build":
		candidate.Task = taskID
		if repo != "" {
			root, rev, err := workspace.Locate(ctx, repo)
			if err != nil {
				return err
			}
			candidate.Source, candidate.Repo, candidate.Revision = root, root, rev
		}
		fingerprint, err := candidate.verifySource(ctx, e)
		if err != nil {
			return err
		}
		candidate.Fingerprint = fingerprint
		build, err := os.MkdirTemp(dir, "build-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(build)
		binary := filepath.Join(build, "kapell")
		if err := selfGo(cmd, candidate.Source, "build", "-mod=readonly", "-o", binary, "./cmd/orchestrator"); err != nil {
			return err
		}
		if _, err := candidate.verifySource(ctx, e); err != nil {
			return err
		}
		candidate.Digest, err = selfDigest(binary)
		if err != nil {
			return err
		}
		if err := os.Chmod(binary, 0500); err != nil {
			return err
		}
		if err := os.Link(binary, selfBinary(dir, candidate.Digest)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := verifySelfBinary(dir, candidate.Digest); err != nil {
			return err
		}
	case "validate", "promote":
		if action == "promote" && (candidate.Validated.IsZero() || args[0] != candidate.Digest) {
			return errors.New("pass the SHA-256 of the validated candidate to promote it")
		}
		if err := verifySelfBinary(dir, candidate.Digest); err != nil {
			return err
		}
		if _, err := candidate.verifySource(ctx, e); err != nil {
			return err
		}
		if action == "promote" {
			return activateSelf(dir, candidate.Digest, active.Digest, cmd.OutOrStdout())
		}
		candidate.Validated = time.Time{}
		if err := writeSelfJSON(path, candidate); err != nil {
			return err
		}
		started := time.Now()
		if err := selfGo(cmd, candidate.Source, "test", "-mod=readonly", "-count=1", "./..."); err != nil {
			return errors.Join(err, candidate.recordTests(e, started, false))
		}
		if err := candidate.recordTests(e, started, true); err != nil {
			return err
		}
		smoke := exec.CommandContext(ctx, selfBinary(dir, candidate.Digest), "--help")
		smoke.Stdout, smoke.Stderr = io.Discard, cmd.ErrOrStderr()
		if err := smoke.Run(); err != nil {
			return err
		}
		if _, err := candidate.verifySource(ctx, e); err != nil {
			return err
		}
		if err := verifySelfBinary(dir, candidate.Digest); err != nil {
			return err
		}
		candidate.Validated = time.Now()
	case "rollback":
		if active.Previous == "" || args[0] != active.Previous {
			return errors.New("pass the previous stable SHA-256 shown by self status")
		}
		if err := verifySelfBinary(dir, active.Previous); err != nil {
			return err
		}
		return activateSelf(dir, active.Previous, active.Digest, cmd.OutOrStdout())
	}
	if err := writeSelfJSON(path, candidate); err != nil {
		return err
	}
	return printJSON(cmd.OutOrStdout(), candidate)
}

func (c selfCandidate) recordTests(e workflow.Engine, started time.Time, passed bool) error {
	if c.Task == "" {
		return nil
	}
	return e.RecordSelfTests(c.Task, domain.SelfTestRun{
		Digest: c.Digest, Fingerprint: c.Fingerprint, At: started,
		DurationMS: time.Since(started).Milliseconds(), Passed: passed,
	})
}

func (c *selfCandidate) verifySource(ctx context.Context, e workflow.Engine) (string, error) {
	if c.Task != "" {
		t, err := e.Store.Get(c.Task)
		if err != nil {
			return "", err
		}
		if !t.SelfHosting || t.State != "completed" || len(t.Decisions) == 0 || t.Worktree == "" {
			return "", errors.New("self build requires a completed and accepted Kapell task")
		}
		decision := t.Decisions[len(t.Decisions)-1]
		if decision.Outcome != "accepted" || decision.Turn != len(t.Turns) || decision.Fingerprint == "" {
			return "", errors.New("accept the current task result first")
		}
		c.Repo, c.Source, c.Revision = t.Repo, t.Worktree, t.Revision
		if c.Fingerprint != "" && c.Fingerprint != decision.Fingerprint {
			return "", errors.New("accepted task snapshot changed; rebuild the candidate")
		}
		c.Fingerprint = decision.Fingerprint
		if _, err := os.Stat(c.Source); err != nil {
			return "", err
		}
		if err := workspace.Prepare(ctx, c.Repo, c.Revision, c.Source); err != nil {
			return "", err
		}
		if err := workspace.SelfChanges(ctx, c.Source, c.Revision); err != nil {
			return "", err
		}
	}
	root, rev, err := workspace.Locate(ctx, c.Source)
	if err != nil {
		return "", err
	}
	if root != c.Source || rev != c.Revision {
		return "", errors.New("candidate source root or HEAD changed")
	}
	ok, err := workspace.IsKapell(ctx, root, rev)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("expected the existing Kapell Git repository")
	}
	snap, err := workspace.Changes(ctx, root, rev, false)
	if err != nil {
		return "", err
	}
	if c.Task == "" {
		untracked, err := workspace.Git(ctx, root, "ls-files", "--others", "-z")
		if err != nil {
			return "", err
		}
		if snap.FileCount != 0 || untracked != "" {
			return "", errors.New("use a clean committed Kapell worktree, including ignored files")
		}
	}
	if c.Task != "" && snap.FileCount == 0 {
		return "", errors.New("self-hosting task produced no changes")
	}
	if c.Fingerprint != "" && snap.Fingerprint != c.Fingerprint {
		return "", errors.New("source differs from the accepted or built snapshot")
	}
	return snap.Fingerprint, nil
}

func selfGo(cmd *cobra.Command, dir string, args ...string) error {
	run := exec.CommandContext(cmd.Context(), "go", args...)
	run.Dir = dir
	run.Env = append(workspace.Env(false), "GOENV=off", "GOTOOLCHAIN=local", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
	run.Stdout, run.Stderr = cmd.ErrOrStderr(), cmd.ErrOrStderr()
	return run.Run()
}

func selfBinary(dir, digest string) string { return filepath.Join(dir, "kapell-"+digest) }

func selfDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func verifySelfBinary(dir, digest string) error {
	if len(digest) != 64 || strings.IndexFunc(digest, func(r rune) bool { return !strings.ContainsRune("0123456789abcdef", r) }) >= 0 {
		return errors.New("no valid candidate SHA-256")
	}
	observed, err := selfDigest(selfBinary(dir, digest))
	if err != nil {
		return err
	}
	if observed != digest {
		return errors.New("binary SHA-256 changed")
	}
	return nil
}

func activateSelf(dir, digest, previous string, out io.Writer) error {
	if digest == previous {
		fmt.Fprintln(out, filepath.Join(dir, "current", "kapell"))
		return nil
	}
	release, err := os.MkdirTemp(dir, "release-")
	if err != nil {
		return err
	}
	activated := false
	defer func() {
		if !activated {
			os.RemoveAll(release)
		}
	}()
	if err := writeSelfJSON(filepath.Join(release, "release.json"), selfRelease{Digest: digest, Previous: previous}); err != nil {
		return err
	}
	if err := os.Symlink(filepath.Join("..", "kapell-"+digest), filepath.Join(release, "kapell")); err != nil {
		return err
	}
	link := filepath.Join(release, "next")
	if err := os.Symlink(filepath.Base(release), link); err != nil {
		return err
	}
	if err := os.Rename(link, filepath.Join(dir, "current")); err != nil {
		return err
	}
	activated = true
	fmt.Fprintln(out, filepath.Join(dir, "current", "kapell"))
	return nil
}

func readSelfJSON(path string, value any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, value)
}

func writeSelfJSON(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), "metadata-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(value), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
