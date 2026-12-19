//go:build !unix

package speech

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	VoicevoxUID = 10001
	VoicevoxGID = 0
)

func currentEUID() int {
	return 1000
}

func prepareRuntimeDirs(sockPath, cacheDir string, _ bool) error {
	var sockDir string
	if sockPath != "" {
		sockDir = filepath.Dir(sockPath)
	}
	for _, dir := range []string{sockDir, cacheDir} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	return nil
}

func configureChildProcAttr(_ *exec.Cmd, _ bool) {}

func terminateProcess(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	return proc.Kill()
}

func isSocketRetryableErrno(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "no such file or directory") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "actively refused") ||
		strings.Contains(msg, "forcibly closed") ||
		strings.Contains(msg, "cannot find the file")
}
