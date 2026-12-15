package server_test

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	client "github.com/PeterSR/pupptyeer/clients/go"
	"github.com/PeterSR/pupptyeer/internal/protocol"
)

// The pid in the create reply, the listing and a get_or_create continuation
// is the child's own: the shell reports its pid from inside.
func dialT(t *testing.T, sock string) *client.Client {
	t.Helper()
	c, err := client.Dial(sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestSessionPid(t *testing.T) {
	sock := startServer(t)
	c := dialT(t, sock)

	ref, err := c.CreateSession("sh", []string{"-c", "echo pid=$$; sleep 30"}, "", nil, 80, 24, client.WithSessionID("pid-s"))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := c.Attach(ref.ID, 80, 24); err != nil {
		t.Fatalf("attach: %v", err)
	}
	out := readUntil(t, c, ref.ID, func(b []byte) bool {
		i := bytes.Index(b, []byte("pid="))
		return i >= 0 && bytes.Contains(b[i:], []byte("\n"))
	})
	fields := strings.Fields(string(out[bytes.Index(out, []byte("pid=")):]))
	real, err := strconv.Atoi(strings.TrimPrefix(fields[0], "pid="))
	if err != nil {
		t.Fatalf("parse pid from %q: %v", out, err)
	}
	if ref.Pid != real {
		t.Fatalf("create pid = %d, the child's own is %d", ref.Pid, real)
	}

	ss, err := c.ListSessions()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(ss) != 1 || ss[0].Pid != real {
		t.Fatalf("listed pid = %+v, want %d", ss, real)
	}

	again, err := c.CreateSession("sh", nil, "", nil, 80, 24, client.WithSessionID("pid-s"), client.WithGetOrCreate())
	if err != nil || again.Pid != real {
		t.Fatalf("get_or_create = %+v (%v), want pid %d", again, err, real)
	}

	reaped, err := c.GC(0)
	if err != nil || len(reaped) != 1 || reaped[0].Pid != real {
		t.Fatalf("gc reaped = %+v (%v), want pid %d", reaped, err, real)
	}
}

// An output-less attach is attached in every way but bytes.
func TestAttachWithoutOutput(t *testing.T) {
	sock := startServer(t)
	a := dialT(t, sock)
	v := dialT(t, sock)

	id, err := a.NewSession("sh", []string{"-c", "echo before; read x; echo after; sleep 1; exit 4"}, "", nil, 80, 24)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := a.Attach(id, 80, 24); err != nil {
		t.Fatalf("attach a: %v", err)
	}
	readUntil(t, a, id, func(b []byte) bool { return bytes.Contains(b, []byte("before")) })

	if err := v.AttachWith(id, 40, 10, client.WithOutput(false)); err != nil {
		t.Fatalf("attach v: %v", err)
	}
	// scrollback_end comes with no replay in front of it.
	var vTypes []string
	for done := false; !done; {
		select {
		case m := <-v.Events():
			vTypes = append(vTypes, m.Type)
			done = m.Type == protocol.TypeScrollbackEnd
		case <-time.After(3 * time.Second):
			t.Fatalf("no scrollback_end; saw %v", vTypes)
		}
	}
	if len(vTypes) != 1 {
		t.Fatalf("expected only scrollback_end, saw %v", vTypes)
	}

	// It counts as attached and its size votes.
	waitFor(t, "40x10 with two attached", func() bool {
		ss, _ := a.ListSessions()
		return len(ss) == 1 && ss[0].Attached == 2 && ss[0].Cols == 40 && ss[0].Rows == 10
	})
	if err := v.Resize(id, 30, 8); err != nil {
		t.Fatalf("resize: %v", err)
	}
	waitFor(t, "30x8", func() bool {
		ss, _ := a.ListSessions()
		return len(ss) == 1 && ss[0].Cols == 30 && ss[0].Rows == 8
	})

	// The normal attach hears live output; the other never does.
	if err := a.WritePane(id, []byte("go\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	readUntil(t, a, id, func(b []byte) bool { return bytes.Contains(b, []byte("after")) })

	// Both hear the exit, v with no output frames before it.
	for _, got := range []struct {
		name string
		c    *client.Client
	}{{"v", v}, {"a", a}} {
		sawExit := false
		deadline := time.After(5 * time.Second)
		for !sawExit {
			select {
			case m := <-got.c.Events():
				if m.Type == protocol.TypeOutput && got.name == "v" {
					t.Fatalf("output-less attach received output %q", m.Data)
				}
				if m.Type == protocol.TypeExit {
					if m.ExitCode == nil || *m.ExitCode != 4 {
						t.Fatalf("%s: exit = %v, want 4", got.name, m.ExitCode)
					}
					sawExit = true
				}
			case <-deadline:
				t.Fatalf("%s heard no exit", got.name)
			}
		}
	}

	// An exited session answers an output-less attach with its code too.
	var ex *client.ExitedError
	if err := v.AttachWith(id, 0, 0, client.WithOutput(false)); !errors.As(err, &ex) || ex.ExitCode != 4 {
		t.Fatalf("attach to exited = %v, want ExitedError 4", err)
	}
}
