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

func prepareRuntimeDirs(sockPath, cacheDir string, dropPrivileges bool) error {
	var sockDir string
	if sockPath != "" {
		sockDir = filepath.Dir(sockPath)
	}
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
			if err := secureRuntimeDir(dir, VoicevoxUID, VoicevoxGID, 0o770, true); err != nil {
				return err
			}
		} else {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return fmt.Errorf("mkdir %s: %w", dir, err)
			}
			if err := secureRuntimeDir(dir, 0, 0, 0o700, false); err != nil {
				return err
			}
		}
	}
	if dropPrivileges && sockPath != "" {
		if err := ensureSocketLockOwnership(sockPath+".lock", VoicevoxUID, VoicevoxGID); err != nil {
			return err
		}
	}
	return nil
}

// secureRuntimeDir opens dir without following symlinks and applies ownership/permissions on the FD
// to prevent symlink TOCTOU races between MkdirAll and Chown/Chmod.
func secureRuntimeDir(dir string, uid, gid int, mode uint32, chown bool) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open runtime dir %s safely: %w", dir, err)
	}
	defer func() { _ = syscall.Close(fd) }()

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("fstat runtime dir %s: %w", dir, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return fmt.Errorf("runtime path %s is not a directory", dir)
	}
	if chown {
		if err := syscall.Fchown(fd, uid, gid); err != nil {
			return fmt.Errorf("fchown runtime dir %s to %d:%d: %w", dir, uid, gid, err)
		}
	}
	if err := syscall.Fchmod(fd, mode); err != nil {
		return fmt.Errorf("fchmod runtime dir %s to %#o: %w", dir, mode, err)
	}
	return nil
}

func ensureSocketLockOwnership(lockPath string, uid, gid int) error {
	fd, err := syscall.Open(lockPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EISDIR) {
			if rmErr := os.Remove(lockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("remove unsafe lock file %s: %w", lockPath, rmErr)
			}
			return nil
		}
		return fmt.Errorf("open lock file %s: %w", lockPath, err)
	}

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("fstat lock file %s: %w", lockPath, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		_ = syscall.Close(fd)
		if rmErr := os.Remove(lockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("remove non-regular lock file %s: %w", lockPath, rmErr)
		}
		return nil
	}

	if err := syscall.Fchown(fd, uid, gid); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("fchown lock file %s to %d:%d: %w", lockPath, uid, gid, err)
	}
	if err := syscall.Fchmod(fd, 0o600); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("fchmod lock file %s to 0600: %w", lockPath, err)
	}
	if err := syscall.Close(fd); err != nil {
		return fmt.Errorf("close lock file %s: %w", lockPath, err)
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
