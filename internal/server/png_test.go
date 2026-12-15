package server_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	client "github.com/PeterSR/pupptyeer/clients/go"
	"github.com/PeterSR/pupptyeer/internal/protocol"
	"github.com/PeterSR/pupptyeer/internal/server"
	"github.com/PeterSR/pupptyeer/pkg/ptysession"
)

func TestPNGCaptureRoundTrip(t *testing.T) {
	sock := startServer(t)
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	id, err := c.NewSession("sh", []string{"-c", "printf '\\033[41mX\\033[0m'; sleep 5"}, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new_session: %v", err)
	}
	defer func() { _ = c.Kill(id) }()

	data, err := c.CaptureScreenPNG(id, client.WithSettle(200), client.WithTimeout(3000))
	if err != nil {
		t.Fatalf("CaptureScreenPNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	cw, ch, err := ptysession.PNGCellSize()
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 80*cw || b.Dy() != 24*ch {
		t.Errorf("image is %dx%d, want %dx%d", b.Dx(), b.Dy(), 80*cw, 24*ch)
	}
	if r, g, b, _ := img.At(0, 0).RGBA(); r>>8 != 0xcd || g != 0 || b != 0 {
		t.Errorf("red-background cell pixel = %x,%x,%x", r>>8, g>>8, b>>8)
	}

	rawID, err := c.NewSession("cat", nil, "", nil, 80, 24, client.WithRaw())
	if err != nil {
		t.Fatalf("new_session(raw): %v", err)
	}
	defer func() { _ = c.Kill(rawID) }()
	if _, err := c.CaptureScreenPNG(rawID); err == nil {
		t.Error("PNG capture of a raw session succeeded, want error")
	}
}

// The Go client cannot send a bad format, so speak the wire directly.
func TestCaptureFormatErrors(t *testing.T) {
	sock := startServer(t)
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	id, err := c.NewSession("cat", nil, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new_session: %v", err)
	}
	defer func() { _ = c.Kill(id) }()

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	for i, tc := range []struct {
		line, want string
	}{
		{`{"type":"capture_pane","id":1,"session":"` + id + `","render":true,"format":"jpeg"}`, "unknown capture format"},
		{`{"type":"capture_pane","id":2,"session":"` + id + `","format":"png"}`, "requires render"},
	} {
		if _, err := conn.Write([]byte(tc.line + "\n")); err != nil {
			t.Fatal(err)
		}
		reply, err := r.ReadBytes('\n')
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		var m protocol.Message
		if err := json.Unmarshal(reply, &m); err != nil {
			t.Fatal(err)
		}
		if m.Type != protocol.TypeError || !strings.Contains(m.Message, tc.want) {
			t.Errorf("case %d: reply %s, want error containing %q", i, reply, tc.want)
		}
	}
}

// An older daemon ignores format and answers a rendered screen; the client
// must say so instead of returning an empty image.
func TestCaptureScreenPNGAgainstADaemonWithoutPNG(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "old.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		nc, err := ln.Accept()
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
			var m protocol.Message
			if json.Unmarshal(line, &m) != nil {
				return
			}
			reply, _ := json.Marshal(protocol.Message{
				Type: protocol.TypeCapture, ID: m.ID, Session: m.Session,
				Cols: 2, Rows: 1, Lines: []string{"hi"},
			})
			_, _ = nc.Write(append(reply, '\n'))
		}
	}()

	c, err := client.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	data, err := c.CaptureScreenPNG("s")
	if err == nil || !strings.Contains(err.Error(), "does not support PNG capture") {
		t.Fatalf("CaptureScreenPNG = %d bytes, %v; want a does-not-support error", len(data), err)
	}
}

// colourfulScreen is a shell command that paints cols*rows cells with random
// 256-colour backgrounds and foregrounds, with a random letter in each when
// text is set.
func colourfulScreen(t *testing.T, cols, rows int, text bool) string {
	t.Helper()
	rng := rand.New(rand.NewSource(1))
	var b strings.Builder
	for y := 0; y < rows; y++ {
		for x := 0; x < cols; x++ {
			ch := byte(' ')
			if text {
				ch = byte('a' + rng.Intn(26))
			}
			fmt.Fprintf(&b, "\x1b[48;5;%d;38;5;%dm%c", rng.Intn(256), rng.Intn(256), ch)
		}
		if y < rows-1 {
			b.WriteString("\x1b[0m\r\n")
		}
	}
	path := filepath.Join(t.TempDir(), "screen")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return "cat " + path + "; sleep 30"
}

// A reply that would not fit the decoder's line limit is refused with an
// error, and the connection, which the client would drop on a long line,
// stays usable; a screen that compresses well still comes back.
func TestPNGCaptureTooLargeForTheWire(t *testing.T) {
	// A small limit and screen keep the noise image quick to draw and compress.
	old := server.MaxReplyLine
	server.MaxReplyLine = 20 * 1024
	t.Cleanup(func() { server.MaxReplyLine = old })
	sock := startServer(t)
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	busy, err := c.NewSession("sh", []string{"-c", colourfulScreen(t, 40, 12, true)}, "", nil, 40, 12)
	if err != nil {
		t.Fatalf("new_session: %v", err)
	}
	defer func() { _ = c.Kill(busy) }()
	_, err = c.CaptureScreenPNG(busy, client.WithSettle(200), client.WithTimeout(10000))
	if err == nil || !strings.Contains(err.Error(), "too large for the wire") {
		t.Fatalf("CaptureScreenPNG of a 40x12 screen of noise = %v, want a too-large-for-the-wire error", err)
	}
	ss, err := c.ListSessions()
	if err != nil || len(ss) != 1 {
		t.Fatalf("list after the refused capture = %v, %v; the connection should be usable", ss, err)
	}

	flat, err := c.NewSession("sh", []string{"-c", colourfulScreen(t, 40, 12, false)}, "", nil, 40, 12)
	if err != nil {
		t.Fatalf("new_session: %v", err)
	}
	defer func() { _ = c.Kill(flat) }()
	data, err := c.CaptureScreenPNG(flat, client.WithSettle(200), client.WithTimeout(10000))
	if err != nil {
		t.Fatalf("CaptureScreenPNG of 40x12 background cells: %v", err)
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

// A reply line (newline included) of exactly MaxReplyLine bytes is sent and
// the client reads it; one byte over is refused and the connection survives.
func TestPNGCaptureReplyLineBoundary(t *testing.T) {
	old := server.MaxReplyLine
	t.Cleanup(func() { server.MaxReplyLine = old })
	sock := startServer(t)
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	id, err := c.NewSession("sh", []string{"-c", colourfulScreen(t, 40, 12, false)}, "", nil, 40, 12)
	if err != nil {
		t.Fatalf("new_session: %v", err)
	}
	defer func() { _ = c.Kill(id) }()

	// The raw capture uses id 1 and the client's is its second call, id 2:
	// both one digit, so the lines are the same length.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	req := `{"type":"capture_pane","id":1,"session":"` + id + `","render":true,"format":"png","settle_ms":200,"timeout_ms":10000}` + "\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("probe capture: %v", err)
	}
	limit := len(line)

	server.MaxReplyLine = limit
	if _, err := c.CaptureScreenPNG(id, client.WithSettle(200), client.WithTimeout(10000)); err != nil {
		t.Fatalf("capture whose line is exactly the limit (%d bytes with its newline): %v", limit, err)
	}

	server.MaxReplyLine = limit - 1
	_, err = c.CaptureScreenPNG(id, client.WithSettle(200), client.WithTimeout(10000))
	if err == nil || !strings.Contains(err.Error(), "too large for the wire") {
		t.Fatalf("capture one byte over the limit = %v, want a too-large-for-the-wire error", err)
	}
	if ss, err := c.ListSessions(); err != nil || len(ss) != 1 {
		t.Fatalf("list after the refused capture = %v, %v; the connection should be usable", ss, err)
	}
}
