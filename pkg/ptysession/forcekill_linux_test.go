package ptysession

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func procRunning(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return len(f) > 0 && f[0] != "Z"
}

func waitFor(t *testing.T, what string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !pred() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// foregroundJob starts a session whose main program makes a child of its own
// the terminal's foreground group, one that ignores the hangup, and returns
// the child's pid once it is the foreground. With scanOff the process scan
// finds nothing, so that nothing but a group kill can reach the job.
func foregroundJob(t *testing.T, scanOff bool) (*Session, int) {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	if scanOff {
		old := procScanner
		procScanner = func(_, _ []int) procScan { return procScan{} }
		t.Cleanup(func() { procScanner = old })
	}

	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `
import os, signal
signal.signal(signal.SIGTTOU, signal.SIG_IGN)
pid = os.fork()
if pid == 0:
    os.setpgid(0, 0)
    signal.signal(signal.SIGHUP, signal.SIG_IGN)
    open(%q, "w").write(str(os.getpid()))
    os.execvp("sleep", ["sleep", "1000"])
os.setpgid(pid, pid)
os.tcsetpgrp(0, pid)
signal.pause()
`
	s, err := Start(Config{Command: py, Args: []string{"-c", fmt.Sprintf(script, pidFile)}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() }) // after the job is killed, which holds the PTY
	var pid int
	waitFor(t, "the child to start", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	})
	killLater(t, pid)
	time.Sleep(300 * time.Millisecond) // the child is the foreground group
	return s, pid
}

// After a hangup the main program has exited and left a child that ignores
// it; only the foreground group ForceKill remembers reaches it.
func TestForceKillReachesTheForegroundGroup(t *testing.T) {
	s, pid := foregroundJob(t, false)
	s.Hangup()
	// Not Done: the child holds the PTY slave, so the read loop does not end.
	waitFor(t, "the main program to exit on the hangup", func() bool { return !procRunning(s.Pid()) })
	if !procRunning(pid) {
		t.Fatal("the child did not outlive the hangup, so the test proves nothing")
	}
	s.ForceKill()
	waitFor(t, "the foreground group to be killed", func() bool { return !procRunning(pid) })
}

// kill and gc call ForceKill without a Hangup, so ForceKill has to read the
// foreground group itself, before the master is closed.
func TestForceKillWithoutHangupReachesTheForegroundGroup(t *testing.T) {
	s, pid := foregroundJob(t, false)
	s.ForceKill()
	waitFor(t, "the foreground group to be killed", func() bool { return !procRunning(pid) })
}

// Once the child is reaped, its session's leftovers are killed only where
// they are in the session's own cgroup: the pid and the group ids may have
// been reused by an unrelated process.
func TestForceKillAfterTheReapKillsOnlyTheSessionsCgroup(t *testing.T) {
	if unifiedCgroup(os.Getpid()) == "" {
		t.Skip("no unified cgroup hierarchy")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := "nohup sleep 36 </dev/null >/dev/null 2>&1 & echo $! > " + pidFile + "; sleep 0.2"
	s, err := Start(Config{Command: "sh", Args: []string{"-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	<-s.Done()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	killLater(t, pid)
	if !procRunning(pid) {
		t.Fatal("the job did not outlive its session")
	}

	s.SetCgroup("/some/other/cgroup")
	s.ForceKill()
	time.Sleep(300 * time.Millisecond)
	if !procRunning(pid) {
		t.Fatal("a process outside the session's cgroup was killed")
	}

	s.SetCgroup(unifiedCgroup(os.Getpid()))
	s.ForceKill()
	waitFor(t, "the session's own leftover to be killed", func() bool { return !procRunning(pid) })
}

// The foreground group id is read before the grace period. If the scan shows
// no member of that group in the child's session, the id may have been
// reused by a stranger, and no group kill may be sent to it.
func TestForceKillSparesAGroupThatIsNotInTheSession(t *testing.T) {
	s, pid := foregroundJob(t, true)
	s.ForceKill()
	time.Sleep(300 * time.Millisecond)
	if !procRunning(pid) {
		t.Fatal("a group with no member in the child's session was killed")
	}
}

// pyJob starts a python child running script, which gets the job's pid file
// (%[1]q) and a scratch directory (%[2]q), and waits for the file; returns the
// session, the job's pid and the directory.
func pyJob(t *testing.T, script string) (*Session, int, string) {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	s, err := Start(Config{Command: py, Args: []string{"-c", fmt.Sprintf(script, pidFile, dir)}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	waitFor(t, "the job to start", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	})
	t.Cleanup(func() { s.Close() }) // after the job is killed, which holds the PTY
	killLater(t, pid)
	return s, pid, dir
}

// The child ignores the hangup and a job sits in a process group of its own
// within the session (an interactive shell gives each job one), so no group
// kill reaches it: only the scan of the session's members does.
func TestForceKillReachesAJobInAnotherGroupOfTheSession(t *testing.T) {
	s, pid, _ := pyJob(t, `
import os, signal
signal.signal(signal.SIGHUP, signal.SIG_IGN)
pid = os.fork()
if pid == 0:
    os.setpgid(0, 0)
    signal.signal(signal.SIGHUP, signal.SIG_IGN)
    open(%[1]q, "w").write(str(os.getpid()))
    os.execvp("sleep", ["sleep", "1000"])
signal.pause()
`)
	if !procRunning(pid) {
		t.Fatal("the job is not running")
	}
	s.ForceKill()
	waitFor(t, "the job in the other group to be killed", func() bool { return !procRunning(pid) })
}

// The foreground group is not the child's own and the child does not pass the
// hangup on, so only Hangup's own signal to the foreground group reaches the
// job.
func TestHangupSignalsAForegroundGroupTheChildDoesNotForwardTo(t *testing.T) {
	s, _, dir := pyJob(t, `
import os, signal, time
signal.signal(signal.SIGTTOU, signal.SIG_IGN)
signal.signal(signal.SIGHUP, signal.SIG_IGN)
pid = os.fork()
if pid == 0:
    os.setpgid(0, 0)
    def hup(*a):
        open(%[2]q + "/hupped", "w").write("1")
        os._exit(0)
    signal.signal(signal.SIGHUP, hup)
    open(%[1]q, "w").write(str(os.getpid()))
    while True:
        time.sleep(1)
os.setpgid(pid, pid)
os.tcsetpgrp(0, pid)
signal.pause()
`)
	time.Sleep(300 * time.Millisecond) // the job is the foreground group
	s.Hangup()
	waitFor(t, "the job to get the hangup", func() bool {
		_, err := os.Stat(filepath.Join(dir, "hupped"))
		return err == nil
	})
}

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
