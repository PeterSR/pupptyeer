//go:build windows

package ptysession

import "os/exec"

// Closing the pseudoconsole sends CTRL_CLOSE_EVENT to every process attached
// to it, the Windows counterpart of a hangup.
func (s *Session) hangup() {
	_ = s.pty.Close()
}

func exitCodeOf(ee *exec.ExitError) int { return ee.ExitCode() }

func (s *Session) forceKill(reaped bool, _ procScan) {
	if !reaped && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
}
