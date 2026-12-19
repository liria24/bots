//go:build !unix

package speech

import (
	"os"
	"os/exec"
	"testing"
)

func assertCommandCredential(_ *testing.T, _ *exec.Cmd, _ bool) {}

func platformBaseTestEnv() []string {
	if sr := os.Getenv("SYSTEMROOT"); sr != "" {
		return []string{"SYSTEMROOT=" + sr}
	}
	return nil
}

func isProcessAlive(_ int) bool {
	return false
}
