//go:build unix

package speech

import (
	"os/exec"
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
