package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// fakeDaemon answers a capture with "session not found" and an attach with
// the exited error a daemon sends for a program that finished.
func fakeDaemon(t *testing.T, attachReply string) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				sc := bufio.NewScanner(nc)
				for sc.Scan() {
					var m map[string]any
					_ = json.Unmarshal(sc.Bytes(), &m)
					reply := map[string]any{"id": m["id"]}
					switch m["type"] {
					case "capture_pane":
						reply["type"], reply["message"] = "error", "session not found"
					case "attach":
						_ = json.Unmarshal([]byte(attachReply), &reply)
						reply["id"] = m["id"]
					default:
						continue
					}
					b, _ := json.Marshal(reply)
					_, _ = nc.Write(append(b, '\n'))
				}
			}()
		}
	}()
	return sock
}

func callReadScreen(t *testing.T, sock string, args string) (text string, isErr bool) {
	t.Helper()
	d := newDaemonDialer(sock)
	defer d.close()
	s := buildServer("test", d)
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_screen","arguments":` + args + `}}`
	resp, ok := s.HandleMessage(context.Background(), json.RawMessage(req)).(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("no response")
	}
	res, ok := resp.Result.(*mcp.CallToolResult)
	if !ok || len(res.Content) == 0 {
		t.Fatalf("result = %#v", resp.Result)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

// read_screen on a program that exited reports the code and what it printed.
func TestReadScreenFallsBackToExitedTail(t *testing.T) {
	sock := fakeDaemon(t, `{"type":"error","message":"session exited with code 3","exit_code":3,"data":"bGFzdCB3b3Jkcw0K"}`)
	for _, args := range []string{`{"session":"s"}`, `{"session":"s","render":false}`} {
		text, isErr := callReadScreen(t, sock, args)
		if isErr || !strings.HasPrefix(text, "program exited with code 3") || !strings.Contains(text, "last words") {
			t.Fatalf("%s: got %q, error %v", args, text, isErr)
		}
	}
}

func TestReadScreenLostSessionStaysAnError(t *testing.T) {
	sock := fakeDaemon(t, `{"type":"error","message":"session not found"}`)
	text, isErr := callReadScreen(t, sock, `{"session":"s"}`)
	if !isErr || !strings.Contains(text, "session not found") {
		t.Fatalf("got %q, error %v", text, isErr)
	}
}
