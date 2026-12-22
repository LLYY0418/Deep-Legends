//go:build !windows

package spellinput

import "time"

// QPC 在非 Windows 平台上提供单调纳秒计数占位实现，便于离线单测。
func QPC() (int64, int64) {
	return time.Now().UnixNano(), int64(time.Second)
}
