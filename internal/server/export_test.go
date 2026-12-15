//go:build !windows

package server

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// KillLater lets the server_test package use killLater.
var KillLater = killLater

// killLater SIGKILLs pid at cleanup, unless the pid has been reused by then:
// it only kills a process whose start time is the one seen now. Without /proc
// (darwin) there is no start time to compare and it kills unconditionally.
func killLater(t *testing.T, pid int) {
	t.Helper()
	start, haveProc := procStartTime(pid)
	t.Cleanup(func() {
		if haveProc {
			if now, _ := procStartTime(pid); now == "" || now != start {
				return
			}
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})
}

// procStartTime is field 22 of /proc/<pid>/stat; ok is false when there is
// no /proc at all, and the time "" when the process is gone.
func procStartTime(pid int) (start string, ok bool) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		return "", false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", true
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	if len(f) < 20 {
		return "", true
	}
	return f[19], true
}
