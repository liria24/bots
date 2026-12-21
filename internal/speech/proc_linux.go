//go:build linux

package speech

import "os"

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
