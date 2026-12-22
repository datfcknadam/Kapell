package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const DirectoryRevision = "directory"

// Source files can have names such as CredentialStore.kt. They must be present
// in the local copy even when context redaction excludes them from model prompts.
var directorySecret = regexp.MustCompile(`(?i)(^|/)(\.env([./]|$)|\.git([/]|$)|\.codex([/]|$)|\.aws([/]|$)|auth/chatgpt([/]|$)|\.ssh([/]|$)|\.(netrc|npmrc|pypirc|gnupg|kube|docker)(/|$)|[^/]+\.(pem|key|p12|pfx|jks|keystore)(/|$)|id_(rsa|ed25519)(/|$)|keystore\.properties$)`)

func directoryFile(name string) bool {
	if !utf8.ValidString(name) || !filepath.IsLocal(name) || strings.ContainsFunc(name, unicode.IsControl) || directorySecret.MatchString(name) {
		return false
	}
	if !Sensitive(name) {
		return true
	}
	return slices.Contains([]string{".go", ".kt", ".kts", ".java", ".js", ".jsx", ".ts", ".tsx", ".py", ".rs", ".c", ".h", ".cpp", ".swift", ".rb", ".php", ".cs", ".dart"}, strings.ToLower(filepath.Ext(name)))
}

// LocateProject distinguishes an ordinary directory from a broken Git checkout.
// Locate remains strict for operations which actually require Git.
func LocateProject(ctx context.Context, path string) (string, string, error) {
	root, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return "", "", fmt.Errorf("project is not a directory: %s", root)
	}
	for dir := root; ; dir = filepath.Dir(dir) {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return Locate(ctx, root)
		} else if !os.IsNotExist(err) {
			return "", "", err
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return root, DirectoryRevision, nil
}

// DirectoryFiles honors ignore files through ripgrep when available. The
// portable fallback walks regular files without following symbolic links.
func DirectoryFiles(ctx context.Context, dir string) ([]string, error) {
	var files []string
	if rg, err := exec.LookPath("rg"); err == nil {
		cmd := Command(ctx, rg, "--files", "--hidden", "--no-require-git", "--no-ignore-parent", "-0", "-g", "!.git", "-g", "!/"+RuntimeTempPrefix+"*")
		cmd.Dir, cmd.Env = dir, Env(false)
		out := bounded{remaining: 4 << 20}
		cmd.Stdout = &out
		err = cmd.Run()
		var exit *exec.ExitError
		if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
			return nil, err
		}
		if out.truncated {
			return nil, errors.New("directory file list exceeded limit")
		}
		files = paths(out.buf.String())
	} else {
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			name, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			name = filepath.ToSlash(name)
			if directorySecret.MatchString(name) || RuntimeTempPath(name) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type().IsRegular() {
				files = append(files, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	files = slices.DeleteFunc(files, func(name string) bool { return !directoryFile(name) || RuntimeTempPath(name) })
	slices.Sort(files)
	return slices.Compact(files), ctx.Err()
}

func directoryBaseline(path string) string { return filepath.Join(path+".baseline", "files") }

func directoryOrigin(path string) (string, error) {
	data, err := os.ReadFile(filepath.Join(path+".baseline", "source"))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func copyDirectory(ctx context.Context, source, destination string) error {
	files, err := DirectoryFiles(ctx, source)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !regularContextFile(root, name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) {
			file.Close()
			return fmt.Errorf("source changed while copying %q", name)
		}
		target := filepath.Join(destination, name)
		err = os.MkdirAll(filepath.Dir(target), 0700)
		if err == nil {
			var output *os.File
			output, err = os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err == nil {
				_, err = io.Copy(output, file)
				err = errors.Join(err, output.Close())
			}
		}
		final, statErr := file.Stat()
		if statErr != nil || final.Size() != info.Size() || !final.ModTime().Equal(info.ModTime()) || final.Mode() != info.Mode() {
			err = errors.Join(err, fmt.Errorf("source changed while copying %q", name))
		}
		err = errors.Join(err, file.Close())
		if err != nil {
			return err
		}
	}
	final, err := DirectoryFiles(ctx, source)
	if err != nil {
		return err
	}
	if !slices.Equal(files, final) {
		return errors.New("source file list changed while copying")
	}
	return nil
}

func prepareDirectory(ctx context.Context, source, origin, path string) error {
	if rel, err := filepath.Rel(source, path); err != nil || filepath.IsLocal(rel) {
		return errors.New("directory workspace must be outside the source project")
	}
	base := path + ".baseline"
	for _, dir := range []string{base, path} {
		if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
			return fmt.Errorf("invalid directory workspace: %s", dir)
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if saved, err := directoryOrigin(path); err == nil {
		if saved != origin {
			return errors.New("existing directory workspace belongs to another project")
		}
		if info, err := os.Lstat(directoryBaseline(path)); err != nil || !info.IsDir() {
			return errors.New("missing directory baseline files")
		}
	} else if _, baseErr := os.Lstat(base); !os.IsNotExist(baseErr) {
		return fmt.Errorf("invalid directory baseline: %w", err)
	} else {
		if _, treeErr := os.Lstat(path); !os.IsNotExist(treeErr) {
			return errors.New("existing directory workspace has no baseline")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		tmp, err := os.MkdirTemp(filepath.Dir(path), ".directory-base-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		files := filepath.Join(tmp, "files")
		if err := os.Mkdir(files, 0700); err != nil {
			return err
		}
		if err := copyDirectory(ctx, source, files); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(tmp, "source"), []byte(origin), 0600); err != nil {
			return err
		}
		if err := os.Rename(tmp, base); err != nil {
			return err
		}
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(path), ".directory-work-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := copyDirectory(ctx, directoryBaseline(path), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RestoreDirectory uses the original baseline, even if the source has changed.
func RestoreDirectory(ctx context.Context, previous, destination string) error {
	origin, err := directoryOrigin(previous)
	if err != nil {
		return err
	}
	return prepareDirectory(ctx, directoryBaseline(previous), origin, destination)
}

func directoryDigest(root *os.Root, name string) (string, error) {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !regularContextFile(root, name) {
		return "", fmt.Errorf("unsupported file type in directory workspace: %q", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", fmt.Errorf("file changed while reading %q", name)
	}
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%o:%x", info.Mode().Perm(), h.Sum(nil)), nil
}

func PrepareLocalBaseline(ctx context.Context, source, baseline string) error {
	if baseline == "" {
		return errors.New("missing directory baseline")
	}
	if rel, err := filepath.Rel(source, baseline); err != nil || filepath.IsLocal(rel) {
		return errors.New("state directory must be outside a non-Git project")
	}
	if info, err := os.Lstat(baseline); err == nil {
		if !info.IsDir() {
			return errors.New("invalid directory baseline")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(baseline), 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(baseline), ".local-baseline-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := copyDirectory(ctx, source, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, baseline)
}

func directoryChanges(ctx context.Context, dir string, sendDiff bool, localBaseline ...string) (Snapshot, error) {
	snap := Snapshot{Digests: map[string]string{}}
	baseline := directoryBaseline(dir)
	if len(localBaseline) > 0 && localBaseline[0] != "" {
		baseline = localBaseline[0]
	}
	old, err := os.OpenRoot(baseline)
	if err != nil {
		return snap, err
	}
	defer old.Close()
	current, err := os.OpenRoot(dir)
	if err != nil {
		return snap, err
	}
	defer current.Close()
	before, err := DirectoryFiles(ctx, baseline)
	if err != nil {
		return snap, err
	}
	after, err := DirectoryFiles(ctx, dir)
	if err != nil {
		return snap, err
	}
	files := append(before, after...)
	slices.Sort(files)
	h := sha256.New()
	for _, name := range slices.Compact(files) {
		if err := ctx.Err(); err != nil {
			return snap, err
		}
		a, err := directoryDigest(old, name)
		if err != nil {
			return snap, err
		}
		b, err := directoryDigest(current, name)
		if err != nil {
			return snap, err
		}
		if a == b {
			continue
		}
		snap.FileCount++
		fmt.Fprintf(h, "%q:%s:%s\n", name, a, b)
		if Sensitive(name) {
			continue
		}
		snap.Files = append(snap.Files, name)
		if b != "" {
			_, digest, _ := strings.Cut(b, ":")
			snap.Digests[name] = digest
		}
		if sendDiff && len(snap.Diff) < 16000 {
			snap.Diff += fmt.Sprintf("\nChanged file %q:\n", name)
			for _, version := range []struct {
				root  *os.Root
				label string
			}{{old, "Before"}, {current, "After"}} {
				if !regularContextFile(version.root, name) {
					continue
				}
				info, err := version.root.Lstat(name)
				if err != nil || info.Size() > 4096 {
					continue
				}
				data, err := version.root.ReadFile(name)
				if err == nil && IsText(string(data)) {
					snap.Diff += version.label + ":\n" + Clean(string(data)) + "\n"
				}
			}
		}
	}
	snap.Fingerprint = hex.EncodeToString(h.Sum(nil))
	return snap, nil
}

// Compare newly introduced text lines, without requiring an installed Git.
func checkDirectoryDiff(ctx context.Context, dir string) error {
	snap, err := directoryChanges(ctx, dir, false)
	if err != nil {
		return err
	}
	old, err := os.OpenRoot(directoryBaseline(dir))
	if err != nil {
		return err
	}
	defer old.Close()
	current, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer current.Close()
	for _, name := range snap.Files {
		if !regularContextFile(current, name) {
			continue
		}
		info, err := current.Lstat(name)
		if err != nil {
			return err
		}
		if info.Size() > 1<<20 {
			continue
		}
		data, err := current.ReadFile(name)
		if err != nil {
			return err
		}
		if !IsText(string(data)) {
			continue
		}
		previous := map[string]int{}
		if regularContextFile(old, name) {
			info, err := old.Lstat(name)
			if err != nil {
				return err
			}
			if info.Size() <= 1<<20 {
				before, err := old.ReadFile(name)
				if err != nil {
					return err
				}
				for _, line := range strings.Split(string(before), "\n") {
					previous[line]++
				}
			}
		}
		for i, line := range strings.Split(string(data), "\n") {
			if previous[line] > 0 {
				previous[line]--
				continue
			}
			line = strings.TrimSuffix(line, "\r")
			if strings.TrimRight(line, " \t") != line || strings.HasPrefix(line, "<<<<<<< ") || line == "=======" || strings.HasPrefix(line, ">>>>>>> ") {
				return fmt.Errorf("%s:%d: trailing whitespace or conflict marker", name, i+1)
			}
		}
	}
	return nil
}
