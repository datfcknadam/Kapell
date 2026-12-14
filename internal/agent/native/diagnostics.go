package native

import (
	"fmt"
	"os"
	"regexp"
	"time"
	"unicode/utf8"

	"kapell/internal/workspace"
)

var (
	responseID  = regexp.MustCompile(`^resp_[a-zA-Z0-9_-]{1,120}$`)
	artifact    = regexp.MustCompile(`^[a-f0-9-]{36}-[0-9]{1,4}\.txt$`)
	privateText = regexp.MustCompile(`(?i)(authorization|bearer\s+|refresh[_-]?token|access[_-]?token|id[_-]?token|oauth[_-]?token|client[_-]?secret|api[_-]?key|password|credential|private key|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+|gh[pousr]_|github_pat_)`)
)

const diagnosticDirectory = "native-responses"
const diagnosticTTL = 7 * 24 * time.Hour

func openArtifacts(stateDir string, create bool) (*os.Root, error) {
	base, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	info, err := base.Lstat(diagnosticDirectory)
	if os.IsNotExist(err) && create {
		if err = base.Mkdir(diagnosticDirectory, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
		info, err = base.Lstat(diagnosticDirectory)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("native response directory is not private")
	}
	return base.OpenRoot(diagnosticDirectory)
}

func pruneBodies(stateDir string, now time.Time) {
	if stateDir == "" {
		return
	}
	root, err := openArtifacts(stateDir, false)
	if err != nil {
		return
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return
	}
	defer dir.Close()
	for {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if !artifact.MatchString(entry.Name()) {
				continue
			}
			info, err := entry.Info()
			if err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) >= diagnosticTTL {
				_ = root.Remove(entry.Name())
			}
		}
		if err != nil {
			return
		}
	}
}

func saveBody(stateDir, task string, attempt int, body string) string {
	name := fmt.Sprintf("%s-%d.txt", task, attempt)
	if !artifact.MatchString(name) || body == "" || len(body) > 32768 || !utf8.ValidString(body) ||
		workspace.Clean(body) != body || privateText.MatchString(body) {
		return ""
	}
	root, err := openArtifacts(stateDir, true)
	if err != nil {
		return ""
	}
	defer root.Close()
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ""
	}
	_, err = file.WriteString(body)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		_ = root.Remove(name)
		return ""
	}
	return name
}
