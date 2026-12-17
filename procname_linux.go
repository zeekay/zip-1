//go:build linux

package zip

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func init() {
	raw, err := os.ReadFile("/proc/self/comm")
	if err != nil {
		return
	}
	comm := strings.TrimSpace(string(raw))
	if !isAllASCIIDigits(comm) {
		return
	}
	if len(os.Args) == 0 || os.Args[0] == "" {
		return
	}
	name := filepath.Base(os.Args[0])
	if name == "" || name == "." || name == "/" {
		return
	}
	_ = setProcessComm(name)
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// setProcessComm updates the thread-group leader's /proc/<pid>/comm (shown by
// ps/top/htop) so binaries launched via /proc/self/fd/<N> display a clear name
// instead of a file descriptor number. Linux caps comm at 15 bytes (TASK_COMM_LEN-1).
func setProcessComm(name string) error {
	clean := strings.NewReplacer("\n", "", "\r", "", "\x00", "").Replace(strings.TrimSpace(name))
	if clean == "" {
		return nil
	}
	if len(clean) > 15 {
		clean = clean[:15]
	}
	taskComm := fmt.Sprintf("/proc/self/task/%d/comm", os.Getpid())
	if err := os.WriteFile(taskComm, []byte(clean), 0); err == nil {
		return nil
	}
	return os.WriteFile("/proc/self/comm", []byte(clean), 0)
}
