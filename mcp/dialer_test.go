package main

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

// A cached connection the daemon has dropped is not handed out again.
func TestDialerRedialsAfterTheConnectionCloses(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- nc
		}
	}()

	d := newDaemonDialer(sock)
	defer d.close()
	first, err := d.get()
	if err != nil {
		t.Fatal(err)
	}
	again, err := d.get()
	if err != nil || again != first {
		t.Fatalf("a live connection was not reused: %v", err)
	}

	(<-accepted).Close() // the daemon drops it
	select {
	case <-first.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the client never noticed the closed connection")
	}
	second, err := d.get()
	if err != nil {
		t.Fatalf("redial: %v", err)
	}
	if second == first {
		t.Fatal("the closed client was handed out again")
	}
}
