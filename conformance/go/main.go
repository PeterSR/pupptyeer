// Conformance runner (Go) - implements conformance/scenario.md.
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	client "github.com/PeterSR/pupptyeer/clients/go"
)

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "FAIL[go] "+format+"\n", a...)
	os.Exit(1)
}

func containsID(ss []client.SessionInfo, id string) bool {
	for _, s := range ss {
		if s.ID == id {
			return true
		}
	}
	return false
}

// waitOutput drains c.Events for session until the accumulated output
// contains marker, or the deadline elapses.
func waitOutput(c *client.Client, session, marker string, d time.Duration) bool {
	var acc bytes.Buffer
	deadline := time.After(d)
	for {
		select {
		case <-deadline:
			return false
		case m, ok := <-c.Events():
			if !ok {
				return false
			}
			if m.Session == session && m.Type == "output" {
				b, _ := client.OutputBytes(m)
				acc.Write(b)
				if bytes.Contains(acc.Bytes(), []byte(marker)) {
					return true
				}
			}
		}
	}
}

func main() {
	sock := os.Getenv("PUPPTYEER_SOCK")
	if sock == "" {
		fail("PUPPTYEER_SOCK not set")
	}
	marker := fmt.Sprintf("GO-%d", time.Now().UnixNano())

	c, err := client.Dial(sock)
	if err != nil {
		fail("dial: %v", err)
	}
	defer c.Close()

	id, err := c.NewSession("cat", nil, "", nil, 80, 24)
	if err != nil {
		fail("new_session: %v", err)
	}
	if id == "" {
		fail("empty session id")
	}
	if err := c.Attach(id, 80, 24); err != nil {
		fail("attach: %v", err)
	}
	if err := c.WritePane(id, []byte(marker+"\n")); err != nil {
		fail("write_pane: %v", err)
	}
	if !waitOutput(c, id, marker, 3*time.Second) {
		fail("marker not in live output")
	}
	cap, err := c.CapturePane(id)
	if err != nil {
		fail("capture_pane: %v", err)
	}
	if !bytes.Contains(cap, []byte(marker)) {
		fail("capture missing marker")
	}
	ss, err := c.ListSessions()
	if err != nil {
		fail("list_sessions: %v", err)
	}
	if !containsID(ss, id) {
		fail("session not listed")
	}
	if err := c.Detach(id); err != nil {
		fail("detach: %v", err)
	}

	b, err := client.Dial(sock)
	if err != nil {
		fail("dial(reattach): %v", err)
	}
	defer b.Close()
	if err := b.Attach(id, 80, 24); err != nil {
		fail("reattach: %v", err)
	}
	if !waitOutput(b, id, marker, 3*time.Second) {
		fail("scrollback replay missing marker")
	}
	if err := b.Kill(id); err != nil {
		fail("kill: %v", err)
	}
	gone := false
	for i := 0; i < 100; i++ {
		ss, _ := c.ListSessions()
		if !containsID(ss, id) {
			gone = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gone {
		fail("session still listed after kill")
	}

	// rendered capture + settle: a cursor-positioned layout that naive ANSI
	// stripping would collapse to "AB".
	id3, err := c.NewSession("sh", []string{"-c", "printf 'A\\033[1;10HB'; sleep 2"}, "", nil, 80, 24)
	if err != nil {
		fail("new_session(render): %v", err)
	}
	scr, err := c.CaptureScreen(id3, client.WithSettle(200), client.WithTimeout(2000))
	if err != nil {
		fail("capture_screen: %v", err)
	}
	if scr.Cols != 80 || scr.Rows != 24 {
		fail("render dims %dx%d", scr.Cols, scr.Rows)
	}
	if len(scr.Lines) != 24 {
		fail("render line count %d", len(scr.Lines))
	}
	if len(scr.Lines) == 0 || len(scr.Lines[0]) < 10 || scr.Lines[0][:10] != "A        B" {
		got := ""
		if len(scr.Lines) > 0 {
			got = scr.Lines[0]
		}
		fail("render line0 not cursor-positioned: %q", got)
	}
	if err := c.Kill(id3); err != nil {
		fail("kill(render): %v", err)
	}

	// gc: a fresh session reaped by gc(0) (reap all idle sessions).
	id2, err := c.NewSession("cat", nil, "", nil, 80, 24)
	if err != nil {
		fail("new_session(gc): %v", err)
	}
	reaped, err := c.GC(0)
	if err != nil {
		fail("gc: %v", err)
	}
	if !containsID(reaped, id2) {
		fail("gc did not report reaping the session")
	}
	gone = false
	for i := 0; i < 100; i++ {
		ss, _ := c.ListSessions()
		if !containsID(ss, id2) {
			gone = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gone {
		fail("session still listed after gc")
	}

	// raw session: no terminal emulator; raw=true is reflected in SessionInfo.
	idr, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithRaw())
	if err != nil {
		fail("new_session(raw): %v", err)
	}
	if idr == "" {
		fail("empty raw session id")
	}
	ssr, err := c.ListSessions()
	if err != nil {
		fail("list_sessions(raw): %v", err)
	}
	var rawSeen, rawFlagged bool
	for _, s := range ssr {
		if s.ID == idr {
			rawSeen = true
			rawFlagged = s.Raw
		}
	}
	if !rawSeen {
		fail("raw session not listed")
	}
	if !rawFlagged {
		fail("raw session not flagged raw in list_sessions")
	}
	if err := c.Kill(idr); err != nil {
		fail("kill(raw): %v", err)
	}

	// caller-supplied id: requested_id becomes the session id; a second create
	// with get_or_create continues it; a clash without get_or_create errors.
	wantID := "conf-" + marker
	id5, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(wantID))
	if err != nil {
		fail("new_session(requested_id): %v", err)
	}
	if id5 != wantID {
		fail("requested_id not honoured: got %q want %q", id5, wantID)
	}
	again, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(wantID), client.WithGetOrCreate())
	if err != nil {
		fail("new_session(get_or_create): %v", err)
	}
	if again != wantID {
		fail("get_or_create did not continue: got %q want %q", again, wantID)
	}
	if _, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(wantID)); err == nil {
		fail("clash without get_or_create did not error")
	}
	if err := c.Kill(id5); err != nil {
		fail("kill(requested_id): %v", err)
	}

	// namespaces: identity is (namespace, id). The same id in two namespaces is
	// not a collision; ops in one namespace cannot see or touch another's.
	nsA := "nsA-" + marker
	nsB := "nsB-" + marker
	dup := "dup-" + marker
	gotA, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(dup), client.InNamespace(nsA))
	if err != nil {
		fail("new_session(nsA): %v", err)
	}
	if gotA != dup {
		fail("nsA id = %q want %q", gotA, dup)
	}
	gotB, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(dup), client.InNamespace(nsB))
	if err != nil {
		fail("new_session(nsB) (same id different namespace must not collide): %v", err)
	}
	if gotB != dup {
		fail("nsB id = %q want %q", gotB, dup)
	}
	// scoped list: each namespace sees its own session and reports the namespace.
	assertScoped := func(ns string) {
		ss, err := c.ListSessions(ns)
		if err != nil {
			fail("list_sessions(%s): %v", ns, err)
		}
		if !containsID(ss, dup) {
			fail("namespace %s list missing %s", ns, dup)
		}
		for _, s := range ss {
			if s.Namespace != ns {
				fail("list_sessions(%s) returned a session in namespace %q", ns, s.Namespace)
			}
		}
	}
	assertScoped(nsA)
	assertScoped(nsB)
	// isolation: killing dup in nsA leaves nsB's dup alive.
	if err := c.Kill(dup, nsA); err != nil {
		fail("kill(nsA): %v", err)
	}
	gone = false
	for i := 0; i < 100; i++ {
		ss, _ := c.ListSessions(nsA)
		if !containsID(ss, dup) {
			gone = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gone {
		fail("dup still in nsA after kill")
	}
	if ss, _ := c.ListSessions(nsB); !containsID(ss, dup) {
		fail("killing dup in nsA also removed it from nsB (namespace isolation broken)")
	}
	// omitted namespace lands in default.
	defID := "def-" + marker
	if _, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithSessionID(defID)); err != nil {
		fail("new_session(default): %v", err)
	}
	if ss, _ := c.ListSessions(); !containsID(ss, defID) {
		fail("default session not in default list")
	}
	if ss, _ := c.ListSessions(nsB); containsID(ss, defID) {
		fail("default session leaked into nsB list")
	}
	if err := c.Kill(dup, nsB); err != nil {
		fail("kill(nsB): %v", err)
	}
	if err := c.Kill(defID); err != nil {
		fail("kill(default): %v", err)
	}

	// exited vs lost: an exited program's code is kept for a later attach; a
	// killed session is simply not found.
	exID := "exit-" + marker
	if _, err := c.NewSession("sh", []string{"-c", "echo exitout-" + marker + "; exit 7"}, "", nil, 80, 24, client.WithSessionID(exID)); err != nil {
		fail("new_session(exit 7): %v", err)
	}
	exDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(exDeadline) {
		ss, _ := c.ListSessions()
		if !containsID(ss, exID) {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	var ex *client.ExitedError
	if err := c.Attach(exID, 0, 0); !errors.As(err, &ex) || ex.ExitCode != 7 {
		fail("attach to an exited session = %v, want ExitedError with code 7", err)
	}
	if want := "exitout-" + marker + "\r\n"; string(ex.Output) != want {
		fail("exited session output %q, want %q", ex.Output, want)
	}
	if err := c.Attach(id, 0, 0); err == nil || errors.As(err, &ex) || !strings.Contains(err.Error(), "not found") {
		fail("attach to a killed session = %v, want session not found", err)
	}

	// PNG capture: a red-background cell renders to a real image, wider than tall at 80x24.
	idPNG, err := c.NewSession("sh", []string{"-c", "printf '\\033[41mX\\033[0m'; sleep 2"}, "", nil, 80, 24)
	if err != nil {
		fail("new_session(png): %v", err)
	}
	pngData, err := c.CaptureScreenPNG(idPNG, client.WithSettle(200), client.WithTimeout(2000))
	if err != nil {
		fail("CaptureScreenPNG: %v", err)
	}
	if len(pngData) < 24 || !bytes.HasPrefix(pngData, []byte("\x89PNG\r\n\x1a\n")) {
		fail("PNG capture does not start with the PNG signature")
	}
	pngW := binary.BigEndian.Uint32(pngData[16:20])
	pngH := binary.BigEndian.Uint32(pngData[20:24])
	if pngW == 0 || pngH == 0 || pngW <= pngH {
		fail("PNG size %dx%d, want width > height > 0", pngW, pngH)
	}
	if err := c.Kill(idPNG); err != nil {
		fail("kill(png): %v", err)
	}

	// A daemon that predates PNG capture ignores `format` and answers a plain rendered screen:
	// the client must refuse it, not return an empty image.
	oldDir, err := os.MkdirTemp("", "pupptyeer-old-")
	if err != nil {
		fail("tempdir: %v", err)
	}
	defer os.RemoveAll(oldDir)
	oldPath := filepath.Join(oldDir, "old.sock")
	oldLn, err := net.Listen("unix", oldPath)
	if err != nil {
		fail("listen: %v", err)
	}
	defer oldLn.Close()
	go func() {
		nc, err := oldLn.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		r := bufio.NewReader(nc)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			var req map[string]any
			if json.Unmarshal(line, &req) != nil {
				return
			}
			reply, _ := json.Marshal(map[string]any{"type": "capture", "id": req["id"], "cols": 2, "rows": 1, "lines": []string{"hi"}})
			_, _ = nc.Write(append(reply, '\n'))
		}
	}()
	old, err := client.Dial(oldPath)
	if err != nil {
		fail("dial old daemon: %v", err)
	}
	if _, err := old.CaptureScreenPNG("s"); err == nil || !strings.Contains(err.Error(), "does not support PNG capture") {
		fail("PNG capture from a daemon without PNG support = %v, want a does-not-support error", err)
	}
	old.Close()

	// child pid
	refP, err := c.CreateSession("cat", nil, "", nil, 80, 24)
	if err != nil {
		fail("CreateSession: %v", err)
	}
	if refP.Pid <= 0 {
		fail("create pid = %d, want > 0", refP.Pid)
	}
	ssP, _ := c.ListSessions()
	listedPid := 0
	for _, s := range ssP {
		if s.ID == refP.ID {
			listedPid = s.Pid
		}
	}
	if listedPid != refP.Pid {
		fail("listed pid %d, create pid %d", listedPid, refP.Pid)
	}
	again2, err := c.CreateSession("cat", nil, "", nil, 80, 24, client.WithSessionID(refP.ID), client.WithGetOrCreate())
	if err != nil || again2.ID != refP.ID || again2.Pid != refP.Pid {
		fail("get_or_create pid = %+v (%v), want %+v", again2, err, refP)
	}
	if err := c.Kill(refP.ID); err != nil {
		fail("kill(pid): %v", err)
	}

	// attach without output
	idq, err := c.NewSession("cat", nil, "", nil, 80, 24)
	if err != nil {
		fail("new_session(idq): %v", err)
	}
	w, err := client.Dial(sock)
	if err != nil {
		fail("dial(w): %v", err)
	}
	defer w.Close()
	if err := w.Attach(idq, 80, 24); err != nil {
		fail("attach(w): %v", err)
	}
	if err := w.WritePane(idq, []byte(marker+"-1\n")); err != nil {
		fail("write(w): %v", err)
	}
	if !waitOutput(w, idq, marker+"-1", 3*time.Second) {
		fail("w did not hear the first marker")
	}
	v, err := client.Dial(sock)
	if err != nil {
		fail("dial(v): %v", err)
	}
	defer v.Close()
	var vmu sync.Mutex
	vTypes := map[string]int{}
	vExit := -1
	go func() {
		for m := range v.Events() {
			vmu.Lock()
			vTypes[m.Type]++
			if m.Type == "exit" && m.ExitCode != nil {
				vExit = *m.ExitCode
			}
			vmu.Unlock()
		}
	}()
	vSaw := func(typ string) int {
		vmu.Lock()
		defer vmu.Unlock()
		return vTypes[typ]
	}
	waitV := func(typ string, d time.Duration) bool {
		end := time.Now().Add(d)
		for time.Now().Before(end) {
			if vSaw(typ) > 0 {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}
	if err := v.AttachWith(idq, 40, 10, client.WithoutOutput()); err != nil {
		fail("attach(v, no output): %v", err)
	}
	if !waitV("scrollback_end", 3*time.Second) {
		fail("v got no scrollback_end")
	}
	if err := w.WritePane(idq, []byte(marker+"-2\n")); err != nil {
		fail("write(w 2): %v", err)
	}
	if !waitOutput(w, idq, marker+"-2", 3*time.Second) {
		fail("w did not hear the second marker")
	}
	time.Sleep(300 * time.Millisecond)
	if n := vSaw("output"); n != 0 {
		fail("output-less attach received %d output frames", n)
	}
	ssQ, _ := c.ListSessions()
	foundQ := false
	for _, s := range ssQ {
		if s.ID == idq {
			foundQ = true
			if s.Attached != 2 {
				fail("attached = %d, want 2", s.Attached)
			}
		}
	}
	if !foundQ {
		fail("session %s missing from the listing", idq)
	}
	if scr, err := c.CaptureScreen(idq, client.WithSettle(200), client.WithTimeout(2000)); err != nil || scr.Cols != 40 || scr.Rows != 10 {
		fail("capture after output-less attach = %+v (%v), want 40x10", scr, err)
	}
	if err := v.Resize(idq, 30, 8); err != nil {
		fail("resize(v): %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if scr, err := c.CaptureScreen(idq, client.WithSettle(200), client.WithTimeout(2000)); err != nil || scr.Cols != 30 || scr.Rows != 8 {
		fail("capture after output-less resize = %+v (%v), want 30x8", scr, err)
	}
	ide, err := c.NewSession("sh", []string{"-c", "sleep 1; exit 3"}, "", nil, 80, 24)
	if err != nil {
		fail("new_session(ide): %v", err)
	}
	if err := v.AttachWith(ide, 0, 0, client.WithoutOutput()); err != nil {
		fail("attach(v, ide): %v", err)
	}
	if !waitV("session_closed", 5*time.Second) {
		fail("output-less attach did not hear session_closed")
	}
	vmu.Lock()
	gotExit := vExit
	vmu.Unlock()
	if gotExit != 3 {
		fail("output-less attach heard exit %d, want 3", gotExit)
	}
	if err := c.Kill(idq); err != nil {
		fail("kill(idq): %v", err)
	}

	fmt.Println("OK go")
}
