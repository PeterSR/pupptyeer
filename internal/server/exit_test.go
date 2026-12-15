package server

import (
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	client "github.com/PeterSR/pupptyeer/clients/go"
	"github.com/PeterSR/pupptyeer/internal/protocol"
	"github.com/PeterSR/pupptyeer/pkg/ptysession"
)

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "d.sock")
	srv, err := New(sock)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	return srv, sock
}

func keptCount(srv *Server) int {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return len(srv.exited)
}

func waitUntil(t *testing.T, what string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !pred() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestShutdownKeepsNoExits(t *testing.T) {
	old := ShutdownGrace
	ShutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { ShutdownGrace = old })

	srv, sock := newTestServer(t)
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 3; i++ {
		if _, err := c.NewSession("cat", nil, "", nil, 80, 24); err != nil {
			t.Fatal(err)
		}
	}
	// One that ignores the hangup and is killed after the grace.
	if _, err := c.NewSession("sh", []string{"-c", "trap '' HUP; while :; do sleep 0.05; done"}, "", nil, 80, 24); err != nil {
		t.Fatal(err)
	}
	_ = srv.Close()
	waitUntil(t, "every session gone", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return len(srv.sessions) == 0
	})
	if n := keptCount(srv); n != 0 {
		t.Fatalf("shutdown kept %d exits, want none", n)
	}
}

func TestGCKeepsNoExit(t *testing.T) {
	srv, sock := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.NewSession("cat", nil, "", nil, 80, 24); err != nil {
		t.Fatal(err)
	}
	reaped, err := c.GC(0)
	if err != nil || len(reaped) != 1 {
		t.Fatalf("gc = %v, %v", reaped, err)
	}
	waitUntil(t, "the session gone", func() bool { return len(srv.listSessions("", true)) == 0 })
	if n := keptCount(srv); n != 0 {
		t.Fatalf("gc kept %d exits, want none", n)
	}
}

func TestKeptExitsAreCapped(t *testing.T) {
	srv, _ := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	n := maxExited + 10
	for i := 0; i < n; i++ {
		sess := &session{namespace: "default", id: strconv.Itoa(i)}
		srv.sessions[sessKey{"default", sess.id}] = sess
		srv.finishSession(sess, i, true, nil)
		// The oldest is chosen by timestamp; keep each distinct.
		time.Sleep(time.Microsecond)
	}
	if got := keptCount(srv); got != maxExited {
		t.Fatalf("kept %d exits, want the cap %d", got, maxExited)
	}
	// The oldest went first.
	if _, ok := srv.keptExit("default", "0"); ok {
		t.Error("the oldest exit survived the cap")
	}
	if rec, ok := srv.keptExit("default", strconv.Itoa(n-1)); !ok || rec.code != n-1 {
		t.Errorf("newest exit = %d, %v", rec.code, ok)
	}
}

// A session whose id a newer session has taken over records nothing and
// removes nothing: the new one's fresh start must not be undone.
func TestFinishSessionLeavesAReusedID(t *testing.T) {
	srv, _ := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	key := sessKey{"default", "x"}
	old := &session{namespace: "default", id: "x"}
	fresh := &session{namespace: "default", id: "x"}
	srv.sessions[key] = fresh
	srv.finishSession(old, 5, true, nil)
	if srv.sessions[key] != fresh {
		t.Error("the finished session evicted the one now holding its id")
	}
	if n := keptCount(srv); n != 0 {
		t.Errorf("kept %d exits for a session that no longer held its id", n)
	}
	delete(srv.sessions, key) // a fake has no child for Close to hang up
}

// An attach that finds a session after onExit has taken its snapshot would
// never hear the end of it; it must be refused, not registered.
func TestAttachToAClosedSessionIsRefused(t *testing.T) {
	srv, _ := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	sess, err := newSession(srv, protocol.Message{Command: "cat"})
	if err != nil {
		t.Fatal(err)
	}
	sess.markReady()
	t.Cleanup(sess.kill)

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := newConn(srv, a)

	sess.core.Locked(func(lc ptysession.LockedSession) { sess.closed = true })
	if sess.attach(c, 1, 80, 24, true) {
		t.Fatal("attach to a closed session succeeded")
	}
	if len(c.out) != 0 || len(sess.attachments) != 0 {
		t.Fatalf("a refused attach left %d queued messages, %d attachments", len(c.out), len(sess.attachments))
	}
}

func TestClosingRefusesNewSessionsAndConnections(t *testing.T) {
	srv, sock := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitUntil(t, "the client registered", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return len(srv.conns) == 1
	})

	srv.closing.Store(true)
	if _, err := c.NewSession("cat", nil, "", nil, 80, 24); err == nil || err.Error() != errShuttingDown {
		t.Fatalf("new_session while closing = %v, want %q", err, errShuttingDown)
	}
	if n := len(srv.listSessions("", true)); n != 0 {
		t.Fatalf("%d sessions after the refused create", n)
	}

	// A connection accepted now is dropped unregistered, so Close could not
	// have missed it.
	nc, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = nc.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := nc.Read(make([]byte, 1)); err == nil {
		t.Fatal("read on a connection accepted while closing returned data")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("connection accepted while closing was left open")
	}
	srv.mu.Lock()
	n := len(srv.conns)
	srv.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d registered connections, want only the first client's", n)
	}
}

// Close waits for a create already underway, so the session it is about to
// register is hung up with the rest instead of escaping the shutdown.
func TestCloseWaitsForACreateUnderway(t *testing.T) {
	old := ShutdownGrace
	ShutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { ShutdownGrace = old })

	srv, sock := newTestServer(t)
	entered := make(chan *session, 1)
	release := make(chan struct{})
	srv.createHook = func(s *session) {
		entered <- s
		<-release
	}
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() { _, _ = c.NewSession("sleep", []string{"30"}, "", nil, 80, 24) }()
	sess := <-entered

	closed := make(chan struct{})
	go func() { _ = srv.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a create was underway")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	select {
	case <-sess.core.Done():
	default:
		t.Fatal("the session created during the shutdown survived Close")
	}
}

// A program that exits before its session is registered must still be
// deregistered afterwards: onExit waits for the registration to settle.
func TestSessionThatExitsBeforeItIsRegisteredIsNotListed(t *testing.T) {
	srv, sock := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	srv.createHook = func(s *session) {
		<-s.core.Done()
		time.Sleep(100 * time.Millisecond) // onExit has had its chance to run
	}
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.NewSession("sh", []string{"-c", "exit 0"}, "", nil, 80, 24); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the exited session to leave the list", func() bool {
		ss, err := c.ListSessions()
		return err == nil && len(ss) == 0
	})
}

// kill answers only once the session has left the registry, not merely once
// its child is reaped, so a list right after its reply never shows it. The
// registry lock is held to keep the session in it after the reap.
func TestKillWaitsForTheSessionToLeaveTheRegistry(t *testing.T) {
	srv, _ := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	sess, err := newSession(srv, protocol.Message{Command: "cat"})
	if err != nil {
		t.Fatal(err)
	}
	if srv.addSession(sess) != sess {
		t.Fatal("not registered")
	}
	sess.markReady()

	srv.mu.Lock()
	done := make(chan struct{})
	go func() { sess.kill(); close(done) }()
	select {
	case <-sess.core.Done():
	case <-time.After(5 * time.Second):
		srv.mu.Unlock()
		t.Fatal("the child was never reaped")
	}
	select {
	case <-done:
		srv.mu.Unlock()
		t.Fatal("kill returned while the session was still in the registry")
	case <-time.After(200 * time.Millisecond):
	}
	srv.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("kill did not return once the session left the registry")
	}
	if srv.getSession("", sess.id) != nil {
		t.Fatal("the session is still registered after kill")
	}
}

// holdCreates makes every create stop between spawning and registering until
// its session is released, and reports the sessions as they arrive.
func holdCreates(srv *Server) (entered chan *session, release func(*session)) {
	entered = make(chan *session, 4)
	var mu sync.Mutex
	gates := map[*session]chan struct{}{}
	srv.createHook = func(s *session) {
		gate := make(chan struct{})
		mu.Lock()
		gates[s] = gate
		mu.Unlock()
		entered <- s
		<-gate
	}
	return entered, func(s *session) {
		mu.Lock()
		defer mu.Unlock()
		close(gates[s])
	}
}

func waitDone(t *testing.T, s *session, what string) {
	t.Helper()
	select {
	case <-s.core.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("%s", what)
	}
}

func shortCloseWaits(t *testing.T) {
	t.Helper()
	oldGrace, oldCreate := ShutdownGrace, createWait
	ShutdownGrace, createWait = 300*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { ShutdownGrace, createWait = oldGrace, oldCreate })
}

// A create Close gave up waiting for registers after Close took its list, so
// Close never hangs it up: the create ends it itself.
func TestCreateThatOutlastsCloseKillsItsSession(t *testing.T) {
	shortCloseWaits(t)
	srv, sock := newTestServer(t)
	entered, release := holdCreates(srv)
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() { _, _ = c.NewSession("sleep", []string{"30"}, "", nil, 80, 24) }()
	sess := <-entered
	t.Cleanup(sess.core.ForceKill)

	closed := make(chan struct{})
	go func() { _ = srv.Close(); close(closed) }()
	waitUntil(t, "Close to take its list", srv.snapshotted.Load)
	release(sess)
	waitDone(t, sess, "the session registered after Close's snapshot survived")
	<-closed
}

// A create that lost the requested-id race was never registered, so Close does
// not know it either: the create ends it itself, also while Close is still
// waiting for creates.
func TestCreateThatLostTheIDRaceDuringCloseKillsItsSession(t *testing.T) {
	srv, sock := newTestServer(t)
	entered, release := holdCreates(srv)
	var cs []*client.Client
	for i := 0; i < 2; i++ {
		c, err := client.Dial(sock)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		cs = append(cs, c)
		go func() {
			_, _ = c.NewSession("sleep", []string{"30"}, "", nil, 80, 24, client.WithSessionID("dup"), client.WithGetOrCreate())
		}()
	}
	first, second := <-entered, <-entered
	t.Cleanup(first.core.ForceKill)
	t.Cleanup(second.core.ForceKill)

	closed := make(chan struct{})
	go func() { _ = srv.Close(); close(closed) }()
	waitUntil(t, "Close to start", srv.closing.Load)
	release(first) // wins the id
	waitUntil(t, "the winner to register", func() bool { return srv.getSession("", "dup") == first })
	release(second)
	waitDone(t, second, "the session that lost the id race survived the shutdown")
	<-closed
	waitDone(t, first, "the winner survived Close")
}

// A program that exits while the daemon is shutting down was ended by the
// shutdown, not by itself: its exit is not kept for a later attach.
func TestExitDuringCloseKeepsNothing(t *testing.T) {
	for _, closing := range []bool{false, true} {
		srv, _ := newTestServer(t)
		srv.closing.Store(closing)
		sess, err := newSession(srv, protocol.Message{Command: "sh", Args: []string{"-c", "sleep 0.3; exit 5"}})
		if err != nil {
			t.Fatal(err)
		}
		if srv.addSession(sess) != sess {
			t.Fatal("not registered")
		}
		sess.markReady()
		waitDone(t, sess, "the program never exited")
		<-sess.gone
		want := 1
		if closing {
			want = 0
		}
		if got := keptCount(srv); got != want {
			t.Errorf("closing=%v: kept %d exits, want %d", closing, got, want)
		}
		srv.closing.Store(false)
		_ = srv.Close()
	}
}

// A notice that a session ended must not reach a connection that has since
// attached to a newer session which reused the id, nor undo that attachment.
func TestEndNoticeSkipsAConnAttachedToANewerSession(t *testing.T) {
	srv, _ := newTestServer(t)
	t.Cleanup(func() { _ = srv.Close() })
	start := func() *session {
		s, err := newSession(srv, protocol.Message{Command: "cat", RequestedID: "reused"})
		if err != nil {
			t.Fatal(err)
		}
		s.markReady()
		t.Cleanup(s.kill)
		return s
	}
	older, newer := start(), start()
	nc, peer := net.Pipe()
	defer nc.Close()
	defer peer.Close()
	c := newConn(srv, nc)

	if !older.attach(c, 1, 80, 24, true) || !newer.attach(c, 2, 80, 24, true) {
		t.Fatal("attach refused")
	}
	for len(c.out) > 0 {
		<-c.out
	}
	older.notifyClosed(0)
	select {
	case b := <-c.out:
		t.Fatalf("the connection attached to the newer session was told %s", b)
	default:
	}
	if !c.attachedTo(newer) {
		t.Fatal("the end of the older session dropped the attachment to the newer one")
	}
}
