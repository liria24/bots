//go:build unix

package speech

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const (
	VoicevoxUID = 10001
	VoicevoxGID = 0
)

func currentEUID() int {
	return os.Geteuid()
}

func prepareRuntimeDirs(sockDir, cacheDir string, dropPrivileges bool) error {
	dirs := []string{sockDir, cacheDir}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if dropPrivileges {
			if parent := filepath.Dir(dir); parent != "" && parent != dir {
				if err := os.MkdirAll(parent, 0o755); err != nil {
					return fmt.Errorf("mkdir parent %s: %w", parent, err)
				}
			}
			if err := os.MkdirAll(dir, 0o770); err != nil {
				return fmt.Errorf("mkdir %s: %w", dir, err)
			}
			if err := os.Chown(dir, VoicevoxUID, VoicevoxGID); err != nil {
				return fmt.Errorf("chown %s to %d:%d: %w", dir, VoicevoxUID, VoicevoxGID, err)
			}
			if err := os.Chmod(dir, 0o770); err != nil {
				return fmt.Errorf("chmod %s to 0770: %w", dir, err)
			}
		} else {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return fmt.Errorf("mkdir %s: %w", dir, err)
			}
			if err := os.Chmod(dir, 0o700); err != nil {
				return fmt.Errorf("chmod %s to 0700: %w", dir, err)
			}
		}
	}
	return nil
}

func configureChildProcAttr(cmd *exec.Cmd, dropPrivileges bool) {
	if !dropPrivileges {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid: VoicevoxUID,
			Gid: VoicevoxGID,
		},
	}
}

func terminateProcess(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	return proc.Signal(syscall.SIGTERM)
}

func isSocketRetryableErrno(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}
