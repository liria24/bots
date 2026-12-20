//go:build unix

package speech

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func assertCommandCredential(t *testing.T, cmd *exec.Cmd, wantDrop bool) {
	t.Helper()
	if wantDrop {
		if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil {
			t.Fatal("expected SysProcAttr.Credential set when running as root")
		}
		cred := cmd.SysProcAttr.Credential
		if cred.Uid != VoicevoxUID || cred.Gid != VoicevoxGID {
			t.Fatalf("expected Credential {%d:%d}, got {%d:%d}", VoicevoxUID, VoicevoxGID, cred.Uid, cred.Gid)
		}
		return
	}
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
		t.Fatalf("expected nil Credential when non-root, got %+v", cmd.SysProcAttr.Credential)
	}
}

func platformBaseTestEnv() []string {
	return nil
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil
}

func TestEnsureSocketLockOwnershipSafeAgainstSymlink(t *testing.T) {
	dir := t.TempDir()

	// 1. Symlink case: must remove symlink without touching target content/mode/owner.
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatalf("chmod target: %v", err)
	}
	var before syscall.Stat_t
	if err := syscall.Stat(target, &before); err != nil {
		t.Fatalf("stat target before: %v", err)
	}

	linkPath := filepath.Join(dir, "voicevox.sock.lock")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := ensureSocketLockOwnership(linkPath, VoicevoxUID, VoicevoxGID); err != nil {
		t.Fatalf("ensureSocketLockOwnership(symlink): %v", err)
	}
	if _, err := os.Lstat(linkPath); !os.IsNotExist(err) {
		t.Fatalf("expected symlink removed, lstat err=%v", err)
	}
	gotContent, err := os.ReadFile(target)
	if err != nil || string(gotContent) != "keep" {
		t.Fatalf("target content altered: %q err=%v", string(gotContent), err)
	}
	var after syscall.Stat_t
	if err := syscall.Stat(target, &after); err != nil {
		t.Fatalf("stat target after: %v", err)
	}
	if after.Uid != before.Uid || after.Gid != before.Gid || after.Mode != before.Mode {
		t.Fatalf("target metadata altered: before=(%d:%d %#o) after=(%d:%d %#o)",
			before.Uid, before.Gid, before.Mode, after.Uid, after.Gid, after.Mode)
	}

	// 2. Missing file case: no error.
	if err := ensureSocketLockOwnership(filepath.Join(dir, "missing.lock"), VoicevoxUID, VoicevoxGID); err != nil {
		t.Fatalf("ensureSocketLockOwnership(missing): %v", err)
	}

	// 3. Non-regular file cases: empty directory and FIFO are safely removed without blocking.
	dirLock := filepath.Join(dir, "dir.lock")
	if err := os.Mkdir(dirLock, 0o700); err != nil {
		t.Fatalf("mkdir dir.lock: %v", err)
	}
	if err := ensureSocketLockOwnership(dirLock, VoicevoxUID, VoicevoxGID); err != nil {
		t.Fatalf("ensureSocketLockOwnership(dir): %v", err)
	}
	if _, err := os.Lstat(dirLock); !os.IsNotExist(err) {
		t.Fatalf("expected dir lock removed, lstat err=%v", err)
	}

	fifoLock := filepath.Join(dir, "fifo.lock")
	if err := syscall.Mkfifo(fifoLock, 0o600); err == nil {
		if err := ensureSocketLockOwnership(fifoLock, VoicevoxUID, VoicevoxGID); err != nil {
			t.Fatalf("ensureSocketLockOwnership(fifo): %v", err)
		}
		if _, err := os.Lstat(fifoLock); !os.IsNotExist(err) {
			t.Fatalf("expected fifo lock removed, lstat err=%v", err)
		}
	}

	// 4. Regular file case: permissions normalized to 0600 (using current uid/gid so non-root succeeds).
	regLock := filepath.Join(dir, "regular.lock")
	if err := os.WriteFile(regLock, nil, 0o644); err != nil {
		t.Fatalf("write regular.lock: %v", err)
	}
	if err := os.Chmod(regLock, 0o644); err != nil {
		t.Fatalf("chmod regular.lock: %v", err)
	}
	if err := ensureSocketLockOwnership(regLock, os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("ensureSocketLockOwnership(regular): %v", err)
	}
	fi, err := os.Stat(regLock)
	if err != nil {
		t.Fatalf("stat regular.lock: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected regular lock mode 0600, got %#o", perm)
	}
}

func TestSecureRuntimeDirRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatalf("mkdir real: %v", err)
	}
	linkDir := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := secureRuntimeDir(linkDir, 0, 0, 0o700, false); err == nil {
		t.Fatal("expected secureRuntimeDir to reject symlink")
	}
	if err := secureRuntimeDir(realDir, 0, 0, 0o700, false); err != nil {
		t.Fatalf("secureRuntimeDir(realDir): %v", err)
	}
	fi, err := os.Stat(realDir)
	if err != nil {
		t.Fatalf("stat realDir: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected mode 0700 on realDir, got %#o", perm)
	}
}
