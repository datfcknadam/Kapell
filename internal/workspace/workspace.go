package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

var (
	sensitive   = regexp.MustCompile(`(?i)(^|/)(\.env([./]|$)|\.git([/]|$)|\.codex([/]|$)|\.aws([/]|$)|auth/chatgpt([/]|$)|\.ssh([/]|$)|\.(netrc|npmrc|pypirc|gnupg|kube|docker)(/|$)|[^/]*(secret|credential|token)[^/]*($|/)|[^/]+\.(pem|key|p12|pfx)(/|$)|id_(rsa|ed25519)(/|$))`)
	secretValue = regexp.MustCompile(`(?i)(-----BEGIN [^-]+PRIVATE KEY-----|\b(sk-(proj-)?[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9_]{12,}|github_pat_[a-z0-9_]{12,}|AKIA[A-Z0-9]{16})\b|(api[_-]?key|password|secret|access[_-]?token|authorization)\s*[:=]\s*["']?[^\s"',;]{6,}|\bbearer\s+[a-z0-9_.-]{10,})`)
)

func Sensitive(path string) bool { return sensitive.MatchString(filepath.ToSlash(path)) }

func Clean(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if secretValue.MatchString(line) {
			lines[i] = "[redacted]"
		}
	}
	return strings.ToValidUTF8(strings.Join(lines, "\n"), "")
}

func Limit(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func Env(codex bool) []string {
	keys := []string{"PATH", "HOME", "USERPROFILE", "SYSTEMROOT", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL", "GOCACHE", "GOMODCACHE"}
	if codex {
		keys = append(keys, "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS")
	}
	var env []string
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

type bounded struct {
	buf       bytes.Buffer
	remaining int
	truncated bool
}

func (b *bounded) Write(p []byte) (int, error) {
	n := min(len(p), b.remaining)
	b.buf.Write(p[:n])
	b.remaining -= n
	b.truncated = b.truncated || n < len(p)
	return len(p), nil
}

func Git(ctx context.Context, dir string, args ...string) (string, error) {
	return git(ctx, dir, 4<<20, args...)
}

func git(ctx context.Context, dir string, limit int, args ...string) (string, error) {
	return gitInput(ctx, dir, limit, nil, args...)
}

func GitInput(ctx context.Context, dir string, input io.Reader, args ...string) (string, error) {
	return gitInput(ctx, dir, 8192, input, args...)
}

func gitInput(ctx context.Context, dir string, limit int, input io.Reader, args ...string) (string, error) {
	base := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "protocol.file.allow=never", "-c", "color.ui=false"}
	cmd := Command(ctx, "git", append(base, args...)...)
	cmd.Dir = dir
	cmd.Env = append(Env(false), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	out := bounded{remaining: limit}
	cmd.Stdout, cmd.Stdin = &out, input
	var stderr bounded
	if input != nil {
		stderr.remaining = 1024
		cmd.Stderr = &stderr
	}
	err := cmd.Run()
	if err != nil {
		if stderr.buf.Len() > 0 {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, Clean(stderr.buf.String()))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	if out.truncated {
		return "", fmt.Errorf("git %s exceeded output limit", args[0])
	}
	return out.buf.String(), nil
}

func Locate(ctx context.Context, path string) (string, string, error) {
	dir, err := Git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	dir = strings.TrimRight(dir, "\r\n")
	rev, err := Git(ctx, dir, "rev-parse", "--verify", "HEAD")
	return dir, strings.TrimSpace(rev), err
}

func Prepare(ctx context.Context, repo, revision, path string) error {
	if revision == DirectoryRevision {
		return prepareDirectory(ctx, repo, repo, path)
	}
	if info, err := os.Lstat(path); err == nil {
		dir, head, err := Locate(ctx, path)
		if err != nil || !info.IsDir() || head != revision {
			return fmt.Errorf("existing task worktree does not match expected root and revision")
		}
		root, err := os.Stat(dir)
		if err != nil || !os.SameFile(info, root) {
			return fmt.Errorf("existing task worktree has an unexpected root")
		}
		repoGit, err := Git(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return err
		}
		treeGit, err := Git(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return err
		}
		baseInfo, err := os.Stat(strings.TrimRight(repoGit, "\r\n"))
		if err != nil {
			return err
		}
		treeInfo, err := os.Stat(strings.TrimRight(treeGit, "\r\n"))
		if err != nil || !os.SameFile(baseInfo, treeInfo) {
			return fmt.Errorf("existing worktree is associated with a different repository")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	_, err := Git(ctx, repo, "worktree", "add", "--detach", path, revision)
	return err
}

func paths(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\x00"), "\x00")
}

type Snapshot struct {
	FileCount   int
	Fingerprint string
	Digests     map[string]string
	Files       []string
	Diff        string
}

// RuntimeTempPrefix is reserved for ephemeral executor-owned workspace files.
const RuntimeTempPrefix = ".kapell-tmp-"

func RuntimeTempPath(name string) bool {
	first, _, _ := strings.Cut(filepath.ToSlash(name), "/")
	return strings.HasPrefix(first, RuntimeTempPrefix)
}

func Changes(ctx context.Context, dir, revision string, sendDiff bool, baseline ...string) (Snapshot, error) {
	if revision == DirectoryRevision {
		return directoryChanges(ctx, dir, sendDiff, baseline...)
	}
	snap := Snapshot{Digests: map[string]string{}}
	changed, err := Git(ctx, dir, "diff", "--name-only", "--no-renames", "-z", revision, "--")
	if err != nil {
		return snap, err
	}
	untracked, err := Git(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return snap, err
	}
	var temporary = map[string]bool{}
	untrackedFiles := slices.DeleteFunc(paths(untracked), func(name string) bool {
		if !RuntimeTempPath(name) {
			return false
		}
		temporary["?? "+name] = true
		return true
	})
	files := append(paths(changed), untrackedFiles...)
	slices.Sort(files)
	files = slices.Compact(files)
	snap.FileCount = len(files)
	status, err := Git(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return snap, err
	}
	h := sha256.New()
	if len(temporary) > 0 {
		for _, entry := range paths(status) {
			if !temporary[entry] {
				io.WriteString(h, entry+"\x00")
			}
		}
	} else {
		io.WriteString(h, status)
	}
	head, err := Git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return snap, err
	}
	io.WriteString(h, head)
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return snap, err
		}
		fmt.Fprintf(h, "%q:", name)
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		switch {
		case os.IsNotExist(err):
			io.WriteString(h, "deleted")
		case err != nil:
			return snap, err
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return snap, err
			}
			io.WriteString(h, target)
		case info.Mode().IsRegular():
			f, err := os.Open(path)
			if err != nil {
				return snap, err
			}
			digest := sha256.New()
			_, err = io.Copy(io.MultiWriter(h, digest), f)
			snap.Digests[name] = hex.EncodeToString(digest.Sum(nil))
			closeErr := f.Close()
			if err != nil {
				return snap, err
			}
			if closeErr != nil {
				return snap, closeErr
			}
		}
		if !Sensitive(name) && utf8.ValidString(name) {
			snap.Files = append(snap.Files, name)
		}
	}
	snap.Fingerprint = hex.EncodeToString(h.Sum(nil))
	if sendDiff && len(snap.Files) > 0 {
		args := []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--no-renames", revision, "--"}
		snap.Diff, _ = git(ctx, dir, 32<<10, append(args, snap.Files...)...)
		snap.Diff = Clean(snap.Diff)
		// New files have no tracked diff. Include only short, regular text additions.
		for _, name := range paths(untracked) {
			if len(snap.Diff) > 16000 || !slices.Contains(snap.Files, name) {
				continue
			}
			path := filepath.Join(dir, name)
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
				continue
			}
			content, err := os.ReadFile(path)
			if err == nil && utf8.Valid(content) && !bytes.ContainsRune(content, 0) {
				snap.Diff += fmt.Sprintf("\nNew file %q:\n%s\n", name, Clean(string(content)))
			}
		}
	}
	return snap, nil
}

func Check(ctx context.Context, dir string, args []string) (string, error) {
	cmd := Command(ctx, args[0], args[1:]...)
	cmd.Dir, cmd.Env = dir, Env(false)
	out := bounded{remaining: 8192}
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	label := filepath.Base(args[0])
	if err != nil {
		return label + ": " + err.Error() + "\n" + Clean(out.buf.String()), err
	}
	return label + ": passed\n" + Clean(out.buf.String()), nil
}
