//go:build linux

package speech

import (
	"fmt"
	"os"
)

func detectCgroupMemoryLimitBytes() (int64, bool) {
	for _, path := range []string{
		"/sys/fs/cgroup/memory.max",
		"/sys/fs/cgroup/memory/memory.limit_in_bytes",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if limit, ok := parseCgroupMemoryMax(string(data)); ok {
			return limit, true
		}
	}
	return 0, false
}

// ReadProcessRSSMB reads /proc/self/statm (when pid <= 0) or /proc/<pid>/statm and returns RSS in MiB.
func ReadProcessRSSMB(pid int) (float64, error) {
	path := "/proc/self/statm"
	if pid > 0 {
		path = fmt.Sprintf("/proc/%d/statm", pid)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	rssBytes, err := parseStatmRSSBytes(string(data), os.Getpagesize())
	if err != nil {
		return 0, err
	}
	return float64(rssBytes) / (1024 * 1024), nil
}
