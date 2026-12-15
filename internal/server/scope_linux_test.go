package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/pupptyeer/internal/protocol"
	"github.com/PeterSR/pupptyeer/pkg/ptysession"
)

func requireUserManager(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := sd.NewUserConnectionContext(ctx)
	if err != nil {
		t.Skipf("no systemd user manager: %v", err)
	}
	conn.Close()
}

// scopedServer is a server with scope placement on, and a namespace of its
// own to put sessions in. Skips without a systemd user manager.
func scopedServer(t *testing.T) (*Server, string) {
	t.Helper()
	requireUserManager(t)
	srv, err := New(filepath.Join(t.TempDir(), "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv.EnableScopes()
	ns := "test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	// Registered first so it runs last: the test's namespace slice must not
	// outlive it, whatever the test left running in it.
	t.Cleanup(func() { stopSliceOf(t, ns) })
	t.Cleanup(func() { _ = srv.Close() })
	return srv, ns
}

// stopSliceOf stops the namespace's slice once its processes are gone.
func stopSliceOf(t *testing.T, ns string) {
	t.Helper()
	p := newScopePlacer()
	defer p.close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
		p.stopSliceIfEmpty(ctx, namespaceSlice(ns))
		cancel()
		if !sliceLoaded(p, ns) || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sliceLoaded(p, ns) {
		t.Errorf("slice %s is still loaded", namespaceSlice(ns))
	}
}

func sliceLoaded(p *scopePlacer, ns string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	var cg string
	_ = p.do(ctx, func(conn *sd.Conn) error {
		prop, err := conn.GetUnitTypePropertyContext(ctx, namespaceSlice(ns), "Slice", "ControlGroup")
		if err == nil {
			cg, _ = prop.Value.Value().(string)
		}
		return err
	})
	return cg != ""
}

func cgroupOf(t *testing.T, pid int) string {
	t.Helper()
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestScopePlacement files a real session under the user manager and reads
// its cgroup back. Skipped without a systemd user manager.
func TestScopePlacement(t *testing.T) {
	srv, ns := scopedServer(t)
	sess, err := newSession(srv, protocol.Message{Command: "sleep", Args: []string{"30"}, Namespace: ns, RequestedID: "s-1"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	t.Cleanup(sess.kill)

	want := "/" + rootSlice + "/" + namespaceSlice(ns) + "/" + sessionScope(ns, "s-1", 1)
	if b := cgroupOf(t, sess.core.Pid()); !strings.Contains(b, want+"\n") {
		t.Fatalf("cgroup = %q, want it to end in %q", b, want)
	}
}

// A process forked before placement is in the daemon's cgroup, not the
// scope's; placement sweeps the session's other processes in.
func TestScopePlacementSweepsTheSession(t *testing.T) {
	srv, ns := scopedServer(t)
	sess, err := newSession(srv, protocol.Message{Command: "sh", Args: []string{"-c", "sleep 31 & exec sleep 32"}, Namespace: ns, RequestedID: "sweep"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	t.Cleanup(sess.kill)
	pid := sess.core.Pid()
	t.Cleanup(func() {
		for _, m := range ptysession.SessionMembers(pid) {
			_ = syscall.Kill(m, syscall.SIGKILL)
		}
	})

	want := sessionScope(ns, "sweep", 1)
	deadline := time.Now().Add(3 * time.Second)
	for {
		members := ptysession.SessionMembers(pid)
		inScope := 0
		for _, m := range members {
			if strings.Contains(cgroupOf(t, m), want) {
				inScope++
			}
		}
		if len(members) == 2 && inScope == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session members %v, %d of them in %s", members, inScope, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// An id reused while the previous session's scope still holds a nohup job
// gets the next generation's scope instead of failing placement.
func TestScopePlacementReusedIDWithSurvivor(t *testing.T) {
	srv, ns := scopedServer(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	// The shell outlives nohup's SIGHUP setup, or its exit hangs the job up.
	script := "sleep 0.3; nohup sleep 33 </dev/null >/dev/null 2>&1 & echo $! > " + pidFile + "; sleep 0.3"
	first, err := newSession(srv, protocol.Message{Command: "sh", Args: []string{"-c", script}, Namespace: ns, RequestedID: "reuse"})
	if err != nil {
		t.Fatal(err)
	}
	first.markReady()
	if first.scope.unit != sessionScope(ns, "reuse", 1) {
		t.Fatalf("first scope = %q", first.scope.unit)
	}
	<-first.core.Done()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	survivor, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	killLater(t, survivor)

	second, err := newSession(srv, protocol.Message{Command: "sleep", Args: []string{"30"}, Namespace: ns, RequestedID: "reuse"})
	if err != nil {
		t.Fatal(err)
	}
	second.markReady()
	t.Cleanup(second.kill)
	if want := sessionScope(ns, "reuse", 2); second.scope.unit != want {
		t.Fatalf("second scope = %q, want %q", second.scope.unit, want)
	}
	if b := cgroupOf(t, second.core.Pid()); !strings.Contains(b, sessionScope(ns, "reuse", 2)+"\n") {
		t.Fatalf("cgroup = %q", b)
	}
}

// Close kills what escaped the session's process groups and its sid: a job
// that called setsid after placement is still in the scope.
func TestScopeCloseKillsWhatLeftTheSession(t *testing.T) {
	old := ShutdownGrace
	ShutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { ShutdownGrace = old })

	srv, ns := scopedServer(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := "sleep 0.4; setsid sh -c 'trap \"\" HUP; echo $$ > " + pidFile + "; exec sleep 1000' & wait"
	sess, err := newSession(srv, protocol.Message{Command: "sh", Args: []string{"-c", script}, Namespace: ns, RequestedID: "escape"})
	if err != nil {
		t.Fatal(err)
	}
	if srv.addSession(sess) != sess {
		t.Fatal("not registered")
	}
	sess.markReady()
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for pid == 0 {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if time.Now().After(deadline) {
			t.Fatal("the escaped job never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	killLater(t, pid)

	_ = srv.Close()
	deadline = time.Now().Add(5 * time.Second)
	for procAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatal("the job in a session of its own survived Close")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func procAlive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return len(f) > 0 && f[0] != "Z"
}

func waitSliceGone(t *testing.T, ns string) {
	t.Helper()
	p := newScopePlacer()
	defer p.close()
	waitUntil(t, "the namespace slice to be stopped", func() bool { return !sliceLoaded(p, ns) })
}

// A session whose program exits leaves no namespace slice behind.
func TestScopeSliceStoppedAfterExit(t *testing.T) {
	srv, ns := scopedServer(t)
	sess, err := newSession(srv, protocol.Message{Command: "sleep", Args: []string{"0.3"}, Namespace: ns, RequestedID: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	waitSliceGone(t, ns)
}

// ... and neither does one that is killed.
func TestScopeSliceStoppedAfterKill(t *testing.T) {
	srv, ns := scopedServer(t)
	sess, err := newSession(srv, protocol.Message{Command: "sleep", Args: []string{"30"}, Namespace: ns, RequestedID: "killed"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	sess.kill()
	waitSliceGone(t, ns)
}

// ... nor one the daemon's shutdown ends.
func TestScopeSliceStoppedAfterClose(t *testing.T) {
	srv, ns := scopedServer(t)
	sess, err := newSession(srv, protocol.Message{Command: "sleep", Args: []string{"30"}, Namespace: ns, RequestedID: "closed"})
	if err != nil {
		t.Fatal(err)
	}
	if srv.addSession(sess) != sess {
		t.Fatal("not registered")
	}
	sess.markReady()
	_ = srv.Close()
	waitSliceGone(t, ns)
}

// A slice that still holds a nohup survivor is never stopped: that would kill it.
func TestScopeSliceKeptWhileASurvivorRuns(t *testing.T) {
	srv, ns := scopedServer(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := "sleep 0.3; nohup sleep 34 </dev/null >/dev/null 2>&1 & echo $! > " + pidFile + "; sleep 0.3"
	sess, err := newSession(srv, protocol.Message{Command: "sh", Args: []string{"-c", script}, Namespace: ns, RequestedID: "survivor"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	<-sess.core.Done()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	survivor, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	killLater(t, survivor)

	time.Sleep(500 * time.Millisecond) // the release after the exit has run
	p := newScopePlacer()
	defer p.close()
	if !sliceLoaded(p, ns) {
		t.Fatal("the slice holding a surviving job was stopped")
	}
	if !procAlive(survivor) {
		t.Fatal("the surviving job was killed")
	}
}

// With no user bus at all (a container) there is no placer, so no session
// tries to place itself and none warns.
func TestNoPlacerWithoutAUserBus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	if newScopePlacer() != nil {
		t.Fatal("a placer without any bus")
	}
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if newScopePlacer() == nil {
		t.Fatal("no placer although the runtime dir has a bus socket")
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
	if newScopePlacer() == nil {
		t.Fatal("no placer although the bus address is set")
	}
}

// A closed placer does not reconnect.
func TestClosedPlacerRefusesToConnect(t *testing.T) {
	scopedServer(t) // skips without a user manager
	p := newScopePlacer()
	p.close()
	if _, err := p.connect(context.Background()); !errors.Is(err, errPlacerClosed) {
		t.Fatalf("connect after close = %v, want errPlacerClosed", err)
	}
}

// leftoverSlice makes a namespace slice that is empty and nobody will release:
// a session placed by a placer that is then forgotten, whose program exited.
func leftoverSlice(t *testing.T) string {
	t.Helper()
	requireUserManager(t)
	ns := "stale-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	p := newScopePlacer()
	defer p.close()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if ref := p.place(cmd.Process.Pid, ns, "x", "sleep", "", make(chan struct{}), nil); ref.unit == "" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("placement failed")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	waitUntil(t, "the leftover slice to empty", func() bool {
		return sliceLoaded(p, ns) && sliceEmpty(p, ns)
	})
	return ns
}

func sliceEmpty(p *scopePlacer, ns string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	var cg string
	_ = p.do(ctx, func(conn *sd.Conn) error {
		prop, err := conn.GetUnitTypePropertyContext(ctx, namespaceSlice(ns), "Slice", "ControlGroup")
		if err == nil {
			cg, _ = prop.Value.Value().(string)
		}
		return err
	})
	return cg != "" && cgroupEmpty(cg)
}

// Only the namespace of the session that ended is cleaned up: an empty slice
// of another namespace (another daemon's, or a crashed run's) is left alone,
// neither at the daemon's start nor when a session ends, since stopping it
// could take down a session another process is placing in it at that instant.
func TestOnlyTheEndedSessionsSliceIsStopped(t *testing.T) {
	other := leftoverSlice(t)
	srv, ns := scopedServer(t)
	sess, err := newSession(srv, protocol.Message{Command: "sleep", Args: []string{"0.3"}, Namespace: ns, RequestedID: "r"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	waitSliceGone(t, ns)
	p := newScopePlacer()
	defer p.close()
	if !sliceLoaded(p, other) {
		t.Fatal("the empty slice of another namespace was stopped")
	}
}

// The main program exiting before placement leaves its session's other
// processes to be placed in a scope of their own.
func TestPlacementOfASessionWhoseLeaderIsGone(t *testing.T) {
	srv, ns := scopedServer(t)
	core, err := ptysession.Start(ptysession.Config{
		Command: "sh",
		Args:    []string{"-c", "nohup sleep 31 </dev/null >/dev/null 2>&1 & sleep 0.2; exit 0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	<-core.Done()
	members := ptysession.SessionMembers(core.Pid())
	if len(members) != 1 {
		t.Fatalf("session members after the leader exited = %v, want the one survivor", members)
	}
	killLater(t, members[0])

	ref := srv.placer.place(core.Pid(), ns, "late", "sh", "", core.Done(), nil)
	unit := ref.unit
	if want := sessionScope(ns, "late", 1); unit != want {
		t.Fatalf("scope = %q, want %q", unit, want)
	}
	t.Cleanup(func() { srv.placer.end(ref) })
	if b := cgroupOf(t, members[0]); !strings.Contains(b, unit+"\n") {
		t.Fatalf("survivor's cgroup = %q, want it in %s", b, unit)
	}
}

// With nothing left of the session there is nothing to place.
func TestNoPlacementOfAFinishedSession(t *testing.T) {
	srv, ns := scopedServer(t)
	core, err := ptysession.Start(ptysession.Config{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	<-core.Done()
	if ref := srv.placer.place(core.Pid(), ns, "none", "true", "", core.Done(), nil); ref.unit != "" {
		t.Fatalf("placed a finished session as %q", ref.unit)
	}
}

// A failed first look-up of the daemon's own unit is retried on the next
// connection instead of being taken for "runs in no service" for good.
func TestServiceLookupFailureIsRetried(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	calls := 0
	p.unitOfPID = func(ctx context.Context, conn *sd.Conn, pid uint32) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("transient")
		}
		return "pupptyeer.service", nil
	}
	conn, err := p.connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := p.boundService(); got != "" {
		t.Fatalf("service = %q after a failed look-up", got)
	}
	p.dropConn(conn)
	if _, err := p.connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.boundService(); got != "pupptyeer.service" {
		t.Fatalf("service = %q after the retry, want pupptyeer.service", got)
	}
}

// systemd reuses a scope's name for the next scope started under it. Ending
// or releasing a session whose scope was collected must not touch the new
// scope, which belongs to whoever started it (another client's session with
// the same namespace and id, or another daemon's).
func TestEndAndReleaseLeaveANewerScopeOfTheSameName(t *testing.T) {
	requireUserManager(t)
	ns := "reuse-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	p := newScopePlacer()
	defer p.close()

	sleeper := func() *exec.Cmd {
		cmd := exec.Command("sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	first := sleeper()
	old := p.place(first.Process.Pid, ns, "x", "sleep", "", make(chan struct{}), nil)
	if old.unit == "" {
		t.Fatal("placement failed")
	}
	_ = first.Process.Kill()
	_ = first.Wait()
	waitUntil(t, "the first scope to be collected", func() bool {
		var mine bool
		_ = p.do(context.Background(), func(conn *sd.Conn) (err error) {
			mine, err = ours(context.Background(), conn, old)
			return err
		})
		return !mine
	})

	second := sleeper()
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	err := p.do(ctx, func(conn *sd.Conn) error {
		return startScope(ctx, conn, old.unit, namespaceSlice(ns), "newer", []int{second.Process.Pid}, "")
	})
	if err != nil {
		t.Fatal(err)
	}

	p.end(old)
	p.release(old)
	if !procAlive(second.Process.Pid) {
		t.Fatal("ending the old session killed the newer scope of the same name")
	}
	if !strings.Contains(cgroupOf(t, second.Process.Pid), old.unit) {
		t.Fatalf("the newer scope was stopped: cgroup = %q", cgroupOf(t, second.Process.Pid))
	}
}

// startTestService runs a throwaway transient service for a scope to be bound
// to, since the daemon's own unit does not exist on every machine. It skips
// the test when no such service can be started.
func startTestService(t *testing.T, name string) string {
	t.Helper()
	run, err := exec.LookPath("systemd-run")
	if err != nil {
		t.Skip("no systemd-run")
	}
	service := "ptytest-" + name + ".service"
	if out, err := exec.Command(run, "--user", "--collect", "--unit="+service, "sleep", "60").CombinedOutput(); err != nil {
		t.Skipf("cannot start a transient service: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("systemctl", "--user", "stop", service).Run() })
	return service
}

// Scopes are bound to the daemon's service, and stopped only after it.
func TestScopeIsBoundToTheDaemonsService(t *testing.T) {
	requireUserManager(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	service := startTestService(t, "bind-"+suffix)

	ns := "bind-" + suffix
	t.Cleanup(func() { stopSliceOf(t, ns) })
	p := newScopePlacer()
	defer p.close()
	p.unitOfPID = func(context.Context, *sd.Conn, uint32) (string, error) { return service, nil }

	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ref := p.place(cmd.Process.Pid, ns, "x", "sleep", "", make(chan struct{}), nil)
	if ref.unit == "" {
		t.Fatal("placement failed")
	}
	t.Cleanup(func() { p.end(ref) })

	for _, prop := range []string{"BindsTo", "Before"} {
		ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
		var names []string
		err := p.do(ctx, func(conn *sd.Conn) error {
			got, err := conn.GetUnitPropertyContext(ctx, ref.unit, prop)
			if err == nil {
				names, _ = got.Value.Value().([]string)
			}
			return err
		})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		// systemd adds its own entries (shutdown.target) to Before.
		if !slices.Contains(names, service) {
			t.Errorf("%s = %v, want it to hold %s", prop, names, service)
		}
	}
}

// A child that exits while its scope is starting fails the whole start with
// "No such process"; what is left of its session is placed instead.
func TestPlacementRetriesWithTheRestOfTheSession(t *testing.T) {
	requireUserManager(t)
	ns := "retry-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	p := newScopePlacer()
	defer p.close()

	cmd := exec.Command("sh", "-c", "nohup sleep 38 </dev/null >/dev/null 2>&1 & sleep 0.2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait() // reaped, so the pid cannot be moved, yet the caller has not noticed
	rest := ptysession.SessionMembers(pid)
	if len(rest) != 1 {
		t.Fatalf("session members after the leader exited = %v, want the one survivor", rest)
	}
	killLater(t, rest[0])

	ref := p.place(pid, ns, "retry", "sh", "", make(chan struct{}), nil)
	if ref.unit == "" {
		t.Fatal("the rest of the session was not placed")
	}
	t.Cleanup(func() { p.end(ref) })
	if b := cgroupOf(t, rest[0]); !strings.Contains(b, ref.unit+"\n") {
		t.Fatalf("survivor's cgroup = %q, want it in %s", b, ref.unit)
	}
}

// A daemon outside the user manager (SSH, cron) is answered NoUnitForPID: it
// runs in no service, which is known for good and worth no warning or retry.
func TestNoUnitForPIDIsKnownAsNoService(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	calls := 0
	p.unitOfPID = func(context.Context, *sd.Conn, uint32) (string, error) {
		calls++
		return "", dbus.Error{Name: noUnitForPID}
	}
	conn, err := p.connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	known, warned := p.serviceKnown, p.serviceWarned
	p.mu.Unlock()
	if !known || warned || p.boundService() != "" {
		t.Fatalf("known=%v warned=%v service=%q, want known, unwarned, none", known, warned, p.boundService())
	}
	p.dropConn(conn)
	if _, err := p.connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("unit look-up ran %d times, want once", calls)
	}
}

// A failed first look-up is retried on the cached connection too, without the
// connection having to drop, and the next placement's scope is bound.
func TestServiceLookupRetriedOnCachedConnection(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	calls := 0
	p.unitOfPID = func(context.Context, *sd.Conn, uint32) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("transient")
		}
		return "pupptyeer.service", nil
	}
	conn, err := p.connect(withPlacementTry(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	if p.boundService() != "" {
		t.Fatal("bound after a failed look-up")
	}
	got, err := p.connect(withPlacementTry(context.Background())) // the next placement
	if err != nil {
		t.Fatal(err)
	}
	if got != conn {
		t.Fatal("connection was replaced; the test must not drop it")
	}
	if p.boundService() != "pupptyeer.service" {
		t.Fatalf("service = %q on the cached connection, want pupptyeer.service", p.boundService())
	}
}

// A user manager that never answers leaves the session unscoped within
// placeBudget, well before the shortest client call timeout.
func TestPlacementIsBoundedByBudget(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	p.unitOfPID = func(ctx context.Context, _ *sd.Conn, _ uint32) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	begin := time.Now()
	ref := p.place(cmd.Process.Pid, "budget-"+strconv.FormatInt(time.Now().UnixNano(), 36), "x", "sleep", "", make(chan struct{}), nil)
	if d := time.Since(begin); d > placeBudget+time.Second {
		t.Fatalf("placement took %v, budget %v", d, placeBudget)
	}
	if ref.unit != "" {
		t.Fatalf("placed as %q with an expired budget", ref.unit)
	}
}

// Placements that overlap while the user manager is wedged each get their own
// budget: a placement waits for the running look-up only until its own budget
// ends, so none outlives it.
func TestConcurrentPlacementsAreBoundedByBudget(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	p.unitOfPID = func(ctx context.Context, _ *sd.Conn, _ uint32) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	ns := "budgets-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	const n = 4
	durations := make([]time.Duration, n)
	refs := make([]scopeRef, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		wg.Add(1)
		go func(i, pid int) {
			defer wg.Done()
			begin := time.Now()
			refs[i] = p.place(pid, ns, "x"+strconv.Itoa(i), "sleep", "", make(chan struct{}), nil)
			durations[i] = time.Since(begin)
		}(i, cmd.Process.Pid)
		time.Sleep(400 * time.Millisecond)
	}
	wg.Wait()
	t.Cleanup(func() { p.end(refs...) })
	for i, d := range durations {
		if d > placeBudget+500*time.Millisecond {
			t.Errorf("placement %d took %v, budget %v", i, d, placeBudget)
		}
	}
}

// A failed look-up runs once per placement, however many times the placement
// connects.
func TestServiceLookupRunsOncePerPlacement(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	calls := 0
	p.unitOfPID = func(context.Context, *sd.Conn, uint32) (string, error) {
		calls++
		return "", errors.New("transient")
	}
	ctx := withPlacementTry(context.Background())
	for i := 0; i < 3; i++ {
		if _, err := p.connect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("look-up ran %d times in one placement, want 1", calls)
	}
}

// A scope systemd brings up after the placement budget ran out is identified
// and handed over, with the child in it.
func TestFinishLateAdoptsAScopeStartedAfterTheBudget(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	ns := "late-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	unit := sessionScope(ns, "x", 1)
	done := make(chan string, 1)
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	err := p.do(ctx, func(conn *sd.Conn) error {
		_, err := conn.StartTransientUnitContext(ctx, unit, "fail", []sd.Property{
			sd.PropSlice(namespaceSlice(ns)),
			sd.PropPids(uint32(cmd.Process.Pid)),
			{Name: "CollectMode", Value: dbus.MakeVariant("inactive-or-failed")},
			{Name: "Delegate", Value: dbus.MakeVariant(true)},
		}, done)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var got scopeRef
	p.finishLate(unit, done, ns, cmd.Process.Pid, false, func(ref scopeRef) { got = ref })
	t.Cleanup(func() { p.end(got) })
	if got.unit != unit || got.inv == "" || got.cg == "" {
		t.Fatalf("late ref = %+v, want unit %s with its invocation and cgroup", got, unit)
	}
	if !strings.Contains(cgroupOf(t, cmd.Process.Pid), unit) {
		t.Fatalf("child is in %q, not in %s", cgroupOf(t, cmd.Process.Pid), unit)
	}
}

// A scope that arrives after its session was torn down is ended right away,
// not left running with the child in it.
func TestLateScopeOfAnEndedSessionIsEnded(t *testing.T) {
	srv, ns := scopedServer(t)
	sess, err := newSession(srv, protocol.Message{Command: "sleep", Args: []string{"34"}, Namespace: ns, RequestedID: "ended"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	sess.kill()

	cmd := exec.Command("sleep", "35")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	ref := srv.placer.place(cmd.Process.Pid, ns, "late", "sleep", "", make(chan struct{}), nil)
	if ref.unit == "" {
		t.Fatal("not placed")
	}
	sess.adoptScope(ref)
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("the late scope of an ended session was left running")
	}
}

// Placements that start while another's service look-up is still running
// wait for it, within their budget, and so are all bound to the service.
func TestPlacementsWaitForARunningServiceLookup(t *testing.T) {
	requireUserManager(t)
	service := startTestService(t, "wait-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	p := newScopePlacer()
	defer p.close()
	// Connected first, so the look-up below runs on the cached connection.
	if _, err := p.connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.serviceKnown = false
	p.mu.Unlock()
	started := make(chan struct{})
	p.unitOfPID = func(context.Context, *sd.Conn, uint32) (string, error) {
		close(started)
		time.Sleep(600 * time.Millisecond)
		return service, nil
	}
	ns := "wait-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	const n = 4
	var refs [n]scopeRef
	var wg sync.WaitGroup
	var cmds [n]*exec.Cmd
	for i := range cmds {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		cmds[i] = cmd
	}
	launch := func(i int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			refs[i] = p.place(cmds[i].Process.Pid, ns, "p"+strconv.Itoa(i), "sleep", "", make(chan struct{}), nil)
		}()
	}
	launch(0)
	<-started
	// Together, so their starts interleave.
	for i := 1; i < n; i++ {
		launch(i)
	}
	wg.Wait()
	t.Cleanup(func() { p.end(refs[:]...) })
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	for i, ref := range refs {
		if ref.unit == "" {
			t.Fatalf("placement %d not placed", i)
		}
		var binds []string
		err := p.do(ctx, func(conn *sd.Conn) error {
			prop, err := conn.GetUnitPropertyContext(ctx, ref.unit, "BindsTo")
			if err == nil {
				binds, _ = prop.Value.Value().([]string)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(binds, service) {
			t.Errorf("placement %d BindsTo = %v, want %s", i, binds, service)
		}
	}
}

// A look-up that panics still releases the placements waiting for it.
func TestServiceLookupPanicReleasesWaiters(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	conn, err := p.connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.serviceKnown = false
	p.mu.Unlock()
	p.unitOfPID = func(context.Context, *sd.Conn, uint32) (string, error) { panic("boom") }
	func() {
		defer func() { _ = recover() }()
		p.findService(context.Background(), conn)
	}()
	p.mu.Lock()
	stranded := p.lookupDone != nil
	p.mu.Unlock()
	if stranded {
		t.Fatal("lookupDone left set after a panicking look-up")
	}
}

// close waits for a scope that is still coming up, so its adopt path can end it.
func TestWaitLateWaitsForTheBackgroundFinish(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	ns := "waitlate-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	unit := sessionScope(ns, "x", 1)
	started := make(chan string, 1)
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	err := p.do(ctx, func(conn *sd.Conn) error {
		_, err := conn.StartTransientUnitContext(ctx, unit, "fail", []sd.Property{
			sd.PropSlice(namespaceSlice(ns)),
			sd.PropPids(uint32(cmd.Process.Pid)),
			{Name: "CollectMode", Value: dbus.MakeVariant("inactive-or-failed")},
			{Name: "Delegate", Value: dbus.MakeVariant(true)},
		}, started)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slow := make(chan string, 1)
	go func() { r := <-started; time.Sleep(300 * time.Millisecond); slow <- r }()
	var mu sync.Mutex
	var got scopeRef
	p.goLate(unit, slow, ns, cmd.Process.Pid, false, func(ref scopeRef) { mu.Lock(); got = ref; mu.Unlock() })
	p.waitLate()
	mu.Lock()
	ref := got
	mu.Unlock()
	t.Cleanup(func() { p.end(ref) })
	if ref.unit != unit {
		t.Fatalf("waitLate returned before the late scope was handed over (%+v)", ref)
	}
}

// goLate racing waitLate must either be waited for or refused: never added to
// the WaitGroup while it is waited on, nor left running after waitLate
// returned.
func TestGoLateRacingWaitLate(t *testing.T) {
	for i := 0; i < 500; i++ {
		p := &scopePlacer{}
		done := make(chan string, 1)
		done <- "failed"
		taken := make(chan bool, 1)
		go func() {
			for j := 0; j < i%50; j++ {
				runtime.Gosched()
			}
			taken <- p.goLate("x.scope", done, "ns", 0, false, nil)
		}()
		p.waitLate()
		if <-taken && len(done) != 0 {
			t.Fatalf("round %d: a finish taken during waitLate was not waited for", i)
		}
	}
}

// A held stop of one namespace's slice must not hold up placements in another.
func TestSliceLockIsPerNamespace(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)
	nsA, nsB := "locka-"+stamp, "lockb-"+stamp
	t.Cleanup(func() { stopSliceOf(t, nsA); stopSliceOf(t, nsB) })
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	l, release := p.sliceLockFor(namespaceSlice(nsA))
	l.rw.Lock()
	ctxA, cancelA := context.WithTimeout(context.Background(), 200*time.Millisecond)
	_, errA := p.start(ctxA, nsA, "x", "held", []int{cmd.Process.Pid})
	cancelA()
	if errA == nil || !strings.Contains(errA.Error(), "waiting for slice cleanup") {
		t.Fatalf("placement under a held stop of its own slice: %v", errA)
	}
	ctxB, cancelB := context.WithTimeout(context.Background(), scopeCallTimeout)
	unit, errB := p.start(ctxB, nsB, "x", "free", []int{cmd.Process.Pid})
	cancelB()
	l.rw.Unlock()
	release()
	if errB != nil {
		t.Fatalf("placement in another namespace blocked or failed: %v", errB)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
		defer cancel()
		_ = p.do(ctx, func(conn *sd.Conn) error {
			_, err := conn.StopUnitContext(ctx, unit, "replace", nil)
			return err
		})
	})
	p.mu.Lock()
	left := len(p.sliceLocks)
	p.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d slice locks left after every user released", left)
	}
}

// A scope started right after its namespace's slice was stopped must not
// collide with the stop job: the stop is waited for, not just queued.
func TestPlacementRightAfterSliceStop(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	ns := "restart-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { stopSliceOf(t, ns) })
	const rounds = 60
	start := func() *exec.Cmd {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	// Only the collision counts: under load a placement can also fail by
	// running out of time, which says nothing about the stop being waited for.
	failed := 0
	placeOne := func(pid int, id string) scopeRef {
		ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
		defer cancel()
		unit, err := p.start(ctx, ns, id, "slice stop test", []int{pid})
		if err != nil {
			if dbusErrName(err, "org.freedesktop.systemd1.TransactionIsDestructive") {
				failed++
			}
			return scopeRef{}
		}
		return p.identify(ctx, unit, ns)
	}
	cmd := start()
	ref := placeOne(cmd.Process.Pid, "x0")
	for i := 1; i < rounds; i++ {
		next := start()
		p.end(ref)
		_ = cmd.Process.Kill() // a placement that timed out left it outside any scope
		_ = cmd.Wait()
		ref = placeOne(next.Process.Pid, "x"+strconv.Itoa(i%2))
		cmd = next
	}
	p.end(ref)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if failed > 0 {
		t.Fatalf("%d of %d placements right after a slice stop collided with its stop job", failed, rounds)
	}
}

// The look-up retry is each placement's own: one placement having tried does
// not stop another from trying.
func TestLookupTriedIsPerPlacement(t *testing.T) {
	requireUserManager(t)
	p := newScopePlacer()
	defer p.close()
	calls := 0
	p.unitOfPID = func(context.Context, *sd.Conn, uint32) (string, error) {
		calls++
		return "", errors.New("transient")
	}
	if _, err := p.connect(withPlacementTry(context.Background())); err != nil {
		t.Fatal(err)
	}
	for want := 2; want <= 3; want++ {
		if _, err := p.connect(withPlacementTry(context.Background())); err != nil {
			t.Fatal(err)
		}
		if calls != want {
			t.Fatalf("after %d placements the look-up ran %d times", want, calls)
		}
	}
}
