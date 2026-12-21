//go:build !linux

package speech

func detectCgroupMemoryLimitBytes() (int64, bool) {
	return 0, false
}
