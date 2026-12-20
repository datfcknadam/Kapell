package workspace

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// LargestFile describes a regular file by its logical size. ErrorMessages
// counts paths and directories that could not be inspected during the scan.
type LargestFile struct {
	Path          string
	Bytes         int64
	Mounts        int
	ErrorMessages int
}

// FindLargestFile enumerates local disk mounts and reads their file metadata.
// It does not follow symlinks, open file contents or cross mount boundaries.
func FindLargestFile(ctx context.Context) (LargestFile, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return LargestFile{}, errors.New("local disk search is supported on macOS and Linux")
	}
	cmd := Command(ctx, "df", "-lP")
	cmd.Env = append(Env(false), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return LargestFile{}, fmt.Errorf("list local disk mounts: %w", err)
	}
	roots := localDiskMounts(string(out), runtime.GOOS)
	if len(roots) == 0 {
		return LargestFile{}, errors.New("no local disk mounts found")
	}
	result, err := searchLargestFile(ctx, roots, 1<<20)
	if err != nil || result.Path != "" {
		return result, err
	}
	// The initial size filter avoids transferring metadata for millions of
	// small files. A small disk with no large files still gets a complete scan.
	result, err = searchLargestFile(ctx, roots, 0)
	if err == nil && result.Path == "" {
		err = errors.New("no accessible regular file found")
	}
	return result, err
}

func localDiskMounts(output, platform string) []string {
	var roots []string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		// POSIX df has five columns before the mount point. Preserve spaces
		// inside the mount path instead of reconstructing it from fields.
		mount := line
		for _, field := range fields[:5] {
			mount = strings.TrimLeft(mount, " \t")
			mount = strings.TrimPrefix(mount, field)
		}
		mount = strings.TrimLeft(mount, " \t")
		disk := strings.HasPrefix(fields[0], "/dev/")
		// Linux containers and local pooled filesystems can expose an
		// overlay or a dataset as their root rather than a /dev device.
		if !disk && !(platform == "linux" && mount == "/") {
			continue
		}
		if filepath.IsAbs(mount) && !slices.Contains(roots, mount) {
			roots = append(roots, mount)
		}
	}
	return roots
}

type errorLines struct {
	count int
	last  byte
}

func (e *errorLines) Write(p []byte) (int, error) {
	e.count += bytes.Count(p, []byte{'\n'})
	if len(p) > 0 {
		e.last = p[len(p)-1]
	}
	return len(p), nil
}

func searchLargestFile(ctx context.Context, roots []string, threshold int64) (LargestFile, error) {
	result := LargestFile{Mounts: len(roots)}
	var args []string
	if runtime.GOOS == "darwin" {
		args = append(args, "-x")
	}
	args = append(args, roots...)
	if runtime.GOOS == "linux" {
		args = append(args, "-xdev")
	}
	args = append(args, "-type", "f")
	if threshold > 0 {
		args = append(args, "-size", fmt.Sprintf("+%dc", threshold))
	}
	args = append(args, "-print0")
	cmd := Command(ctx, "find", args...)
	cmd.Env = append(Env(false), "LC_ALL=C")
	var diagnostics errorLines
	cmd.Stderr = &diagnostics
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return result, err
	}
	if err := cmd.Start(); err != nil {
		return result, err
	}
	reader := bufio.NewReader(stdout)
	var readErr error
	for {
		path, err := reader.ReadString(0)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
				_ = cmd.Cancel()
			}
			break
		}
		path = strings.TrimSuffix(path, "\x00")
		info, err := os.Lstat(path)
		if err != nil {
			result.ErrorMessages++
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if result.Path == "" || info.Size() > result.Bytes || info.Size() == result.Bytes && path < result.Path {
			result.Path, result.Bytes = path, info.Size()
		}
	}
	waitErr := cmd.Wait()
	result.ErrorMessages += diagnostics.count
	if diagnostics.last != 0 && diagnostics.last != '\n' {
		result.ErrorMessages++
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if readErr != nil {
		return result, readErr
	}
	// find exits with 1 on traversal failures such as inaccessible
	// directories. The accessible maximum is still a valid partial result.
	if waitErr != nil {
		var exit *exec.ExitError
		if !errors.As(waitErr, &exit) || exit.ExitCode() != 1 || diagnostics.count == 0 && diagnostics.last == 0 {
			return result, fmt.Errorf("scan local disk mounts: %w", waitErr)
		}
	}
	return result, nil
}
