// Package server runs the pupptyeer daemon: a unix-socket listener,
// a process-wide session registry, and per-connection NDJSON multiplexing.
// Sessions outlive any single connection - they end on child exit or an
// explicit kill, never on a client disconnect.
package server

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PeterSR/pupptyeer/internal/protocol"
	"github.com/PeterSR/pupptyeer/pkg/ptysession"
)

// outboundQueue bounds a connection's pending-write buffer. If a client
// can't keep up and the queue fills, the connection is dropped rather
// than blocking PTY readers or other clients (backpressure decision).
const outboundQueue = 256

// defaultNamespace is the namespace a session lands in when a message
// carries none. Session identity is (namespace, id): ids are unique within
// a namespace but may repeat across namespaces. A client that never sends a
// namespace operates entirely here, so the change is backward compatible.
const defaultNamespace = "default"

// nsOf normalises a (possibly empty) namespace from the wire to the value
// the registry keys on.
func nsOf(ns string) string {
	if ns == "" {
		return defaultNamespace
	}
	return ns
}

// sessKey is the registry key: a session is addressed by (namespace, id).
type sessKey struct {
	ns string
	id string
}

// Server accepts connections and routes their multiplexed messages to a
// shared session registry.
type Server struct {
	ln    net.Listener
	rawLn net.Listener // optional raw firehose listener (see raw.go); nil if not enabled

	mu       sync.Mutex
	conns    map[*conn]struct{}
	sessions map[sessKey]*session
	exited   map[sessKey]exitRecord

	// placer files sessions under systemd scopes; nil until EnableScopes.
	placer  *scopePlacer
	closing atomic.Bool
	// creating counts the new_session handlers past their closing check, so
	// Close can wait for the sessions they are about to register.
	creating sync.WaitGroup
	// snapshotted is set once Close has taken its list of sessions.
	snapshotted atomic.Bool
	// createHook, if set, runs in a create between spawning and registering.
	createHook func(*session)
}

const errShuttingDown = "daemon shutting down"

// ShutdownGrace is how long Close waits, after hanging every session up, for
// the programs to exit on their own before it SIGKILLs what is left. Well
// inside systemd's default stop timeout (90s). A var so tests can shorten it.
var ShutdownGrace = 5 * time.Second

// createWait bounds how long Close waits for a create already underway, which
// is the longest a create can take: its scope placement. A var so tests can
// shorten it.
var createWait = placeBudget

// ShutdownKillWait bounds how long Close waits on sessions after SIGKILL. A
// process outside the signalled groups that still holds the PTY slave keeps a
// session's read loop from ever ending, and the daemon exits regardless.
var ShutdownKillWait = 2 * time.Second

// MaxReplyLine is protocol.MaxLine as a var a test can lower.
var MaxReplyLine = protocol.MaxLine

// ExitedKeep is how long the exit code of a session whose program exited is
// kept for a later attach. Past it, or after a daemon restart, an attach
// finds the session not found: lost, not exited.
var ExitedKeep = time.Hour

// maxExited caps the kept exit codes; the oldest go first past it.
const maxExited = 1024

// exitTailBytes caps the output kept with an exit code: the last bytes of the
// session's scrollback. At most maxExited of them are held.
const exitTailBytes = 64 * 1024

type exitRecord struct {
	code int
	at   time.Time
	tail []byte
}

// New starts a Server listening on socketPath. The caller owns the
// socket file's permissions and removal.
func New(socketPath string) (*Server, error) {
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	return &Server{
		ln:       ln,
		conns:    make(map[*conn]struct{}),
		sessions: make(map[sessKey]*session),
		exited:   make(map[sessKey]exitRecord),
	}, nil
}

// EnableScopes files every session created from now on under its own
// transient systemd scope (Linux with a systemd user manager; a no-op
// elsewhere). See scope_name.go for the unit hierarchy.
func (s *Server) EnableScopes() {
	s.placer = newScopePlacer()
}

// pendingCreate registers a new_session handler with Close, or reports that
// the daemon is shutting down. The closing check and the registration are one
// step under mu, so Close cannot miss a create it did not refuse.
func (s *Server) pendingCreate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() {
		return false
	}
	s.creating.Add(1)
	return true
}

// Serve runs the accept loop until Close.
func (s *Server) Serve() error {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept: %w", err)
		}
		c := newConn(s, nc)
		s.mu.Lock()
		if s.closing.Load() {
			// Close has taken, or is about to take, its snapshot of the
			// connections; one registered now would escape it.
			s.mu.Unlock()
			_ = nc.Close()
			continue
		}
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		go func() {
			c.run()
			s.mu.Lock()
			delete(s.conns, c)
			s.mu.Unlock()
		}()
	}
}

// Close stops accepting, drops all connections, and ends every session the
// way closing its terminal window would: SIGHUP, then ShutdownGrace for the
// programs to exit their own way (an agent finishing its transcript, a shell
// writing its history), then SIGKILL for what is left.
//
// Connections go first, so no client hears an exit for a session the
// shutdown ended: to a client, a session the daemon no longer has is lost,
// which it can tell apart from one whose program exited.
//
// Worst case, in sequence: createWait for a create underway, ShutdownGrace,
// scopeEndTimeout for the scopes, ShutdownKillWait, then for a scope that is
// still coming up (scopeCallTimeout plus scopeEndTimeout).
func (s *Server) Close() error {
	s.mu.Lock()
	s.closing.Store(true)
	s.mu.Unlock()
	err := s.ln.Close()
	if s.rawLn != nil {
		_ = s.rawLn.Close() // stops serveRaw's accept loop
	}
	// A create underway registers its session before it is done, so the
	// snapshot below holds it.
	created := make(chan struct{})
	go func() { s.creating.Wait(); close(created) }()
	select {
	case <-created:
	case <-time.After(createWait):
	}
	s.mu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	sessions := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.snapshotted.Store(true)
	s.mu.Unlock()
	for _, c := range conns {
		c.shutdown()
	}
	for _, sess := range sessions {
		sess.core.Hangup()
	}
	waitAll(sessions, ShutdownGrace)
	cores := make([]*ptysession.Session, len(sessions))
	for i, sess := range sessions {
		cores[i] = sess.core
	}
	ptysession.ForceKillAll(cores...)
	if s.placer != nil {
		// What escaped the process groups and the session sweep, in cgroup
		// terms: systemd knows every process of the scope.
		s.placer.end(scopeRefs(sessions)...)
	}
	waitAll(sessions, ShutdownKillWait)
	for _, sess := range sessions {
		sess.core.Release()
	}
	if s.placer != nil {
		// A scope that comes up late is ended by its session's adopt path, which
		// needs the placer still open.
		s.placer.waitLate()
		s.placer.close()
	}
	return err
}

func scopeRefs(sessions []*session) []scopeRef {
	refs := make([]scopeRef, 0, len(sessions))
	for _, sess := range sessions {
		if ref := sess.endScope(); ref.unit != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

// waitAll waits until every session's child has been reaped, or d has passed.
func waitAll(sessions []*session, d time.Duration) {
	deadline := time.After(d)
	for _, sess := range sessions {
		select {
		case <-sess.core.Done():
		case <-deadline:
			return
		}
	}
}

// finishSession removes sess from the registry and, when keep is set, keeps
// its exit code and output tail for a later attach, in one step so that a new session
// reusing the id cannot slip between the two and have its fresh start undone.
// Does nothing if the registry no longer maps the id to sess.
func (s *Server) finishSession(sess *session, code int, keep bool, tail []byte) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sessKey{sess.namespace, sess.id}
	if s.sessions[key] != sess {
		return
	}
	delete(s.sessions, key)
	if !keep {
		return
	}
	s.pruneExitedLocked(now)
	var oldest sessKey
	var oldestAt time.Time
	for k, rec := range s.exited {
		if oldestAt.IsZero() || rec.at.Before(oldestAt) {
			oldest, oldestAt = k, rec.at
		}
	}
	if len(s.exited) >= maxExited {
		delete(s.exited, oldest)
	}
	s.exited[key] = exitRecord{code: code, at: now, tail: tail}
}

// pruneExitedLocked drops the kept exits past ExitedKeep, tails included.
func (s *Server) pruneExitedLocked(now time.Time) {
	for k, rec := range s.exited {
		if now.Sub(rec.at) > ExitedKeep {
			delete(s.exited, k)
		}
	}
}

// keptExit returns the kept exit of a session. It is not consumed: every
// client that attaches within ExitedKeep hears it. The tail is shared and
// read-only.
func (s *Server) keptExit(ns, id string) (exitRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExitedLocked(time.Now())
	rec, ok := s.exited[sessKey{nsOf(ns), id}]
	return rec, ok
}

// keptExitTail is keptExit for the raw plane, which wants only the output.
func (s *Server) keptExitTail(ns, id string) ([]byte, bool) {
	rec, ok := s.keptExit(ns, id)
	return rec.tail, ok
}

// addSession registers sess and returns the session now mapped to its id. If a
// live session already holds the id (a concurrent create with the same
// requested_id raced us), it is NOT overwritten and that existing session is
// returned instead; the caller must discard the loser it just spawned. A dead
// session under the same id is replaced (caller-supplied ids are reusable).
func (s *Server) addSession(sess *session) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sessKey{sess.namespace, sess.id}
	if cur, ok := s.sessions[key]; ok && cur.core.Alive() {
		return cur
	}
	s.sessions[key] = sess
	delete(s.exited, key) // a reused id starts afresh
	return sess
}

func (s *Server) getSession(ns, id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[sessKey{nsOf(ns), id}]
}

// listSessions returns metadata for sessions in namespace ns, or across every
// namespace when all is true (the explicit cross-cutting view).
func (s *Server) listSessions(ns string, all bool) []protocol.SessionInfo {
	ns = nsOf(ns)
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for key, sess := range s.sessions {
		if all || key.ns == ns {
			sessions = append(sessions, sess)
		}
	}
	s.mu.Unlock()
	out := make([]protocol.SessionInfo, 0, len(sessions))
	for _, sess := range sessions {
		out = append(out, sess.info())
	}
	return out
}

// gc kills every session idle (no PTY input or output) for at least
// maxIdleSeconds and returns metadata for the reaped ones, snapshotted
// just before each kill. maxIdleSeconds <= 0 reaps every session. Scoping
// matches list: namespace ns only, or every namespace when all is true, so
// an app cannot reap another namespace's idle sessions.
func (s *Server) gc(maxIdleSeconds int, ns string, all bool) []protocol.SessionInfo {
	if maxIdleSeconds < 0 {
		maxIdleSeconds = 0
	}
	ns = nsOf(ns)
	cutoff := time.Now().Add(-time.Duration(maxIdleSeconds) * time.Second)

	s.mu.Lock()
	victims := make([]*session, 0)
	for key, sess := range s.sessions {
		if !all && key.ns != ns {
			continue
		}
		// idle >= maxIdleSeconds ⇔ lastActive at or before the cutoff.
		if !sess.lastActive().After(cutoff) {
			victims = append(victims, sess)
		}
	}
	s.mu.Unlock()

	out := make([]protocol.SessionInfo, 0, len(victims))
	var wg sync.WaitGroup
	for _, sess := range victims {
		out = append(out, sess.info()) // snapshot before kill removes it from the registry
		wg.Add(1)
		go func(sess *session) {
			defer wg.Done()
			sess.kill()
		}(sess)
	}
	wg.Wait()
	return out
}

// conn owns one accepted connection: a reader goroutine, a writer
// goroutine draining a bounded outbound queue, and the set of sessions
// this connection is attached to (for cleanup on disconnect).
type conn struct {
	srv *Server
	nc  net.Conn

	out  chan []byte
	done chan struct{}
	once sync.Once

	mu sync.Mutex
	// attached holds the session object each (namespace, id) is attached to,
	// not just the key: a late notice for an ended session must not touch the
	// attachment to a newer one that reused its id.
	attached map[sessKey]*session
}

func newConn(srv *Server, nc net.Conn) *conn {
	return &conn{
		srv:      srv,
		nc:       nc,
		out:      make(chan []byte, outboundQueue),
		done:     make(chan struct{}),
		attached: make(map[sessKey]*session),
	}
}

func (c *conn) addSession(s *session) {
	c.mu.Lock()
	c.attached[sessKey{s.namespace, s.id}] = s
	c.mu.Unlock()
}

// dropSession forgets the attachment to s, unless the id has since been
// attached to a newer session.
func (c *conn) dropSession(s *session) {
	c.mu.Lock()
	key := sessKey{s.namespace, s.id}
	if c.attached[key] == s {
		delete(c.attached, key)
	}
	c.mu.Unlock()
}

func (c *conn) attachedTo(s *session) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attached[sessKey{s.namespace, s.id}] == s
}

// send enqueues a message for the writer. Non-blocking: if the queue is
// full (slow client) the connection is shut down instead of blocking.
func (c *conn) send(m protocol.Message) {
	b, err := protocol.Marshal(m)
	if err != nil {
		return
	}
	select {
	case c.out <- b:
	case <-c.done:
	default:
		// Queue full: drop this slow client. Done asynchronously because
		// send() may be called while a session holds its lock, and
		// shutdown() detaches (which takes that same lock).
		go c.shutdown()
	}
}

func (c *conn) run() {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c.writeLoop() }()
	go func() { defer wg.Done(); c.readLoop() }()
	wg.Wait()
}

func (c *conn) writeLoop() {
	for {
		select {
		case b, ok := <-c.out:
			if !ok {
				return
			}
			if _, err := c.nc.Write(b); err != nil {
				c.shutdown()
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *conn) readLoop() {
	dec := protocol.NewDecoder(c.nc)
	for {
		m, err := dec.Decode()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				fmt.Fprintf(os.Stderr, "pupptyeer: read error: %v\n", err)
			}
			c.shutdown()
			return
		}
		c.dispatch(m)
	}
}

func (c *conn) dispatch(m protocol.Message) {
	switch m.Type {
	case protocol.TypeNewSession:
		c.handleNewSession(m)
	case protocol.TypeListSessions:
		c.send(protocol.Message{Type: protocol.TypeSessions, ID: m.ID, Sessions: c.srv.listSessions(m.Namespace, m.All)})
	case protocol.TypeAttach:
		c.handleAttach(m)
	case protocol.TypeDetach:
		if s := c.srv.getSession(m.Namespace, m.Session); s != nil {
			s.detach(c)
		}
	case protocol.TypeWritePane:
		c.handleWrite(m)
	case protocol.TypeCapturePane:
		c.handleCapture(m)
	case protocol.TypeResize:
		if s := c.srv.getSession(m.Namespace, m.Session); s != nil {
			s.resizeFrom(c, m.Cols, m.Rows)
		}
	case protocol.TypeKill:
		c.handleKill(m)
	case protocol.TypeGC:
		c.send(protocol.Message{Type: protocol.TypeReaped, ID: m.ID, Sessions: c.srv.gc(m.MaxIdleSeconds, m.Namespace, m.All)})
	default:
		c.sendError(m.ID, m.Namespace, m.Session, "unknown type: "+m.Type)
	}
}

func (c *conn) handleNewSession(m protocol.Message) {
	ns := nsOf(m.Namespace)
	if !c.srv.pendingCreate() {
		c.sendError(m.ID, ns, "", errShuttingDown)
		return
	}
	defer c.srv.creating.Done()
	// Caller-supplied id: with GetOrCreate, an alive session already holding
	// the id is returned as-is (continuation); without it, a live clash errors.
	// The clash check is per-namespace: the same id may live in two namespaces.
	if m.RequestedID != "" {
		if existing := c.srv.getSession(ns, m.RequestedID); existing != nil && existing.core.Alive() {
			if !m.GetOrCreate {
				c.sendError(m.ID, ns, m.RequestedID, "session id already exists")
				return
			}
			c.send(protocol.Message{Type: protocol.TypeOK, ID: m.ID, Namespace: ns, Session: existing.id, Pid: existing.core.Pid()})
			return
		}
	}
	s, err := newSession(c.srv, m)
	if err != nil {
		c.sendError(m.ID, ns, "", err.Error())
		return
	}
	if c.srv.createHook != nil {
		c.srv.createHook(s)
	}
	winner := c.srv.addSession(s)
	s.markReady()
	if c.srv.closing.Load() {
		// Close hangs the session up with the rest if it registered before
		// Close took its list; otherwise (Close gave up waiting, or the
		// session lost the id race and was never registered) it is ours to end.
		if c.srv.snapshotted.Load() || winner != s {
			s.kill()
		}
		c.sendError(m.ID, ns, "", errShuttingDown)
		return
	}
	if winner != s {
		// A concurrent create with the same requested_id beat us to the
		// registry. Discard our just-spawned duplicate so we don't orphan a
		// live PTY, then honour the same get_or_create semantics as the top.
		s.kill()
		if !m.GetOrCreate {
			c.sendError(m.ID, ns, m.RequestedID, "session id already exists")
			return
		}
		s = winner
	}
	c.send(protocol.Message{Type: protocol.TypeOK, ID: m.ID, Namespace: s.namespace, Session: s.id, Pid: s.core.Pid()})
}

func (c *conn) handleAttach(m protocol.Message) {
	if s := c.srv.getSession(m.Namespace, m.Session); s != nil && s.attach(c, m.ID, m.Cols, m.Rows, m.Output == nil || *m.Output) {
		return
	}
	// Not registered, or exited between the lookup and the attach.
	if rec, ok := c.srv.keptExit(m.Namespace, m.Session); ok {
		// An error carrying the code, so a client that predates it fails
		// instead of waiting for an attached that never comes. The tail rides
		// along as data; an older client ignores it.
		code := rec.code
		c.send(protocol.Message{
			Type: protocol.TypeError, ID: m.ID, Namespace: nsOf(m.Namespace), Session: m.Session,
			Message: fmt.Sprintf("session exited with code %d", code), ExitCode: &code,
			Data: protocol.EncodeData(rec.tail),
		})
		return
	}
	c.sendError(m.ID, m.Namespace, m.Session, "session not found")
}

func (c *conn) handleWrite(m protocol.Message) {
	s := c.srv.getSession(m.Namespace, m.Session)
	if s == nil {
		c.sendError(m.ID, m.Namespace, m.Session, "session not found")
		return
	}
	var b []byte
	if m.Data != "" {
		dec, err := protocol.DecodeData(m.Data)
		if err != nil {
			c.sendError(m.ID, s.namespace, m.Session, "bad base64 data: "+err.Error())
			return
		}
		b = dec
	} else {
		b = []byte(m.Text)
	}
	if err := s.write(b); err != nil {
		c.sendError(m.ID, s.namespace, m.Session, "write failed: "+err.Error())
	}
}

func (c *conn) handleCapture(m protocol.Message) {
	s := c.srv.getSession(m.Namespace, m.Session)
	if s == nil {
		c.sendError(m.ID, m.Namespace, m.Session, "session not found")
		return
	}
	// Optionally wait for the screen to go quiet before snapshotting, then
	// snapshot under a bound so a wedged read loop can never hang the client
	// forever (with the emulator drained this always completes immediately).
	settle := time.Duration(m.SettleMs) * time.Millisecond
	timeout := time.Duration(m.TimeoutMs) * time.Millisecond
	if m.Format != "" && m.Format != "png" {
		c.sendError(m.ID, s.namespace, m.Session, "unknown capture format: "+m.Format)
		return
	}
	if m.Format == "png" && !m.Render {
		c.sendError(m.ID, s.namespace, m.Session, `capture format "png" requires render:true`)
		return
	}
	if m.Render {
		if s.core.Raw() {
			c.sendError(m.ID, s.namespace, m.Session, "rendered capture is unavailable on a raw session (created with raw:true); use capture without render for raw scrollback")
			return
		}
		if m.Format == "png" {
			img, err := s.core.CapturePNG(settle, timeout)
			if err != nil {
				c.sendError(m.ID, s.namespace, m.Session, err.Error())
				return
			}
			reply := protocol.Message{
				Type: protocol.TypeCapture, ID: m.ID, Namespace: s.namespace, Session: s.id,
				Format: "png", Data: protocol.EncodeData(img.Data), Cols: img.Cols, Rows: img.Rows,
			}
			// A longer line would make the client drop the whole connection.
			line, err := protocol.Marshal(reply)
			if err != nil {
				c.sendError(m.ID, s.namespace, s.id, err.Error())
				return
			}
			if len(line) > MaxReplyLine {
				c.sendError(m.ID, s.namespace, s.id, fmt.Sprintf("PNG capture too large for the wire (%d KiB encoded, at most %d KiB): the %dx%d screen has too many colours to compress; capture without format, or use a smaller terminal", (len(line)+1023)/1024, MaxReplyLine/1024, img.Cols, img.Rows))
				return
			}
			c.send(reply)
			return
		}
		scr, err := s.core.CaptureScreen(settle, timeout)
		if err != nil {
			c.sendError(m.ID, s.namespace, m.Session, err.Error())
			return
		}
		cur := protocol.Cursor{Row: scr.Cursor.Row, Col: scr.Cursor.Col, Visible: scr.Cursor.Visible}
		c.send(protocol.Message{
			Type: protocol.TypeCapture, ID: m.ID, Namespace: s.namespace, Session: s.id,
			Cols: scr.Cols, Rows: scr.Rows, Lines: scr.Lines, Cursor: &cur, AltScreen: scr.AltScreen,
		})
		return
	}
	data, err := s.core.CaptureRaw(settle, timeout)
	if err != nil {
		c.sendError(m.ID, s.namespace, m.Session, err.Error())
		return
	}
	c.send(protocol.Message{Type: protocol.TypeCapture, ID: m.ID, Namespace: s.namespace, Session: s.id, Data: protocol.EncodeData(data)})
}

func (c *conn) handleKill(m protocol.Message) {
	s := c.srv.getSession(m.Namespace, m.Session)
	if s == nil {
		c.sendError(m.ID, m.Namespace, m.Session, "session not found")
		return
	}
	s.kill()
	c.send(protocol.Message{Type: protocol.TypeOK, ID: m.ID, Namespace: s.namespace, Session: m.Session})
}

func (c *conn) sendError(id int, namespace, session, msg string) {
	c.send(protocol.Message{Type: protocol.TypeError, ID: id, Namespace: namespace, Session: session, Message: msg})
}

// shutdown closes the connection and detaches it from every session it
// was attached to. Sessions are NOT killed - they outlive the client.
func (c *conn) shutdown() {
	c.once.Do(func() {
		close(c.done)
		_ = c.nc.Close()
		c.mu.Lock()
		attached := make([]*session, 0, len(c.attached))
		for _, s := range c.attached {
			attached = append(attached, s)
		}
		c.mu.Unlock()
		for _, s := range attached {
			s.detach(c)
		}
		// NB: we deliberately do NOT close(c.out). send() may race with
		// shutdown from a session's read loop; closing would risk a
		// send-on-closed panic. writeLoop exits on c.done instead.
	})
}
