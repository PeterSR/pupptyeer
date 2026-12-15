//go:build !windows

package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	client "github.com/PeterSR/pupptyeer/clients/go"
)

// unixPair returns the two ends of a connected unix stream socket, as the
// daemon's side and the client's.
func unixPair(t *testing.T) (srvSide, cliSide net.Conn) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "p.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		acc <- c
	}()
	cc, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	sc := <-acc
	t.Cleanup(func() { sc.Close(); cc.Close() })
	return sc, cc
}

func rawTestServer(t *testing.T) (*Server, string, *client.Client) {
	t.Helper()
	srv, sock := newTestServer(t)
	if err := srv.ListenRaw(RawSocketPath(sock)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return srv, sock, c
}

// rawHandshake connects to the raw socket for id and returns the connection
// with the handshake reply line read.
func rawHandshake(t *testing.T, sock, id string) (net.Conn, string) {
	t.Helper()
	nc, err := net.Dial("unix", RawSocketPath(sock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	if _, err := nc.Write([]byte(id + "\n")); err != nil {
		t.Fatal(err)
	}
	var line []byte
	b := make([]byte, 1)
	for !bytes.HasSuffix(line, []byte("\n")) {
		if _, err := nc.Read(b); err != nil {
			t.Fatalf("handshake read: %v", err)
		}
		line = append(line, b...)
	}
	return nc, string(line)
}

func readAllWithin(t *testing.T, nc net.Conn, d time.Duration) ([]byte, error) {
	t.Helper()
	_ = nc.SetReadDeadline(time.Now().Add(d))
	return io.ReadAll(nc)
}

func shortDrain(t *testing.T, d time.Duration) {
	old := rawDrainTimeout
	rawDrainTimeout = d
	t.Cleanup(func() { rawDrainTimeout = old })
}

func numbered(n, size int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = []byte(fmt.Sprintf("%04d", i) + strings.Repeat("x", size-4))
	}
	return out
}

func TestRawFinishDrainsQueuedBurst(t *testing.T) {
	sc, cc := unixPair(t)
	rc := newRawConn(sc)
	t.Cleanup(rc.shutdown)
	var want []byte
	for _, b := range numbered(64, 1024) {
		rc.enqueue(b)
		want = append(want, b...)
	}
	rc.finish() // everything is queued before the writer has run at all
	go rc.writeLoop()
	got, err := readAllWithin(t, cc, 5*time.Second)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read %d bytes, err %v; want all %d then EOF", len(got), err, len(want))
	}
}

func TestRawDrainBoundedForNonReadingClient(t *testing.T) {
	shortDrain(t, 200*time.Millisecond)
	sc, cc := unixPair(t)
	_ = cc // never read
	rc := newRawConn(sc)
	t.Cleanup(rc.shutdown)
	go rc.writeLoop()
	// More than a socket buffer holds, so the writer blocks.
	for _, b := range numbered(64, 32*1024) {
		rc.enqueue(b)
	}
	start := time.Now()
	rc.finish()
	select {
	case <-rc.done:
	case <-time.After(3 * time.Second):
		t.Fatal("a client that never reads held the connection open")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("closed after %v, want about the drain bound", d)
	}
}

func TestRawSlowClientDropLeavesNoHole(t *testing.T) {
	sc, cc := unixPair(t)
	rc := newRawConn(sc)
	t.Cleanup(rc.shutdown)
	const size = 512 << 10
	fit := rawQueueBytes / size
	chunks := numbered(fit+3, size)
	for _, b := range chunks {
		rc.enqueue(b)
	}
	// The drop is synchronous: no chunk can follow the one that overflowed.
	select {
	case <-rc.done:
	default:
		t.Fatal("the slow client was not dropped by the time enqueue returned")
	}
	go rc.writeLoop()
	got, _ := readAllWithin(t, cc, 5*time.Second)
	var prefix []byte
	for _, b := range chunks[:fit] {
		prefix = append(prefix, b...)
	}
	if !bytes.HasPrefix(prefix, got) {
		t.Fatalf("stream has a hole: %d bytes read are not a prefix of what was queued", len(got))
	}
}

// Many small chunks are bounded by bytes, not by count.
func TestRawSmallChunksFitTheByteBudget(t *testing.T) {
	sc, _ := unixPair(t)
	rc := newRawConn(sc)
	t.Cleanup(rc.shutdown)
	chunk := make([]byte, 16)
	fit := rawQueueBytes / rawCost(chunk)
	for i := 0; i < fit; i++ {
		rc.enqueue(chunk)
	}
	select {
	case <-rc.done:
		t.Fatal("dropped with the byte budget not yet used")
	default:
	}
	rc.enqueue(chunk)
	select {
	case <-rc.done:
	default:
		t.Fatal("not dropped once the budget was exceeded")
	}
}

// Per-chunk overhead bounds the chunk count: a stalled reader of a program
// writing a byte at a time is dropped long before millions of chunks pile up.
func TestRawOneByteChunksAreBoundedByCount(t *testing.T) {
	sc, _ := unixPair(t)
	rc := newRawConn(sc)
	t.Cleanup(rc.shutdown)
	n := 0
	for ; n < rawQueueBytes; n++ {
		select {
		case <-rc.done:
			if max := rawQueueBytes/rawChunkOverhead + 1; n > max {
				t.Fatalf("dropped after %d one-byte chunks, want at most %d", n, max)
			}
			return
		default:
		}
		rc.enqueue([]byte{0})
	}
	t.Fatal("never dropped")
}

// A reader that keeps up with a program writing large bursts is never dropped.
func TestRawTightReaderSurvivesLargeBursts(t *testing.T) {
	_, sock, c := rawTestServer(t)
	const burst, count = 2 << 20, 30
	id, err := c.NewSession("sh", []string{"-c",
		fmt.Sprintf("sleep 0.3; dd if=/dev/zero bs=%d count=%d iflag=fullblock 2>/dev/null", burst, count)},
		"", nil, 80, 24, client.WithRaw())
	if err != nil {
		t.Fatal(err)
	}
	nc, line := rawHandshake(t, sock, id)
	if line != "OK\n" {
		t.Fatalf("handshake %q", line)
	}
	n, err := io.Copy(io.Discard, readDeadline{nc, time.Now().Add(30 * time.Second)})
	if err != nil || n != burst*count {
		t.Fatalf("read %d of %d bytes, err %v: the reader that kept up was dropped", n, burst*count, err)
	}
}

// Output that is queued while the reader lags, but fits the byte budget, is
// all delivered: 6 MiB is far past 64 chunks of 32 KiB, well under 8 MiB.
func TestRawLaggingReaderWithinBudgetKept(t *testing.T) {
	shortDrain(t, 10*time.Second) // the 6 MiB is read after the exit, within the drain bound
	srv, sock, c := rawTestServer(t)
	const total = 6 << 20
	id, err := c.NewSession("sh", []string{"-c",
		fmt.Sprintf("sleep 0.3; dd if=/dev/zero bs=%d count=3 iflag=fullblock 2>/dev/null", total/3)},
		"", nil, 80, 24, client.WithRaw())
	if err != nil {
		t.Fatal(err)
	}
	nc, line := rawHandshake(t, sock, id)
	if line != "OK\n" {
		t.Fatalf("handshake %q", line)
	}
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	n, err := io.Copy(io.Discard, readDeadline{nc, time.Now().Add(30 * time.Second)})
	if err != nil || n != total {
		t.Fatalf("read %d of %d bytes, err %v", n, total, err)
	}
}

// A reader that stops reading is dropped once more than the budget is queued,
// and the program still finishes.
func TestRawStalledReaderDroppedOverBudget(t *testing.T) {
	srv, sock, c := rawTestServer(t)
	const total = 24 << 20
	id, err := c.NewSession("sh", []string{"-c",
		fmt.Sprintf("sleep 0.3; dd if=/dev/zero bs=1048576 count=%d iflag=fullblock 2>/dev/null", total>>20)},
		"", nil, 80, 24, client.WithRaw())
	if err != nil {
		t.Fatal(err)
	}
	nc, line := rawHandshake(t, sock, id)
	if line != "OK\n" {
		t.Fatalf("handshake %q", line)
	}
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	n, _ := io.Copy(io.Discard, readDeadline{nc, time.Now().Add(10 * time.Second)})
	if n >= total {
		t.Fatalf("read %d bytes of %d: the stalled reader was not dropped", n, total)
	}
}

// readDeadline gives io.Copy an overall deadline.
type readDeadline struct {
	nc net.Conn
	at time.Time
}

func (r readDeadline) Read(p []byte) (int, error) {
	_ = r.nc.SetReadDeadline(r.at)
	return r.nc.Read(p)
}

func TestRawExitWindowGetsReplayThenEOF(t *testing.T) {
	srv, _, c := rawTestServer(t)
	held := make(chan *session, 1)
	srv.createHook = func(s *session) { held <- s }
	if _, err := c.NewSession("sh", []string{"-c", "printf windowmark"}, "", nil, 80, 24); err != nil {
		t.Fatal(err)
	}
	sess := <-held
	<-sess.gone // exited and notified, as a raw attach that lost the race finds it
	sc, cc := unixPair(t)
	rc := newRawConn(sc)
	t.Cleanup(rc.shutdown)
	go rc.writeLoop()
	sess.attachRaw(rc)
	got, err := readAllWithin(t, cc, 5*time.Second)
	if err != nil || string(got) != "windowmark" {
		t.Fatalf("got %q, %v; want the replay then EOF", got, err)
	}
}

func TestExitedSessionTailOverRawAndAttach(t *testing.T) {
	srv, sock, c := rawTestServer(t)
	id, err := c.NewSession("sh", []string{"-c", "printf 'tailmark\\n'; exit 3"}, "", nil, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })

	nc, line := rawHandshake(t, sock, id)
	if line != "EXITED 3\n" {
		t.Fatalf("handshake = %q", line)
	}
	got, err := readAllWithin(t, nc, 5*time.Second)
	if err != nil || string(got) != "tailmark\r\n" {
		t.Fatalf("raw tail = %q, %v", got, err)
	}

	err = c.Attach(id, 0, 0)
	var ex *client.ExitedError
	if !errors.As(err, &ex) || ex.ExitCode != 3 || string(ex.Output) != "tailmark\r\n" {
		t.Fatalf("attach = %v, %+v", err, ex)
	}
}

func TestExitedSessionWithoutOutputHasEmptyTail(t *testing.T) {
	srv, sock, c := rawTestServer(t)
	id, _ := c.NewSession("sh", []string{"-c", "exit 0"}, "", nil, 80, 24)
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	nc, line := rawHandshake(t, sock, id)
	got, err := readAllWithin(t, nc, 5*time.Second)
	if line != "EXITED 0\n" || err != nil || len(got) != 0 {
		t.Fatalf("handshake %q, tail %q, %v", line, got, err)
	}
}

func TestExitTailClearedOnIDReuse(t *testing.T) {
	srv, _, c := rawTestServer(t)
	if _, err := c.NewSession("sh", []string{"-c", "echo old"}, "", nil, 80, 24, client.WithSessionID("reuse")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	if _, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID("reuse")); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.keptExit("default", "reuse"); ok {
		t.Fatal("a new session inherited the old exit and tail")
	}
	if err := c.Attach("reuse", 0, 0); err != nil {
		t.Fatalf("attach to the new session: %v", err)
	}
}

func TestExitTailCappedAndCopied(t *testing.T) {
	srv, _, c := rawTestServer(t)
	id, err := c.NewSession("sh", []string{"-c", "seq 1 40000"}, "", nil, 80, 24, client.WithRaw())
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	rec, ok := srv.keptExit("default", id)
	if !ok {
		t.Fatal("no kept exit")
	}
	if len(rec.tail) != exitTailBytes {
		t.Fatalf("tail is %d bytes, want the cap %d", len(rec.tail), exitTailBytes)
	}
	if cap(rec.tail) != len(rec.tail) {
		t.Fatalf("tail has capacity %d for %d bytes: it is a sub-slice of a larger snapshot", cap(rec.tail), len(rec.tail))
	}
	if cap(rec.tail) >= ringSize {
		t.Fatalf("tail has capacity %d: it pins the scrollback ring (%d)", cap(rec.tail), ringSize)
	}
	if !bytes.HasSuffix(rec.tail, []byte("40000\r\n")) {
		t.Fatalf("tail does not end with the last line: %q", rec.tail[len(rec.tail)-20:])
	}
}

func TestKilledSessionKeepsNoTail(t *testing.T) {
	srv, sock, c := rawTestServer(t)
	id, _ := c.NewSession("sh", []string{"-c", "echo before; sleep 30"}, "", nil, 80, 24)
	time.Sleep(200 * time.Millisecond)
	if err := c.Kill(id); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the session gone", func() bool { return srv.getSession("default", id) == nil })
	if n := keptCount(srv); n != 0 {
		t.Fatalf("a kill kept %d exits", n)
	}
	_, line := rawHandshake(t, sock, id)
	if !strings.HasPrefix(line, "ERR") {
		t.Fatalf("raw handshake after a kill = %q", line)
	}
}

// A live raw client whose program exits: the whole burst, then EOF.
func TestRawClientGetsBurstAndEOFAtExit(t *testing.T) {
	srv, sock, c := rawTestServer(t)
	id, err := c.NewSession("sh", []string{"-c", "sleep 0.4; seq 1 3000"}, "", nil, 80, 24, client.WithRaw())
	if err != nil {
		t.Fatal(err)
	}
	nc, line := rawHandshake(t, sock, id)
	if line != "OK\n" {
		t.Fatalf("handshake %q", line)
	}
	// Read from the start: the burst overflows the queue of a client that
	// waits for the exit first, and the daemon then drops it.
	type res struct {
		b   []byte
		err error
	}
	done := make(chan res, 1)
	go func() {
		b, err := readAllWithin(t, nc, 10*time.Second)
		done <- res{b, err}
	}()
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	r := <-done
	got, err := r.b, r.err
	if err != nil || !bytes.HasSuffix(got, []byte("3000\r\n")) {
		t.Fatalf("got %d bytes, err %v", len(got), err)
	}
}

// A client that pipelined input after the daemon stopped listening to the
// program still reads the output and a clean EOF, not a reset.
func TestRawCleanEOFWithPipelinedInput(t *testing.T) {
	srv, sock, c := rawTestServer(t)
	id, _ := c.NewSession("sh", []string{"-c", "sleep 0.3; echo byebye"}, "", nil, 80, 24)
	nc, _ := rawHandshake(t, sock, id)
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	if _, err := nc.Write([]byte("late input\n")); err != nil {
		t.Fatal(err)
	}
	got, err := readAllWithin(t, nc, 5*time.Second)
	if errors.Is(err, syscall.ECONNRESET) {
		t.Fatal("connection reset")
	}
	if err != nil || !bytes.Contains(got, []byte("byebye")) {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A client that half-closes its write side right after the handshake to an
// exited session still gets the whole tail: only a live session's raw client
// is detached by its input ending.
func TestRawHalfCloseAfterHandshakeStillGetsExitedTail(t *testing.T) {
	srv, sock, c := rawTestServer(t)
	id, err := c.NewSession("sh", []string{"-c", "seq 1 20000; exit 4"}, "", nil, 80, 24, client.WithRaw())
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	nc, line := rawHandshake(t, sock, id)
	if line != "EXITED 4\n" {
		t.Fatalf("handshake %q", line)
	}
	if err := nc.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := readAllWithin(t, nc, 5*time.Second)
	rec, _ := srv.keptExit("default", id)
	if err != nil || !bytes.Equal(got, rec.tail) || len(got) != exitTailBytes {
		t.Fatalf("got %d bytes, err %v; want the full %d byte tail", len(got), err, exitTailBytes)
	}
}

// The Go client turns the EXITED status into the error Attach returns.
func TestAttachRawOnExitedSession(t *testing.T) {
	srv, _, c := rawTestServer(t)
	id, _ := c.NewSession("sh", []string{"-c", "printf 'rawtail\\n'; exit 5"}, "", nil, 80, 24)
	waitUntil(t, "the exit kept", func() bool { return keptCount(srv) == 1 })
	nc, err := c.AttachRaw(id)
	var ex *client.ExitedError
	if nc != nil || !errors.As(err, &ex) || ex.ExitCode != 5 || string(ex.Output) != "rawtail\r\n" {
		t.Fatalf("AttachRaw = %v, %v, %+v", nc, err, ex)
	}
}

// The tail owns its memory: changing the snapshot afterwards leaves it alone,
// so it cannot be a sub-slice that keeps the whole snapshot alive.
func TestExitTailIsIndependentOfSnapshot(t *testing.T) {
	snap := bytes.Repeat([]byte("x"), 2*exitTailBytes)
	tail := exitTail(snap)
	if len(tail) != exitTailBytes || cap(tail) != len(tail) {
		t.Fatalf("len %d cap %d", len(tail), cap(tail))
	}
	for i := range snap {
		snap[i] = 'y'
	}
	if tail[0] != 'x' || tail[len(tail)-1] != 'x' {
		t.Fatal("the tail shares memory with the snapshot")
	}
}

// inputEnded on a finished session's connection must not discard what is
// still being written: with a tiny socket buffer the writer is blocked on the
// tail when the client's half-close is noticed.
func TestRawInputEndedKeepsBlockedTailForFinishedSession(t *testing.T) {
	sc, cc := unixPair(t)
	_ = sc.(*net.UnixConn).SetWriteBuffer(2048)
	rc := newRawConn(sc)
	t.Cleanup(rc.shutdown)
	go rc.writeLoop()
	tail := bytes.Repeat([]byte("t"), exitTailBytes)
	rc.enqueue(tail)
	rc.finish()
	time.Sleep(100 * time.Millisecond) // the writer is now blocked mid-tail
	rc.inputEnded()
	got, err := readAllWithin(t, cc, 5*time.Second)
	if err != nil || !bytes.Equal(got, tail) {
		t.Fatalf("got %d bytes, err %v; want the whole %d byte tail", len(got), err, len(tail))
	}
}
