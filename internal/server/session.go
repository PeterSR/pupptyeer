package server

import (
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/PeterSR/pupptyeer/internal/protocol"
	"github.com/PeterSR/pupptyeer/pkg/ptysession"
)

const (
	// ptyChunk caps a single output frame on the wire so bulk scrollback
	// replay interleaves fairly across sessions and stays well under the
	// decoder's line limit.
	ptyChunk = 32 * 1024
	// ringSize bounds per-session scrollback retained for attach replay.
	ringSize = 256 * 1024
)

type winsize struct{ cols, rows int }

// attachment is what an attached connection contributes: its size vote and
// whether it wants output frames.
type attachment struct {
	size   winsize
	output bool
}

// session is one supervised PTY plus the daemon's multi-client state. The PTY
// lifecycle, ring buffer, emulator, and rendered/raw capture live in the
// program-agnostic core (ptysession.Session); this type layers attach/detach,
// live broadcast, and tmux-style size arbitration on top.
//
// attachments and rawSubs are guarded by the core's lock: they are mutated
// only inside core.Locked and read only inside the onOutput hook (which the
// core invokes under the same lock). That reuses the core's serialisation so
// a client attaching to an actively-producing session never sees live bytes
// interleaved before its scrollback replay.
type session struct {
	id        string
	namespace string
	srv       *Server

	command string
	args    []string
	cwd     string
	created time.Time

	core *ptysession.Session
	// scope is the systemd scope the child was filed under, zero if none. It
	// can arrive after placement returned (see scopePlacer.place), so it is
	// read and written under scopeMu; scopeEnded is set once the session's
	// teardown has taken it.
	scopeMu    sync.Mutex
	scope      scopeRef
	scopeEnded bool

	attachments map[*conn]attachment
	rawSubs     map[*rawConn]struct{} // raw firehose subscribers (see raw.go)
	// closed is set under the core lock once onExit has taken its snapshot of
	// attachments; an attach that finds it set heard nothing and must not be
	// registered.
	closed bool

	// ready is closed once the session is set up and its caller has settled
	// whether it is registered. onExit waits on it: a program that exits at
	// once would otherwise run onExit before s.core is set, and deregister
	// before addSession, leaving a dead session listed for good.
	ready     chan struct{}
	readyOnce sync.Once

	// gone is closed once the session has left the registry and told its
	// attached connections, by onExit or, for a session whose read loop never
	// ends, by kill giving up on it.
	gone     chan struct{}
	goneOnce sync.Once
}

// markReady releases onExit; call it after addSession, or before killing a
// session that will never be registered.
func (s *session) markReady() { s.readyOnce.Do(func() { close(s.ready) }) }

func newSession(srv *Server, p protocol.Message) (*session, error) {
	id := p.RequestedID
	if id == "" {
		id = newID()
	}

	var env []string
	if len(p.Env) > 0 {
		env = make([]string, 0, len(p.Env))
		for k, v := range p.Env {
			env = append(env, k+"="+v)
		}
	}

	s := &session{
		id:          id,
		namespace:   nsOf(p.Namespace),
		srv:         srv,
		command:     p.Command,
		args:        p.Args,
		cwd:         p.Cwd,
		created:     time.Now(),
		attachments: make(map[*conn]attachment),
		rawSubs:     make(map[*rawConn]struct{}),
		ready:       make(chan struct{}),
		gone:        make(chan struct{}),
	}

	core, err := ptysession.Start(ptysession.Config{
		Command:  p.Command,
		Args:     p.Args,
		Cwd:      p.Cwd,
		Env:      env,
		Cols:     p.Cols,
		Rows:     p.Rows,
		Raw:      p.Raw,
		RingSize: ringSize,
		OnOutput: s.onOutput,
		OnExit:   s.onExit,
	})
	if err != nil {
		return nil, err
	}
	s.core = core
	if srv.placer != nil {
		s.adoptScope(srv.placer.place(core.Pid(), s.namespace, s.id, s.command, s.cwd, core.Done(), s.adoptScope))
	}
	return s, nil
}

// onOutput fans a freshly-read PTY chunk out to attached connections and raw
// subscribers. Invoked by the core under its lock, so reads of attachments and
// rawSubs are race-free against attach/detach (which mutate them under the same
// lock via core.Locked).
func (s *session) onOutput(chunk []byte) {
	// Encoded on first use: output-less attachments never need it.
	var data string
	for c, a := range s.attachments {
		if a.output {
			if data == "" {
				data = protocol.EncodeData(chunk)
			}
			c.send(protocol.Message{Type: protocol.TypeOutput, Namespace: s.namespace, Session: s.id, Data: data})
		}
	}
	for rc := range s.rawSubs {
		rc.enqueue(chunk) // raw firehose: unframed bytes, no base64/JSON
	}
}

// onExit emits exit/closed to attached conns and removes the session from the
// registry. Invoked once by the core after the child is reaped.
func (s *session) onExit(exitCode int) {
	<-s.ready
	// A kill or a daemon shutdown ended it, not the program: no exit to keep.
	keep := !s.core.Killed() && !s.srv.closing.Load()
	var tail []byte
	if keep {
		// The read loop has ended, so the ring holds every byte the program
		// wrote. Copied: a slice of the snapshot would pin the whole ring.
		s.core.Locked(func(lc ptysession.LockedSession) {
			tail = exitTail(lc.Snapshot())
		})
	}
	s.srv.finishSession(s, exitCode, keep, tail)
	s.notifyClosed(exitCode)
	// A killed session's scope was already ended by kill, and a shutdown's by
	// Close.
	if ref := s.endScope(); ref.unit != "" && !s.core.Killed() && !s.srv.closing.Load() {
		go s.srv.placer.release(ref)
	}
	s.goneOnce.Do(func() { close(s.gone) })
}

// notifyClosed tells the attached connections and raw subscribers the session
// is over. Both onExit and abandon run it, and whichever is second finds
// nobody left to tell: closed refuses any attach after the first.
func (s *session) notifyClosed(exitCode int) {
	var conns []*conn
	var raws []*rawConn
	s.core.Locked(func(lc ptysession.LockedSession) {
		s.closed = true
		conns = make([]*conn, 0, len(s.attachments))
		for c := range s.attachments {
			conns = append(conns, c)
		}
		s.attachments = make(map[*conn]attachment)
		raws = make([]*rawConn, 0, len(s.rawSubs))
		for rc := range s.rawSubs {
			raws = append(raws, rc)
		}
		s.rawSubs = make(map[*rawConn]struct{})
	})

	for _, c := range conns {
		// Attached to a newer session of the same id by now: it is not
		// this one's to be told about.
		if !c.attachedTo(s) {
			continue
		}
		if !s.core.Killed() {
			code := exitCode
			c.send(protocol.Message{Type: protocol.TypeExit, Namespace: s.namespace, Session: s.id, ExitCode: &code})
		}
		c.send(protocol.Message{Type: protocol.TypeSessionClosed, Namespace: s.namespace, Session: s.id})
		c.dropSession(s)
	}
	// Raw firehose has no framing to carry an exit code: EOF is the signal,
	// after the output still queued. Never blocks: it only signals the writer.
	for _, rc := range raws {
		rc.finish()
	}
}

// abandon deregisters a killed session whose read loop has not ended (see
// ShutdownKillWait). A real onExit that comes later finds nothing left to do.
func (s *session) abandon() {
	s.srv.finishSession(s, 0, false, nil)
	s.notifyClosed(0)
	s.goneOnce.Do(func() { close(s.gone) })
}

func (s *session) lastActive() time.Time { return s.core.LastActivity() }

func (s *session) info() protocol.SessionInfo {
	cols, rows := s.core.Size()
	attached := 0
	s.core.Locked(func(lc ptysession.LockedSession) { attached = len(s.attachments) })
	return protocol.SessionInfo{
		ID:           s.id,
		Namespace:    s.namespace,
		Command:      s.command,
		Args:         s.args,
		Cwd:          s.cwd,
		Cols:         cols,
		Rows:         rows,
		Created:      s.created.UTC().Format(time.RFC3339),
		LastActivity: s.core.LastActivity().UTC().Format(time.RFC3339),
		Attached:     attached,
		Alive:        s.core.Alive(),
		Raw:          s.core.Raw(),
		Pid:          s.core.Pid(),
	}
}

// attach adds c, answers the request with attached, applies the (possibly
// shrunk) effective size, then replays the ring as output frames terminated
// by scrollback_end, or just scrollback_end when output is false (the
// connection still votes on size and hears exit). All under the core lock so
// the replay is serialised against live output (see the session-type doc
// comment). It returns false, having sent nothing, when the session has
// already exited: its onExit has run, so c would never hear it end.
func (s *session) attach(c *conn, reqID, cols, rows int, output bool) bool {
	ok := false
	s.core.Locked(func(lc ptysession.LockedSession) {
		if s.closed {
			return
		}
		ok = true
		c.send(protocol.Message{Type: protocol.TypeAttached, ID: reqID, Namespace: s.namespace, Session: s.id})
		c.addSession(s)
		s.attachments[c] = attachment{winsize{cols, rows}, output}
		s.recomputeSizeLocked(lc)
		var snapshot []byte
		if output {
			snapshot = lc.Snapshot()
		}
		for i := 0; i < len(snapshot); i += ptyChunk {
			end := i + ptyChunk
			if end > len(snapshot) {
				end = len(snapshot)
			}
			c.send(protocol.Message{Type: protocol.TypeOutput, Namespace: s.namespace, Session: s.id, Data: protocol.EncodeData(snapshot[i:end])})
		}
		c.send(protocol.Message{Type: protocol.TypeScrollbackEnd, Namespace: s.namespace, Session: s.id})
	})
	return ok
}

func (s *session) detach(c *conn) {
	s.core.Locked(func(lc ptysession.LockedSession) {
		delete(s.attachments, c)
		s.recomputeSizeLocked(lc)
	})
	c.dropSession(s)
}

// attachRaw registers a raw firehose subscriber and replays the current
// scrollback to it as a single unframed chunk. A session that has exited but
// not yet left the registry gets the replay too, then EOF. Held under the core lock - the
// same serialisation guarantee attach() relies on. Raw subscribers do not vote
// on size and do not run the emulator.
func (s *session) attachRaw(rc *rawConn) {
	s.core.Locked(func(lc ptysession.LockedSession) {
		if snapshot := lc.Snapshot(); len(snapshot) > 0 {
			rc.enqueue(snapshot)
		}
		if s.closed {
			rc.finish()
			return
		}
		s.rawSubs[rc] = struct{}{}
	})
}

func (s *session) detachRaw(rc *rawConn) {
	s.core.Locked(func(lc ptysession.LockedSession) {
		delete(s.rawSubs, rc)
	})
}

func (s *session) resizeFrom(c *conn, cols, rows int) {
	s.core.Locked(func(lc ptysession.LockedSession) {
		if a, ok := s.attachments[c]; ok {
			a.size = winsize{cols, rows}
			s.attachments[c] = a
		}
		s.recomputeSizeLocked(lc)
	})
}

// recomputeSizeLocked sets the effective size to the smallest cols/rows across
// attached clients (tmux-style). If nobody is attached, the last size is
// retained. Caller runs inside core.Locked.
func (s *session) recomputeSizeLocked(lc ptysession.LockedSession) {
	cols, rows := 0, 0
	for _, a := range s.attachments {
		ws := a.size
		if ws.cols > 0 && (cols == 0 || ws.cols < cols) {
			cols = ws.cols
		}
		if ws.rows > 0 && (rows == 0 || ws.rows < rows) {
			rows = ws.rows
		}
	}
	if cols == 0 || rows == 0 {
		return // no attached client with a size; keep current
	}
	lc.Resize(cols, rows)
}

// adoptScope records the scope the child was filed under. One that arrives
// after the session's teardown took its scope has nobody left to end it, so it
// is retired here, the way teardown would have.
func (s *session) adoptScope(ref scopeRef) {
	s.scopeMu.Lock()
	if s.scopeEnded {
		s.scopeMu.Unlock()
		if ref.unit != "" && s.srv.placer != nil {
			if s.core.Killed() || s.srv.closing.Load() {
				s.srv.placer.end(ref)
			} else {
				s.srv.placer.release(ref)
			}
		}
		return
	}
	if s.scope.unit == "" {
		s.scope = ref
	}
	s.scopeMu.Unlock()
	s.core.SetCgroup(ref.cg)
}

// endScope returns the session's scope for its teardown and marks the scope as
// taken, so a late one is retired by adoptScope.
func (s *session) endScope() scopeRef {
	s.scopeMu.Lock()
	defer s.scopeMu.Unlock()
	s.scopeEnded = true
	return s.scope
}

func (s *session) write(b []byte) error { return s.core.Write(b) }

// kill ends the session the way the shutdown's last step does, and waits for
// it to leave the registry, at most ShutdownKillWait, after which the session
// is deregistered regardless.
func (s *session) kill() {
	s.core.ForceKill()
	if ref := s.endScope(); s.srv.placer != nil && ref.unit != "" {
		s.srv.placer.end(ref)
	}
	s.core.Release()
	select {
	case <-s.gone:
	case <-time.After(ShutdownKillWait):
		s.abandon()
	}
}

func newID() string { return uuid.NewString() }

// exitTail returns the last exitTailBytes of snap as a copy of its own: a
// sub-slice would pin the whole snapshot for as long as the exit is kept.
func exitTail(snap []byte) []byte {
	if len(snap) > exitTailBytes {
		snap = snap[len(snap)-exitTailBytes:]
	}
	return append([]byte(nil), snap...)
}
