//go:build !linux

package main

import "errors"

type procInfo struct {
	PID             int
	UID             int
	State           string
	EnvironReadable bool
	Environ         []string
}

func currentProcEUID() int {
	return -1
}

func findVoicevoxProcesses() ([]procInfo, error) {
	return nil, errors.New("smoke-tts is only supported on Linux containers")
}

func findOpenJTalkWorkerProcesses() ([]procInfo, error) {
	return nil, errors.New("smoke-tts is only supported on Linux containers")
}
