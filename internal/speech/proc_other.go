//go:build !linux

package speech

func detectCgroupMemoryLimitBytes() (int64, bool) {
	return 0, false
}

// ReadProcessRSSMB is unavailable on non-Linux hosts and returns (0, nil).
func ReadProcessRSSMB(_ int) (float64, error) {
	return 0, nil
}
