//go:build !windows

package server_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	client "github.com/PeterSR/pupptyeer/clients/go"
	"github.com/PeterSR/pupptyeer/internal/protocol"
	"github.com/PeterSR/pupptyeer/internal/server"
)

// startOwnedServer is startServer without the cleanup Close, for tests that
// close the daemon themselves.
func startOwnedServer(t *testing.T) (*server.Server, string) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "d.sock")
	srv, err := server.New(sock)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	go func() { _ = srv.Serve() }()
	return srv, sock
}

func dial(t *testing.T, sock string) *client.Client {
	t.Helper()
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func listed(t *testing.T, c *client.Client, id string) bool {
	t.Helper()
	ss, err := c.ListSessions()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, s := range ss {
		if s.ID == id {
			return true
		}
	}
	return false
}

// alive reports whether pid is a running (not zombie) process.
func alive(pid int) bool {
	if runtime.GOOS != "linux" {
		return syscall.Kill(pid, 0) == nil
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return len(f) > 0 && f[0] != "Z"
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	var pid int
	waitFor(t, "pid file "+path, func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	})
	return pid
}

func TestAttach_ExitedSessionReportsItsExit(t *testing.T) {
	sock := startServer(t)
	c := dial(t, sock)

	id, err := c.NewSession("sh", []string{"-c", "exit 7"}, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	waitFor(t, "session gone from list", func() bool { return !listed(t, c, id) })

	// Every client that attaches hears it, not only the first.
	for i := 0; i < 2; i++ {
		err = dial(t, sock).Attach(id, 80, 24)
		var ex *client.ExitedError
		if !errors.As(err, &ex) || ex.ExitCode != 7 {
			t.Fatalf("attach #%d = %v, want ExitedError with code 7", i+1, err)
		}
	}

	// The same id reused starts afresh.
	id2, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(id))
	if err != nil || id2 != id {
		t.Fatalf("reuse id: %q, %v", id2, err)
	}
	if err := c.Attach(id, 80, 24); err != nil {
		t.Fatalf("attach to the reused id: %v", err)
	}
	_ = c.Kill(id)
}

func TestAttach_KilledSessionIsNotFound(t *testing.T) {
	sock := startServer(t)
	c := dial(t, sock)

	id, err := c.NewSession("cat", nil, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := c.Kill(id); err != nil {
		t.Fatalf("kill: %v", err)
	}
	err = c.Attach(id, 80, 24)
	var ex *client.ExitedError
	if err == nil || errors.As(err, &ex) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("attach after kill = %v, want session not found", err)
	}
}

// Reusing an id clears the kept exit, so that a later end of the new session
// by a kill is not mistaken for the old exit.
func TestAttach_ReusedIDDropsTheKeptExit(t *testing.T) {
	sock := startServer(t)
	c := dial(t, sock)

	id, err := c.NewSession("sh", []string{"-c", "exit 4"}, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	waitFor(t, "session gone from list", func() bool { return !listed(t, c, id) })
	if _, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(id)); err != nil {
		t.Fatalf("reuse id: %v", err)
	}
	if err := c.Kill(id); err != nil {
		t.Fatalf("kill: %v", err)
	}
	err = c.Attach(id, 80, 24)
	var ex *client.ExitedError
	if err == nil || errors.As(err, &ex) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("attach = %v, want session not found", err)
	}
}

func TestAttach_ExitIsForgottenAfterExitedKeep(t *testing.T) {
	old := server.ExitedKeep
	server.ExitedKeep = 100 * time.Millisecond
	t.Cleanup(func() { server.ExitedKeep = old })

	sock := startServer(t)
	c := dial(t, sock)
	id, err := c.NewSession("sh", []string{"-c", "exit 3"}, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	waitFor(t, "session gone from list", func() bool { return !listed(t, c, id) })
	time.Sleep(200 * time.Millisecond)
	err = c.Attach(id, 80, 24)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("attach after ExitedKeep = %v, want session not found", err)
	}
}

func TestClose_HangsUpAndLetsProgramsExit(t *testing.T) {
	srv, sock := startOwnedServer(t)
	c := dial(t, sock)
	dir := t.TempDir()
	out := filepath.Join(dir, "bye")
	script := "trap 'echo bye > " + out + "; exit 0' HUP; echo $$ > " + dir + "/pid; while :; do sleep 0.05; done"
	id, err := c.NewSession("sh", []string{"-c", script}, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := c.Attach(id, 80, 24); err != nil {
		t.Fatalf("attach: %v", err)
	}
	readPid(t, dir+"/pid")

	start := time.Now()
	_ = srv.Close()
	if d := time.Since(start); d >= server.ShutdownGrace {
		t.Fatalf("Close took %v; a program that exits on SIGHUP should not wait out the grace", d)
	}
	if b, _ := os.ReadFile(out); strings.TrimSpace(string(b)) != "bye" {
		t.Fatalf("the program did not get to handle the hangup (bye file = %q)", b)
	}

	// The attached client hears no exit: to it the session is lost.
	for m := range c.Events() {
		if m.Type == protocol.TypeExit {
			t.Fatalf("got an exit event for a session the shutdown ended: %+v", m)
		}
	}
}

// The grace is the most Close waits for a program that ignores the hangup: it
// is killed right after, not left running and not waited on any longer.
func TestClose_KillsWhatIgnoresTheHangupAfterTheGrace(t *testing.T) {
	old := server.ShutdownGrace
	server.ShutdownGrace = 500 * time.Millisecond
	t.Cleanup(func() { server.ShutdownGrace = old })

	srv, sock := startOwnedServer(t)
	c := dial(t, sock)
	dir := t.TempDir()
	script := "trap '' HUP; echo $$ > " + dir + "/pid; while :; do sleep 0.05; done"
	if _, err := c.NewSession("sh", []string{"-c", script}, "", nil, 80, 24); err != nil {
		t.Fatalf("new: %v", err)
	}
	pid := readPid(t, dir+"/pid")
	time.Sleep(200 * time.Millisecond) // the trap is in place

	start := time.Now()
	_ = srv.Close()
	d := time.Since(start)
	if d < server.ShutdownGrace {
		t.Fatalf("Close took %v, less than the grace %v it owes a program that ignores the hangup", d, server.ShutdownGrace)
	}
	if d > server.ShutdownGrace+server.ShutdownKillWait {
		t.Fatalf("Close took %v, more than the grace plus the kill wait", d)
	}
	if alive(pid) {
		t.Fatal("the program that ignored the hangup survived Close")
	}
}

func TestClose_KillsTheWholeGroup(t *testing.T) {
	old := server.ShutdownGrace
	server.ShutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { server.ShutdownGrace = old })

	srv, sock := startOwnedServer(t)
	c := dial(t, sock)
	dir := t.TempDir()
	// A background job in the session's process group that ignores the
	// hangup, like a dev server left running under a shell.
	script := "(trap '' HUP; exec sleep 1000) & echo $! > " + dir + "/pid; wait"
	if _, err := c.NewSession("sh", []string{"-c", script}, "", nil, 80, 24); err != nil {
		t.Fatalf("new: %v", err)
	}
	pid := readPid(t, dir+"/pid")
	server.KillLater(t, pid)

	_ = srv.Close()
	waitFor(t, "the background job to be killed", func() bool { return !alive(pid) })
}

// requireLinux skips a test that relies on the /proc scan of a session's
// members, which only Linux has.
func requireLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("needs the Linux /proc session scan")
	}
}

func shortGrace(t *testing.T) {
	t.Helper()
	old := server.ShutdownGrace
	server.ShutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { server.ShutdownGrace = old })
}

// The main program exits on the hangup but a job that ignored it lives on, in
// the session's process group.
func TestClose_KillsAJobThatOutlivesTheMainProgram(t *testing.T) {
	shortGrace(t)
	srv, sock := startOwnedServer(t)
	c := dial(t, sock)
	dir := t.TempDir()
	script := "(trap '' HUP; exec sleep 1000 </dev/null >/dev/null 2>&1) & echo $! > " + dir + "/pid; wait"
	if _, err := c.NewSession("sh", []string{"-c", script}, "", nil, 80, 24); err != nil {
		t.Fatalf("new: %v", err)
	}
	pid := readPid(t, dir+"/pid")
	time.Sleep(300 * time.Millisecond) // the job's trap is in place
	server.KillLater(t, pid)

	_ = srv.Close()
	waitFor(t, "the job to be killed", func() bool { return !alive(pid) })
}

// Job control gives the job a process group of its own; it is still in the
// session.
func TestClose_KillsAJobInItsOwnProcessGroup(t *testing.T) {
	requireLinux(t)
	shortGrace(t)
	srv, sock := startOwnedServer(t)
	c := dial(t, sock)
	dir := t.TempDir()
	script := "set -m; (trap '' HUP; exec sleep 1000 </dev/null >/dev/null 2>&1) & echo $! > " + dir + "/pid; wait"
	if _, err := c.NewSession("sh", []string{"-c", script}, "", nil, 80, 24); err != nil {
		t.Fatalf("new: %v", err)
	}
	pid := readPid(t, dir+"/pid")
	time.Sleep(300 * time.Millisecond) // the job's trap is in place
	server.KillLater(t, pid)

	_ = srv.Close()
	waitFor(t, "the job to be killed", func() bool { return !alive(pid) })
}

func TestClose_KillsAnInteractiveShellsBackgroundJob(t *testing.T) {
	requireLinux(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	shortGrace(t)
	srv, sock := startOwnedServer(t)
	c := dial(t, sock)
	dir := t.TempDir()
	id, err := c.NewSession(bash, []string{"--norc", "-i"}, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := c.WritePane(id, []byte("(trap '' HUP; exec sleep 1000) & echo $! > "+dir+"/pid\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	pid := readPid(t, dir+"/pid")
	time.Sleep(300 * time.Millisecond) // the job's trap is in place
	server.KillLater(t, pid)

	_ = srv.Close()
	waitFor(t, "the job to be killed", func() bool { return !alive(pid) })
}

// A background job holding the PTY slave keeps the read loop from ending; kill
// and gc end the session regardless, and the job with it.
func TestKillAndGC_EndASessionWhoseJobHoldsThePTY(t *testing.T) {
	requireLinux(t)
	for _, how := range []string{"kill", "gc"} {
		t.Run(how, func(t *testing.T) {
			sock := startServer(t)
			c := dial(t, sock)
			dir := t.TempDir()
			script := "(trap '' HUP; exec sleep 1000) & echo $! > " + dir + "/pid; wait"
			id, err := c.NewSession("sh", []string{"-c", script}, "", nil, 80, 24)
			if err != nil {
				t.Fatalf("new: %v", err)
			}
			pid := readPid(t, dir+"/pid")
			server.KillLater(t, pid)

			start := time.Now()
			done := make(chan error, 1)
			go func() {
				if how == "kill" {
					done <- c.Kill(id)
				} else {
					_, err := c.GC(0)
					done <- err
				}
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("%s: %v", how, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not return", how)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Fatalf("%s took %v", how, d)
			}
			if listed(t, c, id) {
				t.Fatal("the session is still listed")
			}
			waitFor(t, "the job to be killed", func() bool { return !alive(pid) })
		})
	}
}

// A process outside the killed groups, session and scope (here one that called
// setsid) holds the PTY slave, so closing the master does not end the read
// loop. kill and gc still answer, the session leaves the list, attached
// clients hear it close once, and the process is left running.
func TestKillAndGC_AbandonASessionHeldByAnEscapedProcess(t *testing.T) {
	requireLinux(t)
	old := server.ShutdownKillWait
	server.ShutdownKillWait = 300 * time.Millisecond
	t.Cleanup(func() { server.ShutdownKillWait = old })

	for _, how := range []string{"kill", "gc"} {
		t.Run(how, func(t *testing.T) {
			sock := startServer(t)
			c := dial(t, sock)
			watcher := dial(t, sock)
			dir := t.TempDir()
			script := `trap "" HUP; setsid sh -c 'echo $$ > ` + dir + `/pid; exec sleep 601' & exit 3`
			id, err := c.NewSession("sh", []string{"-c", script}, "", nil, 80, 24)
			if err != nil {
				t.Fatalf("new: %v", err)
			}
			pid := readPid(t, dir+"/pid")
			server.KillLater(t, pid)
			if err := watcher.Attach(id, 80, 24); err != nil {
				t.Fatalf("attach: %v", err)
			}
			time.Sleep(300 * time.Millisecond) // the program has exited; the escapee holds the slave

			// The kill wait, the scope kill (none here) and slack.
			limit := server.ShutdownKillWait + 2*time.Second + time.Second
			start := time.Now()
			answered := make(chan error, 1)
			go func() {
				if how == "kill" {
					answered <- c.Kill(id)
				} else {
					_, err := c.GC(0)
					answered <- err
				}
			}()
			select {
			case err = <-answered:
			case <-time.After(limit):
				t.Fatalf("%s did not answer within %v: the abandon path is gone", how, limit)
			}
			if err != nil {
				t.Fatalf("%s: %v", how, err)
			}
			if d := time.Since(start); d < server.ShutdownKillWait {
				t.Fatalf("%s answered after %v, before the kill wait: the session was not held", how, d)
			}
			if listed(t, c, id) {
				t.Fatal("the session is still listed right after the reply")
			}
			if reaped, err := c.GC(0); err != nil || len(reaped) != 0 {
				t.Fatalf("a later gc reaped %v, %v; the session should be gone", reaped, err)
			}

			closed := 0
			count := func(wait time.Duration) {
				timeout := time.After(wait)
				for {
					select {
					case m, ok := <-watcher.Events():
						if !ok {
							return
						}
						if m.Type == protocol.TypeSessionClosed && m.Session == id {
							closed++
						}
					case <-timeout:
						return
					}
				}
			}
			count(300 * time.Millisecond)
			if closed != 1 {
				t.Fatalf("the attached client heard session_closed %d times, want 1", closed)
			}
			// The read loop ends for real once the escapee lets go: nothing
			// more is announced.
			_ = syscall.Kill(pid, syscall.SIGKILL)
			count(500 * time.Millisecond)
			if closed != 1 {
				t.Fatalf("session_closed arrived %d times in all, want 1", closed)
			}
		})
	}
}
