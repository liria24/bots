//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type procInfo struct {
	PID             int
	UID             int
	State           string
	EnvironReadable bool
	Environ         []string
}

func currentProcEUID() int {
	return os.Geteuid()
}

func findVoicevoxProcesses() ([]procInfo, error) {
	return findProcessesByComm("voicevox-go")
}

func findOpenJTalkWorkerProcesses() ([]procInfo, error) {
	return findProcessesByComm("ojt-worker")
}

func findProcessesByComm(commName string) ([]procInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []procInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		procDir := filepath.Join("/proc", entry.Name())
		commBytes, err := os.ReadFile(filepath.Join(procDir, "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(commBytes)) != commName {
			continue
		}

		info := procInfo{
			PID: pid,
			UID: -1,
		}
		if statusBytes, err := os.ReadFile(filepath.Join(procDir, "status")); err == nil {
			for _, line := range strings.Split(string(statusBytes), "\n") {
				if strings.HasPrefix(line, "Uid:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if uid, convErr := strconv.Atoi(fields[1]); convErr == nil {
							info.UID = uid
						}
					}
				} else if strings.HasPrefix(line, "State:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						info.State = fields[1]
					}
				}
			}
		}

		envBytes, err := os.ReadFile(filepath.Join(procDir, "environ"))
		if err == nil {
			info.EnvironReadable = true
			for _, kv := range strings.Split(string(envBytes), "\x00") {
				if kv != "" {
					info.Environ = append(info.Environ, kv)
				}
			}
		} else if !errors.Is(err, os.ErrPermission) {
			info.EnvironReadable = false
		}
		out = append(out, info)
	}
	return out, nil
}
