package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/pupptyeer/pkg/ptysession"
)

// scopeStopTimeout is how long systemd waits after the hangup, when it stops
// a scope itself, before it SIGKILLs what is left.
const scopeStopTimeout = 5 * time.Second

// scopeEndTimeout bounds ending scopes (SIGKILL, then stopping the emptied
// ones) in one go, however many there are: they run in parallel.
const scopeEndTimeout = 2 * time.Second

// noUnitForPID is the D-Bus error GetUnitNameByPID answers for a process the
// user manager does not manage.
const noUnitForPID = "org.freedesktop.systemd1.NoUnitForPID"

// errPlacerClosed is what connect answers once the placer is closed, so a
// late goroutine cannot reopen the bus connection Close just dropped.
var errPlacerClosed = errors.New("scope placer closed")

// scopePlacer files each session's child under a transient systemd scope of
// its own, so systemd-oomd picks a runaway session, not the daemon (the
// hierarchy is in scope_name.go).
//
// Placement is best-effort: without a systemd user manager the session stays
// in the daemon's cgroup.
type scopePlacer struct {
	mu            sync.Mutex
	conn          *sd.Conn
	closed        bool
	lateClosed    bool
	reported      bool
	everConnected bool
	// service is the .service unit the daemon itself runs in, "" when it
	// runs in none; found once, on the first connection.
	service       string
	serviceKnown  bool
	serviceWarned bool
	// lookupDone is non-nil while a look-up runs, and closed when it ends; a
	// placement that finds one waits for it, within its own budget.
	lookupDone chan struct{}
	// late counts the background finishes (finishLate) still running; close
	// waits for them, see waitLate.
	late sync.WaitGroup
	// unitOfPID answers which unit a process runs in; a field so tests can
	// make it fail.
	unitOfPID func(ctx context.Context, conn *sd.Conn, pid uint32) (string, error)

	// sliceLocks keep a namespace slice from being stopped while a scope is
	// being started in it: placement holds its slice's lock for reading, the
	// stop for writing. Guarded by mu; an entry lives while it has users.
	sliceLocks map[string]*sliceLock
}

type sliceLock struct {
	rw   sync.RWMutex
	refs int
}

// sliceLockFor returns the slice's lock, counted as in use until the returned
// release is called.
func (p *scopePlacer) sliceLockFor(slice string) (*sliceLock, func()) {
	p.mu.Lock()
	if p.sliceLocks == nil {
		p.sliceLocks = map[string]*sliceLock{}
	}
	l := p.sliceLocks[slice]
	if l == nil {
		l = &sliceLock{}
		p.sliceLocks[slice] = l
	}
	l.refs++
	p.mu.Unlock()
	return l, func() {
		p.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(p.sliceLocks, slice)
		}
		p.mu.Unlock()
	}
}

// newScopePlacer returns nil when there is no user bus to talk to (a
// container, a bare init), which is not worth a warning per session.
func newScopePlacer() *scopePlacer {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		dir := os.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			return nil
		}
		if _, err := os.Stat(dir + "/bus"); err != nil {
			return nil
		}
	}
	return &scopePlacer{unitOfPID: func(ctx context.Context, conn *sd.Conn, pid uint32) (string, error) {
		return conn.GetUnitNameByPID(ctx, pid)
	}}
}

// placementTry is one placement's memory of having looked up the daemon's
// unit, so a failing look-up is retried at most once per placement.
type placementTry struct{ tried bool }

type placementTryKey struct{}

func withPlacementTry(ctx context.Context) context.Context {
	return context.WithValue(ctx, placementTryKey{}, &placementTry{})
}

// markTried reports whether this is the placement's first look-up, and
// records it. A ctx outside a placement (retiring a scope) never retries.
func markTried(ctx context.Context) bool {
	t, _ := ctx.Value(placementTryKey{}).(*placementTry)
	if t == nil || t.tried {
		return false
	}
	t.tried = true
	return true
}

func (p *scopePlacer) connect(ctx context.Context) (*sd.Conn, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errPlacerClosed
	}
	if p.conn != nil {
		// A failed first look-up is retried on the cached connection too, once
		// per placement, or a daemon under a service would stay unbound until
		// the connection happens to drop.
		conn := p.conn
		retry := !p.serviceKnown && markTried(ctx)
		p.mu.Unlock()
		if retry {
			p.findService(ctx, conn)
		}
		return conn, nil
	}
	conn, err := sd.NewUserConnectionContext(ctx)
	if err != nil {
		p.mu.Unlock()
		return nil, err
	}
	p.conn = conn
	p.everConnected = true
	look := !p.serviceKnown
	p.mu.Unlock()
	if look {
		markTried(ctx)
		// Not under mu: the look-up can run to the end of ctx.
		p.findService(ctx, conn)
	}
	return conn, nil
}

// findService asks the user manager which unit the daemon runs in. Called
// without p.mu held. A look-up already running in another placement is waited
// for until ctx ends, so scopes started meanwhile are bound to the service too.
func (p *scopePlacer) findService(ctx context.Context, conn *sd.Conn) {
	p.mu.Lock()
	if p.serviceKnown {
		p.mu.Unlock()
		return
	}
	if running := p.lookupDone; running != nil {
		p.mu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
		}
		return
	}
	done := make(chan struct{})
	p.lookupDone = done
	p.mu.Unlock()

	var name string
	var err error
	finished := false
	// Deferred so that a look-up that panics still releases its waiters.
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.lookupDone = nil
		close(done)
		if finished {
			p.publishService(name, err)
		}
	}()
	name, err = p.unitOfPID(ctx, conn, uint32(os.Getpid()))
	finished = true
}

// publishService records a look-up's outcome. p.mu is held.
func (p *scopePlacer) publishService(name string, err error) {
	switch {
	case err == nil || dbusErrName(err, noUnitForPID):
		// NoUnitForPID is the normal answer of a daemon outside the user
		// manager (SSH, cron): it runs in no service.
		p.serviceKnown = true
		// The user manager only knows the daemon's unit when the daemon
		// runs in one of its services; a scope, or no unit at all, gives "".
		if strings.HasSuffix(name, ".service") {
			p.service = name
		}
	case !p.serviceWarned:
		// Not remembered as "none": a failed first call must not leave
		// the scopes unbound to the daemon's service for good.
		p.serviceWarned = true
		fmt.Fprintf(os.Stderr, "pupptyeer: cannot tell which systemd unit the daemon runs in (%v); scopes are not bound to it until a later placement finds out\n", err)
	}
}

func (p *scopePlacer) dropConn(conn *sd.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == conn {
		p.conn.Close()
		p.conn = nil
	}
}

func (p *scopePlacer) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.conn != nil {
		p.conn.Close()
		p.conn = nil
	}
}

func (p *scopePlacer) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func (p *scopePlacer) boundService() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.service
}

// transportErr reports whether err means the bus connection itself is dead,
// as opposed to the user manager answering a call with an error.
func transportErr(err error) bool {
	var de dbus.Error
	if errors.As(err, &de) {
		return false
	}
	return errors.Is(err, dbus.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}

func dbusErrName(err error, name string) bool {
	var de dbus.Error
	return errors.As(err, &de) && de.Name == name
}

// do runs fn on the cached connection. A cached connection can die between
// sessions, and the user manager only says so on the next call, so a
// transport error drops it and runs fn once more on a fresh one.
func (p *scopePlacer) do(ctx context.Context, fn func(*sd.Conn) error) error {
	for attempt := 0; ; attempt++ {
		conn, err := p.connect(ctx)
		if err != nil {
			return err
		}
		if err = fn(conn); err == nil || !transportErr(err) {
			return err
		}
		p.dropConn(conn)
		if attempt == 1 {
			return err
		}
	}
}

// place files pid under the session's scope and returns it, zero when
// placement did not happen. gone is closed once the child has exited,
// when a failure is expected and not worth a line.
//
// When the budget runs out after systemd has taken the start job, the scope
// may still come up with the child in it: place returns what it has and
// finishes in the background, handing the scope to late if it has none yet.
//
// A child that is already gone leaves its session's other processes (a job
// that outlived it) to be placed instead; with none, nothing is.
//
// A scope whose name is taken (a `nohup` job still running in the previous
// session of the same id) is not reused: the next free generation is.
func (p *scopePlacer) place(pid int, ns, id, command, cwd string, gone <-chan struct{}, late func(scopeRef)) scopeRef {
	// One budget for all the calls of this placement, so a wedged user
	// manager leaves the session unscoped before a client's call times out.
	// Made first: nothing before it may block.
	ctx, cancel := context.WithTimeout(context.Background(), placeBudget)
	defer cancel()
	ctx = withPlacementTry(ctx)
	pids := []int{pid}
	select {
	case <-gone:
		// A pid that has exited may already belong to someone else, so only
		// what is left in its session is placed.
		if pids = ptysession.OwnSessionMembers(pid); len(pids) == 0 {
			return scopeRef{}
		}
	default:
	}
	desc := fmt.Sprintf("pupptyeer session %s/%s: %s", ns, id, command)
	if cwd != "" {
		desc += " in " + cwd
	}

	unit, err := p.start(ctx, ns, id, desc, pids)
	if err != nil && strings.Contains(err.Error(), "No such process") {
		// The child exited while the scope was starting, and one pid that is
		// gone fails the whole call; place what is left of its session.
		if rest := ptysession.OwnSessionMembers(pid); len(rest) > 0 {
			unit, err = p.start(ctx, ns, id, desc, rest)
		}
	}
	if err == nil {
		ref := p.identify(ctx, unit, ns)
		if ref.unit != "" {
			p.sweep(ctx, unit, pid)
		}
		if ctx.Err() != nil {
			p.goLate(unit, nil, ns, pid, ref.unit != "", late)
		}
		return ref
	}

	var pend *pendingStart
	if errors.As(err, &pend) {
		fmt.Fprintf(os.Stderr, "pupptyeer: placing session %s/%s in a systemd scope ran out of time (%v); finishing in the background\n", ns, id, err)
		p.goLate(pend.unit, pend.done, ns, pid, false, late)
		return scopeRef{}
	}
	select {
	case <-gone:
		return scopeRef{}
	default:
	}
	if errors.Is(err, errPlacerClosed) || strings.Contains(err.Error(), "No such process") {
		return scopeRef{}
	}
	p.mu.Lock()
	quiet := p.reported && !p.everConnected
	p.reported = true
	p.mu.Unlock()
	// With no bus at all every session fails the same way, so say it
	// once. Under a user manager each failure is a session exposed to
	// the next oomd kill, and worth a line.
	if !quiet {
		fmt.Fprintf(os.Stderr, "pupptyeer: cannot place session %s/%s in a systemd scope (%v); it stays in the daemon's cgroup\n", ns, id, err)
	}
	return scopeRef{}
}

// goLate runs finishLate in the background, where waitLate waits for it. Not
// once waitLate has started or the placer is closed: a WaitGroup must not be
// added to while it is waited on, and the session of a refused finish is
// ended by its create handler. Reports whether the finish was taken.
func (p *scopePlacer) goLate(unit string, done <-chan string, ns string, pid int, haveRef bool, late func(scopeRef)) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.lateClosed {
		return false
	}
	p.late.Add(1)
	go func() {
		defer p.late.Done()
		p.finishLate(unit, done, ns, pid, haveRef, late)
	}()
	return true
}

// waitLate waits for the background finishes to end, each bounded by
// scopeCallTimeout plus its adopt path (at most scopeEndTimeout, or
// scopeCallTimeout when it releases), so that a scope that came up late is
// ended before close drops the connection. Later finishes are refused.
func (p *scopePlacer) waitLate() {
	p.mu.Lock()
	p.lateClosed = true
	p.mu.Unlock()
	p.late.Wait()
}

// finishLate completes a placement whose budget ran out: with a start job
// pending (done) it waits for the result, then identifies the scope and
// sweeps the child's session into it, within a fresh scopeCallTimeout.
// haveRef is set when place already returned the scope's ref, so only the
// sweep is left. A scope found is handed to late.
func (p *scopePlacer) finishLate(unit string, done <-chan string, ns string, pid int, haveRef bool, late func(scopeRef)) {
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	if done != nil {
		select {
		case result := <-done:
			if result != "done" {
				return
			}
		case <-ctx.Done():
			return
		}
	}
	if !haveRef {
		ref := p.identify(ctx, unit, ns)
		if ref.cg != "" && late != nil {
			late(ref)
		}
		if ref.unit == "" {
			return
		}
	}
	p.sweep(ctx, unit, pid)
}

// identify reads the started scope's InvocationID and cgroup. A scope that is
// already gone (its child exited and systemd collected it) or whose identity
// cannot be read is not tracked: with no way to tell it from a later scope of
// the same name, it is never killed or stopped by name.
func (p *scopePlacer) identify(ctx context.Context, unit, ns string) scopeRef {
	ref := scopeRef{unit: unit, ns: ns}
	err := p.do(ctx, func(conn *sd.Conn) error {
		prop, err := conn.GetUnitTypePropertyContext(ctx, unit, "Scope", "ControlGroup")
		if err != nil {
			return err
		}
		ref.cg, _ = prop.Value.Value().(string)
		ref.inv, err = invocationID(ctx, conn, unit)
		return err
	})
	if err != nil || ref.inv == "" || ref.cg == "" {
		// Untracked, but the processes are in the scope, so kills still need its cgroup.
		return scopeRef{cg: ref.cg}
	}
	return ref
}

// invocationID is the InvocationID of the unit currently under the name.
func invocationID(ctx context.Context, conn *sd.Conn, unit string) (string, error) {
	prop, err := conn.GetUnitPropertyContext(ctx, unit, "InvocationID")
	if err != nil {
		return "", err
	}
	b, _ := prop.Value.Value().([]byte)
	return string(b), nil
}

// ours reports whether the unit under ref's name is still the scope ref was
// taken from. A unit that is gone, or a different invocation, is not ours.
func ours(ctx context.Context, conn *sd.Conn, ref scopeRef) (bool, error) {
	inv, err := invocationID(ctx, conn, ref.unit)
	if err != nil {
		if isBusReply(err) {
			return false, nil
		}
		return false, err
	}
	return inv != "" && inv == ref.inv, nil
}

// start starts the first free generation of the session's scope with pids in
// it, within ctx, which also bounds the wait for a namespace slice being
// stopped.
func (p *scopePlacer) start(ctx context.Context, ns, id, desc string, pids []int) (string, error) {
	l, release := p.sliceLockFor(namespaceSlice(ns))
	defer release()
	for !l.rw.TryRLock() {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for slice cleanup: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	defer l.rw.RUnlock()
	var unit string
	var err error
	for gen := 1; gen <= maxScopeGeneration; gen++ {
		unit = sessionScope(ns, id, gen)
		err = p.do(ctx, func(conn *sd.Conn) error {
			return startScope(ctx, conn, unit, namespaceSlice(ns), desc, pids, p.boundService())
		})
		if !dbusErrName(err, "org.freedesktop.systemd1.UnitExists") {
			break
		}
	}
	return unit, err
}

func u32s(pids []int) []uint32 {
	out := make([]uint32, len(pids))
	for i, p := range pids {
		out[i] = uint32(p)
	}
	return out
}

// startScope starts the scope with pids in it. service, when set, is the unit
// the daemon runs in: BindsTo= stops the scope when that service stops or
// crashes (scopes sit outside the service's cgroup, so nothing else would),
// and Before= has systemd stop the scope only after the service, so the
// daemon's own hangup sequence runs first on a normal stop.
func startScope(ctx context.Context, conn *sd.Conn, unit, slice, desc string, pids []int, service string) error {
	props := []sd.Property{
		sd.PropDescription(desc),
		sd.PropSlice(slice),
		sd.PropPids(u32s(pids)...),
		// Forget the scope once its last process is gone, even if that
		// process died badly, so failed scopes do not pile up.
		{Name: "CollectMode", Value: dbus.MakeVariant("inactive-or-failed")},
		// systemd refuses to move processes into a unit that is not
		// delegated, and sweep needs to.
		{Name: "Delegate", Value: dbus.MakeVariant(true)},
		{Name: "KillSignal", Value: dbus.MakeVariant(int32(syscall.SIGHUP))},
		{Name: "TimeoutStopUSec", Value: dbus.MakeVariant(uint64(scopeStopTimeout / time.Microsecond))},
	}
	if service != "" {
		props = append(props,
			sd.Property{Name: "BindsTo", Value: dbus.MakeVariant([]string{service})},
			sd.Property{Name: "Before", Value: dbus.MakeVariant([]string{service})},
		)
	}
	done := make(chan string, 1)
	if _, err := conn.StartTransientUnitContext(ctx, unit, "fail", props, done); err != nil {
		return fmt.Errorf("start %s: %w", unit, err)
	}
	select {
	case result := <-done:
		if result != "done" {
			return fmt.Errorf("start %s: job %s", unit, result)
		}
		return nil
	case <-ctx.Done():
		// The job is queued: systemd may still bring the scope up.
		return &pendingStart{unit: unit, done: done, err: fmt.Errorf("start %s: %w", unit, ctx.Err())}
	}
}

// pendingStart is startScope's error when ctx ended with the start job queued
// and its result not yet in.
type pendingStart struct {
	unit string
	done <-chan string
	err  error
}

func (e *pendingStart) Error() string { return e.err.Error() }
func (e *pendingStart) Unwrap() error { return e.err }

// sweep moves the rest of the child's session into the scope. A process the
// child forked in the instant before placement is still in the daemon's
// cgroup, and PIDs= only moved the child itself.
func (p *scopePlacer) sweep(ctx context.Context, unit string, pid int) {
	var pids []uint32
	for _, m := range ptysession.OwnSessionMembers(pid) {
		if m != pid {
			pids = append(pids, uint32(m))
		}
	}
	if len(pids) == 0 {
		return
	}
	err := p.do(ctx, func(conn *sd.Conn) error {
		return conn.AttachProcessesToUnit(ctx, unit, "", pids)
	})
	if err == nil || len(pids) == 1 {
		return
	}
	// One that exited meanwhile fails the whole call; move the rest singly.
	for _, m := range pids {
		_ = p.do(ctx, func(conn *sd.Conn) error {
			return conn.AttachProcessesToUnit(ctx, unit, "", []uint32{m})
		})
	}
}

// end SIGKILLs everything left in each scope, then retires the ones that
// emptied (see release), all in parallel under scopeEndTimeout.
func (p *scopePlacer) end(refs ...scopeRef) {
	ctx, cancel := context.WithTimeout(context.Background(), scopeEndTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, ref := range refs {
		if ref.unit == "" {
			continue
		}
		wg.Add(1)
		go func(ref scopeRef) {
			defer wg.Done()
			_ = p.do(ctx, func(conn *sd.Conn) error {
				if mine, err := ours(ctx, conn, ref); !mine || err != nil {
					return err
				}
				return conn.KillUnitWithTarget(ctx, ref.unit, sd.All, int32(syscall.SIGKILL))
			})
			p.releaseCtx(ctx, ref, true)
		}(ref)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// release retires the scope of a session whose child has exited: stops it
// if nothing is left in it, then its namespace slice if that is empty too. A
// `nohup` job backgrounded in the session survives, as it does when a
// terminal window closes, and keeps both.
//
// Stopping the scope is needed at all because of a systemd race: a child that
// exits while its scope is still starting leaves an empty scope "active
// (running)" for good, since the cgroup was never seen populated and so never
// reports going empty.
func (p *scopePlacer) release(ref scopeRef) {
	if ref.unit == "" || p.isClosed() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), scopeCallTimeout)
	defer cancel()
	p.releaseCtx(ctx, ref, false)
}

// releaseCtx is release; with drain it first waits, until ctx is done, for the
// scope's processes to be gone, as after a SIGKILL.
func (p *scopePlacer) releaseCtx(ctx context.Context, ref scopeRef, drain bool) {
	// Without the unified cgroup hierarchy (v1, hybrid) there is no
	// cgroup.events to tell empty from busy, so nothing is cleaned up.
	if !unifiedCgroups() {
		return
	}
	// A scope that is gone has emptied and been collected; one that is
	// another invocation is a newer session's, left alone.
	mine := false
	err := p.do(ctx, func(conn *sd.Conn) (err error) {
		mine, err = ours(ctx, conn, ref)
		return err
	})
	if err != nil {
		return
	}
	if mine {
		for !cgroupEmpty(ref.cg) {
			if !drain || ctx.Err() != nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		_ = p.do(ctx, func(conn *sd.Conn) error {
			if mine, err := ours(ctx, conn, ref); !mine || err != nil {
				return err
			}
			_, err := conn.StopUnitContext(ctx, ref.unit, "fail", nil)
			return err
		})
	}
	// Only this scope's own namespace (see stopSliceIfEmpty).
	p.stopSliceIfEmpty(ctx, namespaceSlice(ref.ns))
}

// stopSliceIfEmpty stops a namespace slice with nothing running under it. One
// that is populated is never stopped: that would kill what nohup left. A
// slice is not collected when it empties, so this is what clears it. A
// session another daemon starts in the same namespace at the same instant can
// still be caught between the emptiness check and the stop.
func (p *scopePlacer) stopSliceIfEmpty(ctx context.Context, slice string) {
	l, release := p.sliceLockFor(slice)
	defer release()
	l.rw.Lock()
	defer l.rw.Unlock()
	var cg string
	err := p.do(ctx, func(conn *sd.Conn) error {
		prop, err := conn.GetUnitTypePropertyContext(ctx, slice, "Slice", "ControlGroup")
		if err != nil {
			return err
		}
		cg, _ = prop.Value.Value().(string)
		return nil
	})
	if err != nil || cg == "" || !cgroupEmpty(cg) {
		return
	}
	// Waits for the job to finish, still holding the slice's lock: a scope started in
	// the slice while its stop is only queued would collide with it.
	_ = p.do(ctx, func(conn *sd.Conn) error {
		done := make(chan string, 1)
		if _, err := conn.StopUnitContext(ctx, slice, "fail", done); err != nil {
			return err
		}
		select {
		case <-done:
		case <-ctx.Done():
		}
		return nil
	})
}

// isBusReply reports whether err is the user manager answering, as opposed to
// the connection failing.
func isBusReply(err error) bool {
	var de dbus.Error
	return errors.As(err, &de)
}

var (
	unifiedOnce sync.Once
	unified     bool
)

func unifiedCgroups() bool {
	unifiedOnce.Do(func() {
		_, err := os.Stat("/sys/fs/cgroup/cgroup.controllers")
		unified = err == nil
	})
	return unified
}

// cgroupEmpty reports whether the cgroup holds no process, or is gone.
func cgroupEmpty(cg string) bool {
	events, err := os.ReadFile("/sys/fs/cgroup" + cg + "/cgroup.events")
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return strings.Contains(string(events), "populated 0")
}
