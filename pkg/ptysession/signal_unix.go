//go:build !windows

package ptysession

import (
	"os/exec"
	"syscall"
)

// exitCodeOf is the exit status, or 128+N for a program a signal killed, as a
// shell reports it (ExitCode alone says -1).
func exitCodeOf(ee *exec.ExitError) int {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ee.ExitCode()
}

func (s *Session) hangup() {
	pgrp := s.pty.ForegroundGroup()
	s.fgpgrp.Store(int32(pgrp))
	if pgrp > 0 {
		_ = syscall.Kill(-pgrp, syscall.SIGHUP)
	}
	// The child leads its own session (setsid), so its pid is its group.
	// Signalled by hand because closing the master does not reach the
	// program while readLoop is still blocked reading it.
	if pid := s.Pid(); pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGHUP)
	}
	_ = s.pty.Close()
}

func (s *Session) forceKill(reaped bool, scan procScan) {
	pgrp := int(s.fgpgrp.Load())
	pid := s.Pid()
	if reaped {
		// The pid and the group ids may be someone else's now, and a group
		// signal cannot tell: kill by process, and only within our cgroup.
		var cand []int
		cand = append(cand, scan.bySid[pid]...)
		cand = append(cand, scan.byPgrp[pid]...)
		if pgrp > 0 {
			cand = append(cand, scan.byPgrp[pgrp]...)
		}
		for _, m := range ownProcs(s.cgroupRef(), cand) {
			_ = syscall.Kill(m, syscall.SIGKILL)
		}
		return
	}
	// The group id was read before the grace period; if its group emptied and
	// the id was reused, a group kill would hit a stranger (Linux checks).
	if pgrp > 0 && groupIsOurs(pgrp, pid, scan) {
		_ = syscall.Kill(-pgrp, syscall.SIGKILL)
	}
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		// Jobs in other process groups (an interactive shell gives each its
		// own) share the session but not the group.
		for _, m := range scan.bySid[pid] {
			_ = syscall.Kill(m, syscall.SIGKILL)
		}
	}
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
}
