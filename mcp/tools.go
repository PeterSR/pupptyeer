package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	client "github.com/PeterSR/pupptyeer/clients/go"
)

// cursorVis renders cursor visibility for the read_screen footer.
func cursorVis(visible bool) string {
	if visible {
		return ""
	}
	return " (hidden)"
}

// screenError turns a failed capture into the tool result. A session that is
// not found may be one whose program exited a moment ago and is still kept, so
// ask the daemon: an exit is reported with the code and what the program last
// wrote, which is the screen a short program leaves behind. The question goes
// over a short-lived connection of its own: an attach on the shared one leaves
// scrollback_end and exit events in a channel nothing reads, which wedges it.
func screenError(d *daemonDialer, session, ns string, capErr error) *mcp.CallToolResult {
	if strings.Contains(capErr.Error(), "session not found") {
		if ex := probeExited(d.sock, session, ns); ex != nil {
			return mcp.NewToolResultText(fmt.Sprintf("program exited with code %d\n--\n%s", ex.ExitCode, ex.Output))
		}
	}
	return mcp.NewToolResultErrorf("%v", capErr)
}

// probeExited attaches without output on a connection of its own, closed on
// return, and reports the exit of a session that has one kept.
func probeExited(sock, session, ns string) *client.ExitedError {
	pc, err := client.Dial(sock)
	if err != nil {
		return nil
	}
	defer pc.Close()
	err = pc.AttachWith(session, 0, 0, client.WithoutOutput(), client.WithAttachNamespace(ns))
	var ex *client.ExitedError
	if errors.As(err, &ex) {
		return ex
	}
	return nil
}

// buildServer wires the daemon's verbs as MCP tools. Each tool dials the
// daemon lazily via d, so the MCP process can start before the daemon is up.
func buildServer(version string, d *daemonDialer) *server.MCPServer {
	s := server.NewMCPServer("pupptyeer", version)

	s.AddTool(
		mcp.NewTool("list_sessions",
			mcp.WithDescription("List live PTY sessions with their metadata. Scoped to namespace (default \"default\") unless all_namespaces is set."),
			mcp.WithString("namespace", mcp.Description("namespace to list (default \"default\")")),
			mcp.WithBoolean("all_namespaces", mcp.Description("list sessions across every namespace instead of just one"))),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := d.get()
			if err != nil {
				return mcp.NewToolResultErrorf("daemon not reachable: %v", err), nil
			}
			var sessions []client.SessionInfo
			if r.GetBool("all_namespaces", false) {
				sessions, err = c.ListAllSessions()
			} else {
				sessions, err = c.ListSessions(r.GetString("namespace", ""))
			}
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			b, _ := json.Marshal(sessions)
			return mcp.NewToolResultText(string(b)), nil
		})

	s.AddTool(
		mcp.NewTool("new_session",
			mcp.WithDescription("Spawn a command in a new PTY session; returns the session id, and, when known, the child pid as a second text item, pid N."),
			mcp.WithString("command", mcp.Description("program to run"), mcp.Required()),
			mcp.WithArray("args", mcp.Description("command arguments")),
			mcp.WithString("cwd", mcp.Description("working directory")),
			mcp.WithObject("env", mcp.Description("environment for the child process, as a NAME->VALUE object. Omit to inherit the daemon's environment (which under a managed service is a service environment: TERM=dumb and a thin PATH). When given it REPLACES the environment wholesale, so include everything the program needs, PATH and TERM among them.")),
			mcp.WithInteger("cols", mcp.Description("initial columns (default 80)")),
			mcp.WithInteger("rows", mcp.Description("initial rows (default 24)")),
			mcp.WithBoolean("raw", mcp.Description("don't run a terminal emulator for this session (lower CPU/latency); read_screen rendered grid is then unavailable, raw scrollback still works. Default false.")),
			mcp.WithString("requested_id", mcp.Description("use this string as the session id instead of a daemon-generated UUID. If an alive session already holds it, this errors unless get_or_create is set.")),
			mcp.WithBoolean("get_or_create", mcp.Description("when an alive session already holds requested_id, return that existing session as-is (continuation: same id, same live program) instead of erroring. Default false.")),
			mcp.WithString("namespace", mcp.Description("namespace to create the session in (default \"default\"). Session identity is (namespace, id): the same id may exist in different namespaces."))),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := d.get()
			if err != nil {
				return mcp.NewToolResultErrorf("daemon not reachable: %v", err), nil
			}
			var a struct {
				Command     string            `json:"command"`
				Args        []string          `json:"args"`
				Cwd         string            `json:"cwd"`
				Env         map[string]string `json:"env"`
				Cols        int               `json:"cols"`
				Rows        int               `json:"rows"`
				Raw         bool              `json:"raw"`
				RequestedID string            `json:"requested_id"`
				GetOrCreate bool              `json:"get_or_create"`
				Namespace   string            `json:"namespace"`
			}
			if err := r.BindArguments(&a); err != nil {
				return mcp.NewToolResultErrorf("bad arguments: %v", err), nil
			}
			if a.Cols == 0 {
				a.Cols = 80
			}
			if a.Rows == 0 {
				a.Rows = 24
			}
			var opts []client.SessionOption
			if a.Raw {
				opts = append(opts, client.WithRaw())
			}
			if a.RequestedID != "" {
				opts = append(opts, client.WithSessionID(a.RequestedID))
			}
			if a.GetOrCreate {
				opts = append(opts, client.WithGetOrCreate())
			}
			if a.Namespace != "" {
				opts = append(opts, client.InNamespace(a.Namespace))
			}
			ref, err := c.CreateSession(a.Command, a.Args, a.Cwd, a.Env, a.Cols, a.Rows, opts...)
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			// The id stays the first text on its own, for callers that read just it.
			res := mcp.NewToolResultText(ref.ID)
			if ref.Pid > 0 {
				res.Content = append(res.Content, mcp.NewTextContent(fmt.Sprintf("pid %d", ref.Pid)))
			}
			return res, nil
		})

	s.AddTool(
		mcp.NewTool("send_keys",
			mcp.WithDescription(`Write text to a session's PTY input. Include a trailing \n / \r to submit a line.`),
			mcp.WithString("session", mcp.Description("session id"), mcp.Required()),
			mcp.WithString("text", mcp.Description("text to type"), mcp.Required()),
			mcp.WithString("namespace", mcp.Description("session's namespace (default \"default\")"))),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := d.get()
			if err != nil {
				return mcp.NewToolResultErrorf("daemon not reachable: %v", err), nil
			}
			session, err := r.RequireString("session")
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			text, err := r.RequireString("text")
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			if err := c.WritePane(session, []byte(text), r.GetString("namespace", "")); err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			return mcp.NewToolResultText("ok"), nil
		})

	s.AddTool(
		mcp.NewTool("read_screen",
			mcp.WithDescription("Read the session's screen. By default returns the rendered visible grid (escape codes applied, one line per row) - the right view for inspecting a TUI. Set render=false for raw scrollback text (ANSI included). Set format=png to get the rendered screen as an image instead (colours, bold, reverse video and the cursor are visible; needs render=true). settle_ms waits for the screen to go quiet before reading (use it after sending input); timeout_ms caps that wait. This reports what is on the screen, not what it means."),
			mcp.WithString("session", mcp.Description("session id"), mcp.Required()),
			mcp.WithBoolean("render", mcp.Description("rendered visible grid (default true); false for raw scrollback text")),
			mcp.WithString("format", mcp.Description("\"text\" (default) or \"png\" for the rendered screen as an image"), mcp.Enum("text", "png")),
			mcp.WithNumber("settle_ms", mcp.Description("wait until no output for this many ms before reading (0 = no wait)")),
			mcp.WithNumber("timeout_ms", mcp.Description("cap on the settle wait in ms; <=0 uses the daemon default")),
			mcp.WithString("namespace", mcp.Description("session's namespace (default \"default\")"))),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := d.get()
			if err != nil {
				return mcp.NewToolResultErrorf("daemon not reachable: %v", err), nil
			}
			session, err := r.RequireString("session")
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			format := r.GetString("format", "text")
			if format != "text" && format != "png" {
				return mcp.NewToolResultErrorf("unknown format %q (want text or png)", format), nil
			}
			if format == "png" && !r.GetBool("render", true) {
				return mcp.NewToolResultErrorf("format=png requires render=true"), nil
			}
			var opts []client.CaptureOption
			if ms := r.GetInt("settle_ms", 0); ms > 0 {
				opts = append(opts, client.WithSettle(ms))
			}
			if ms := r.GetInt("timeout_ms", 0); ms > 0 {
				opts = append(opts, client.WithTimeout(ms))
			}
			if ns := r.GetString("namespace", ""); ns != "" {
				opts = append(opts, client.WithCaptureNamespace(ns))
			}
			if format == "png" {
				data, err := c.CaptureScreenPNG(session, opts...)
				if err != nil {
					return screenError(d, session, r.GetString("namespace", ""), err), nil
				}
				return mcp.NewToolResultImage("rendered screen", base64.StdEncoding.EncodeToString(data), "image/png"), nil
			}
			if !r.GetBool("render", true) {
				data, err := c.CapturePane(session, opts...)
				if err != nil {
					return screenError(d, session, r.GetString("namespace", ""), err), nil
				}
				return mcp.NewToolResultText(string(data)), nil
			}
			scr, err := c.CaptureScreen(session, opts...)
			if err != nil {
				return screenError(d, session, r.GetString("namespace", ""), err), nil
			}
			out := strings.Join(scr.Lines, "\n")
			alt := ""
			if scr.AltScreen {
				alt = " alt_screen"
			}
			out += fmt.Sprintf("\n--\n%dx%d cursor=%d,%d%s%s", scr.Cols, scr.Rows,
				scr.Cursor.Row, scr.Cursor.Col, cursorVis(scr.Cursor.Visible), alt)
			return mcp.NewToolResultText(out), nil
		})

	s.AddTool(
		mcp.NewTool("resize",
			mcp.WithDescription("Set this client's desired size for the session (effective size = smallest across attached clients)."),
			mcp.WithString("session", mcp.Description("session id"), mcp.Required()),
			mcp.WithInteger("cols", mcp.Description("columns"), mcp.Required()),
			mcp.WithInteger("rows", mcp.Description("rows"), mcp.Required()),
			mcp.WithString("namespace", mcp.Description("session's namespace (default \"default\")"))),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := d.get()
			if err != nil {
				return mcp.NewToolResultErrorf("daemon not reachable: %v", err), nil
			}
			session, err := r.RequireString("session")
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			if err := c.Resize(session, r.GetInt("cols", 0), r.GetInt("rows", 0), r.GetString("namespace", "")); err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			return mcp.NewToolResultText("ok"), nil
		})

	s.AddTool(
		mcp.NewTool("kill",
			mcp.WithDescription("Terminate a session's PTY."),
			mcp.WithString("session", mcp.Description("session id"), mcp.Required()),
			mcp.WithString("namespace", mcp.Description("session's namespace (default \"default\")"))),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := d.get()
			if err != nil {
				return mcp.NewToolResultErrorf("daemon not reachable: %v", err), nil
			}
			session, err := r.RequireString("session")
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			if err := c.Kill(session, r.GetString("namespace", "")); err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			return mcp.NewToolResultText("ok"), nil
		})

	s.AddTool(
		mcp.NewTool("gc",
			mcp.WithDescription("Reap sessions idle (no PTY input or output) for at least max_idle_seconds; returns the reaped sessions' metadata as JSON. max_idle_seconds=0 reaps every session. Attaching alone does not count as activity. Scoped to namespace (default \"default\") unless all_namespaces is set, so it cannot reap another namespace's sessions."),
			mcp.WithInteger("max_idle_seconds", mcp.Description("minimum idle seconds before a session is reaped (0 = all)"), mcp.Required()),
			mcp.WithString("namespace", mcp.Description("namespace to reap within (default \"default\")")),
			mcp.WithBoolean("all_namespaces", mcp.Description("reap idle sessions across every namespace instead of just one"))),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := d.get()
			if err != nil {
				return mcp.NewToolResultErrorf("daemon not reachable: %v", err), nil
			}
			var reaped []client.SessionInfo
			if r.GetBool("all_namespaces", false) {
				reaped, err = c.GCAll(r.GetInt("max_idle_seconds", 0))
			} else {
				reaped, err = c.GC(r.GetInt("max_idle_seconds", 0), r.GetString("namespace", ""))
			}
			if err != nil {
				return mcp.NewToolResultErrorf("%v", err), nil
			}
			b, _ := json.Marshal(reaped)
			return mcp.NewToolResultText(string(b)), nil
		})

	return s
}
