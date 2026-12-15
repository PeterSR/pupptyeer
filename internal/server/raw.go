package server

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

// RawSocketPath returns the raw firehose socket path for a given NDJSON socket
// path. The ".raw" suffix convention lives here so the daemon and any client
// helper derive the same location.
func RawSocketPath(ndjsonSocket string) string { return ndjsonSocket + ".raw" }

// The raw firehose is an OPTIONAL, out-of-band fast path that lives on a
// second unix socket (<sock>.raw). It is deliberately NOT part of the NDJSON
// wire protocol or the client parity matrix - the default socket and its code
// path are untouched. A raw connection is a transparent pipe to one session's
// PTY: zero framing, no base64, no JSON, no terminal emulation. It exists for
// throughput/latency-sensitive consumers who don't need rendered capture or
// multiplexing.
//
// Handshake (newline-delimited, then pure bytes):
//
//	client → "<session-id>\n"
//	server → "OK\n"             then: raw scrollback replay, then live PTY bytes
//	      or  "EXITED <code>\n" then: the kept output tail, then EOF (exited session)
//	      or  "ERR <message>\n" then: close
//
// After OK the stream is bidirectional and unframed: bytes the client writes go
// straight to the PTY as input; bytes the PTY produces stream straight back.
// EOF in either direction tears the pipe down. The session keeps running (a raw
// client disconnect is a detach, not a kill), exactly like an NDJSON attach.

// rawQueueBytes bounds a raw subscriber's queued, unwritten output in bytes.
// A raw client that falls further behind is dropped rather than stalling the
// PTY read loop or other subscribers - the same backpressure decision as the
// NDJSON path. Bytes, not chunks: a chunk count drops a reader that keeps up
// when the program writes bursts faster than one drain pass.
const rawQueueBytes = 8 << 20

// rawChunkOverhead is charged per queued chunk on top of its bytes, for the
// slice header and allocation each one costs, so a program writing a byte at
// a time cannot queue millions of chunks inside the budget.
const rawChunkOverhead = 64

func rawCost(b []byte) int { return len(b) + rawChunkOverhead }

// rawDrainTimeout bounds how long a finishing raw connection may spend
// delivering what was queued, and then waiting for the client to hang up. A
// var so tests can shorten it.
var rawDrainTimeout = time.Second

// rawConn is one connected raw firehose client subscribed to a session's
// output. Output chunks are enqueued (non-blocking) by the session read loop
// and drained to the socket by a writer goroutine.
type rawConn struct {
	nc   net.Conn
	mu   sync.Mutex // guards q and queued
	q    [][]byte
	wake chan struct{} // cap 1: the queue went non-empty
	// queued counts bytes in q plus the chunk being written, so the budget
	// covers everything not yet fully written.
	queued int
	done   chan struct{} // closed by shutdown: close now, discard what is queued
	fin    chan struct{} // closed by finish: write what is queued, then close
	eof    chan struct{} // closed when the input half has ended
	once   sync.Once
	finO   sync.Once
	eofO   sync.Once
	// drainFor is rawDrainTimeout as of the connection's start.
	drainFor time.Duration
}

func newRawConn(nc net.Conn) *rawConn {
	return &rawConn{
		nc: nc, wake: make(chan struct{}, 1),
		done: make(chan struct{}), fin: make(chan struct{}), eof: make(chan struct{}), drainFor: rawDrainTimeout,
	}
}

// enqueue queues a chunk for the writer. Non-blocking: output that would take
// the queued bytes past rawQueueBytes means the client is too slow, so it is
// dropped. The chunk is the read loop's immutable per-iteration copy, shared
// read-only across all subscribers (zero-copy). The drop is synchronous so the
// writer, which stops at once, can never write a later chunk after a dropped
// one and leave a hole in the stream.
func (rc *rawConn) enqueue(b []byte) {
	select {
	case <-rc.done:
		return
	default:
	}
	rc.mu.Lock()
	if rc.queued+rawCost(b) > rawQueueBytes {
		rc.mu.Unlock()
		rc.shutdown()
		return
	}
	rc.q = append(rc.q, b)
	rc.queued += rawCost(b)
	rc.mu.Unlock()
	select {
	case rc.wake <- struct{}{}:
	default:
	}
}

// next pops the oldest queued chunk. Its bytes stay counted until wrote.
func (rc *rawConn) next() ([]byte, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.q) == 0 {
		return nil, false
	}
	b := rc.q[0]
	rc.q[0] = nil
	rc.q = rc.q[1:]
	if len(rc.q) == 0 {
		rc.q = nil // let a burst's backing array go
	}
	return b, true
}

// wrote releases a written chunk's cost from the budget.
func (rc *rawConn) wrote(b []byte) {
	rc.mu.Lock()
	rc.queued -= rawCost(b)
	rc.mu.Unlock()
}

func (rc *rawConn) writeLoop() {
	for {
		select {
		case <-rc.done:
			return
		default:
		}
		if b, ok := rc.next(); ok {
			if _, err := rc.nc.Write(b); err != nil {
				rc.shutdown()
				return
			}
			rc.wrote(b)
			continue
		}
		select {
		case <-rc.wake:
		case <-rc.done:
			return
		case <-rc.fin:
			rc.drain()
			return
		}
	}
}

// drain writes what is still queued, then ends the stream with EOF and leaves
// the input reader to see the client's own EOF, so a client that pipelined
// input does not see its unread bytes turn the close into a reset. finish set
// a deadline on the socket, so a client that stopped reading cannot hold this
// open; the timer covers one that reads but never hangs up.
func (rc *rawConn) drain() {
	for {
		select {
		case <-rc.done:
			return
		default:
		}
		b, ok := rc.next()
		if !ok {
			break
		}
		if _, err := rc.nc.Write(b); err != nil {
			rc.shutdown()
			return
		}
		rc.wrote(b)
	}
	cw, ok := rc.nc.(interface{ CloseWrite() error })
	if !ok {
		rc.shutdown()
		return
	}
	_ = cw.CloseWrite()
	t := time.NewTimer(rc.drainFor)
	defer t.Stop()
	select {
	case <-rc.done:
	case <-rc.eof:
		rc.shutdown()
	case <-t.C:
		rc.shutdown()
	}
}

// inputEnded is called when the client's input half ends. A connection that
// is still delivering a finished session's output keeps going until it has;
// any other ends at once.
func (rc *rawConn) inputEnded() {
	rc.eofO.Do(func() { close(rc.eof) })
	select {
	case <-rc.fin:
	default:
		rc.shutdown()
	}
}

// finish ends the connection once what is queued has been written. It only
// signals the writer, so callers never block on a slow client, and it is safe
// beside shutdown and repeated calls. Nothing may be enqueued after it. The
// deadline bounds a write already blocked on a client that stopped reading.
func (rc *rawConn) finish() {
	rc.finO.Do(func() {
		_ = rc.nc.SetDeadline(time.Now().Add(rc.drainFor))
		close(rc.fin)
	})
}

// shutdown closes the socket (unblocking both the writer and the input reader)
// exactly once, discarding anything queued. Called on client EOF, on a
// slow-client drop and on a write error; a session ending uses finish.
func (rc *rawConn) shutdown() {
	rc.once.Do(func() {
		close(rc.done)
		_ = rc.nc.Close()
	})
}

// ListenRaw opens the raw firehose listener at path and serves it in the
// background until Close. Additive: the main NDJSON listener is unaffected.
func (s *Server) ListenRaw(path string) error {
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	s.rawLn = ln
	go s.serveRaw()
	return nil
}

func (s *Server) serveRaw() {
	for {
		nc, err := s.rawLn.Accept()
		if err != nil {
			return // listener closed on shutdown
		}
		go s.handleRawConn(nc)
	}
}

// handleRawConn runs one raw firehose connection: read the handshake line,
// validate the session, then become a transparent bidirectional pipe.
func (s *Server) handleRawConn(nc net.Conn) {
	// bufio.Reader so any bytes the client pipelined after the handshake
	// newline are preserved and fed to the PTY (no over-read loss).
	r := bufio.NewReaderSize(nc, ptyChunk)
	line, err := r.ReadString('\n')
	if err != nil {
		_ = nc.Close()
		return
	}
	// Handshake addresses a session by (namespace, id). The line is either a
	// bare "<id>" (the default namespace - backward compatible with socat/nc
	// users and pre-namespace clients) or "<namespace>\t<id>" to target
	// another namespace. Tab is the delimiter so ids stay opaque.
	ns := defaultNamespace
	sid := strings.TrimSpace(line)
	if tab := strings.IndexByte(sid, '\t'); tab >= 0 {
		ns = strings.TrimSpace(sid[:tab])
		sid = strings.TrimSpace(sid[tab+1:])
	}
	sess := s.getSession(ns, sid)
	var rec exitRecord
	if sess == nil {
		var kept bool
		if rec, kept = s.keptExit(ns, sid); !kept {
			_, _ = nc.Write([]byte("ERR session not found\n"))
			_ = nc.Close()
			return
		}
	}
	// Handshake bytes get a deadline like everything else the daemon writes.
	_ = nc.SetWriteDeadline(time.Now().Add(rawDrainTimeout))
	// A distinct status for an exited session: a client that requires "OK"
	// fails instead of treating the tail plus EOF as a live stream to redial.
	status := "OK\n"
	if sess == nil {
		status = fmt.Sprintf("EXITED %d\n", rec.code)
	}
	if _, err := nc.Write([]byte(status)); err != nil {
		_ = nc.Close()
		return
	}
	_ = nc.SetWriteDeadline(time.Time{})

	rc := newRawConn(nc)
	go rc.writeLoop()
	if sess == nil {
		// The program exited and left the registry: what a client that
		// connected just before the exit would have got, the tail, then EOF.
		if len(rec.tail) > 0 {
			rc.enqueue(rec.tail)
		}
		rc.finish()
	} else {
		sess.attachRaw(rc) // registers + replays scrollback under the session lock
	}

	// Input plane: raw socket bytes → PTY. Reading from r (not nc) preserves
	// anything buffered past the handshake.
	buf := make([]byte, ptyChunk)
	for {
		n, rerr := r.Read(buf)
		if n > 0 && sess != nil {
			_ = sess.write(buf[:n])
		}
		if rerr != nil {
			break
		}
	}
	if sess != nil {
		sess.detachRaw(rc)
	}
	rc.inputEnded()
}
