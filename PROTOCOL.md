# pupptyeer protocol (v0)

This is the **canonical contract** every client and the daemon must implement. Behaviour changes
land here first, then in all clients in the same change (see [CLAUDE.md](CLAUDE.md) parity rule).

## Transport
- **Unix domain socket**, local only, mode `0600`.
- Path resolution: `$PUPPTYEER_SOCK` → `$XDG_RUNTIME_DIR/pupptyeer/daemon.sock` → `$TMPDIR/pupptyeer-<uid>/daemon.sock`.

## Framing - NDJSON
One JSON object per line, terminated by `\n` (a.k.a. JSON Lines). Raw PTY bytes are carried
base64-encoded in the `data` field (so newlines/control bytes never break framing).

## Constants (identical in every implementation)
| name | value |
|---|---|
| PTY read chunk | 32 KiB |
| scrollback ring | 256 KiB |
| default size | 80 × 24 |
| outbound queue (server, per conn) | 256 messages |
| decoder max line | 1 MiB, the line with its newline |
| capture settle default timeout | 5 s |
| exit retention | 1 h, at most 1024 sessions (oldest dropped first) |
| exit output tail | 64 KiB |
| raw subscriber queue | 8 MiB of unwritten output, each chunk charged 64 bytes extra |
| shutdown grace (SIGHUP to SIGKILL) | 5 s |
| shutdown wait for a create under way (also the budget for placing one new session in a scope) | 2 s |
| shutdown scope kill (all scopes together) | 2 s |
| shutdown wait after SIGKILL | 2 s |
| PNG capture cell | 8 × 17 px |
| PNG capture size limit | 500 columns × 200 rows |
| PNG capture reply limit | the whole reply line at most the decoder max line (1 MiB) |

## Namespaces
A session is addressed by `(namespace, id)`. `namespace` is a string; **omitted or empty everywhere
means `"default"`**, so a client that never sends one operates entirely in `default` (backward
compatible). Ids are unique **within** a namespace; the same id may exist in two namespaces without
colliding (the `requested_id` clash check is per-namespace). Namespaces are **implicit**: there are
no create/delete verbs; a namespace exists while it holds sessions and vanishes when empty. They are
an organizational boundary on a single-user local daemon, not a security one.

Every session-addressed verb carries `namespace` (defaulting to `default`). `list_sessions` and `gc`
take an optional `namespace` filter (omitted ⇒ `default`) or an explicit `all: true` flag for the
cross-cutting view (no `"*"` sentinel). The server→client events (`output`, `exit`, `capture`,
`attached`, `scrollback_end`, `session_closed`, `ok`, `error`) echo `namespace` so a client can tell
apart ids that collide across namespaces. `SessionInfo` carries `namespace`.

## Messages
A single object shape; `type` discriminates. `id` (int, >0) correlates a request with its reply.

### Client → Server
| type | fields | reply |
|---|---|---|
| `new_session` | `command`, `args?`, `cwd?`, `env?`, `cols`, `rows`, `raw?`, `requested_id?`, `get_or_create?`, `namespace?` | `ok{session, namespace, pid}` |
| `list_sessions` | `namespace?`, `all?` | `sessions{sessions[]}` |
| `attach` | `session`, `namespace?`, `cols?`, `rows?`, `output?` | `attached`, then `output…` (none with `output:false`, semantics 18), then `scrollback_end`; or `error{message, exit_code, data?}` for a session whose program has exited (semantics 13) |
| `detach` | `session`, `namespace?` | - |
| `write_pane` | `session`, `namespace?`, `data`(base64) **or** `text` | - (error on failure) |
| `capture_pane` | `session`, `namespace?`, `render?`, `format?`, `settle_ms?`, `timeout_ms?` | `capture{data}` or, with `render`, `capture{cols,rows,lines[],cursor,alt_screen}` or, with `render` and `format:"png"`, `capture{format,data,cols,rows}` |
| `resize` | `session`, `namespace?`, `cols`, `rows` | - |
| `kill` | `session`, `namespace?` | `ok` |
| `gc` | `max_idle_seconds`, `namespace?`, `all?` | `reaped{sessions[]}` |

### Server → Client
`ok{session?, namespace?, pid?}` · `error{message, namespace?, exit_code?, data?}` · `sessions{sessions[]}` · `attached` ·
`output{namespace, data}` · `scrollback_end` · `capture{data | cols,rows,lines[],cursor,alt_screen | format,data,cols,rows}` ·
`exit{namespace, exit_code}` · `session_closed{namespace}` · `reaped{sessions[]}`. Every
session-tagged message carries `namespace` alongside `session`.

`SessionInfo`: `{ id, namespace, command, args?, cwd?, cols, rows, created(RFC3339), last_activity(RFC3339), attached, alive, raw?, pid? }`.
`Cursor` (rendered capture): `{ row, col, visible }`, 0-based; `row` in `[0,rows)`, `col` in `[0,cols]` (`col == cols` is a pending-wrap cursor).
`last_activity` is the time of the most recent PTY input or output (initialised to `created`).
An empty session list is normalised to `[]` (never `null`) at the client surface - this applies to
both `sessions` and `reaped`.

## Semantics (the behaviours conformance pins down)
1. **Server-assigned ids** - UUIDs minted by the daemon.
2. **Persist across disconnect** - a session lives until the child exits, an explicit `kill`, or the daemon stops (semantics 14); a client disconnect detaches but never kills.
3. **Multi-client fan-out** - every attached connection receives the same `output` bytes; input from any client merges into the PTY.
4. **Scrollback replay** - `attach` replays the ring as `output` then sends `scrollback_end`.
5. **resize = smallest** - effective PTY size is the min cols/rows across attached clients; none attached ⇒ last size retained. The daemon only sets the winsize; the program inside wraps to it.
6. **Backpressure** - a client whose outbound queue fills is dropped (detached), never blocking the PTY or other clients.
7. **gc by idle** - `gc` kills every session whose idle time (now − `last_activity`) is **≥** `max_idle_seconds` and returns their `SessionInfo` (snapshotted just before the kill). Idle counts only PTY input/output; attaching or detaching does **not** reset it. `max_idle_seconds` of `0` reaps every session. Reaped sessions emit the usual `session_closed` to any attached clients and leave the registry like a `kill`, with the same caveat as `kill` (semantics 14): a process that escaped every group, session and scope may outlive the session.
8. **rendered capture** - `capture_pane` with `render:true` returns the *visible screen* (not scrollback) as the daemon's authoritative terminal grid: `cols`×`rows` (the effective size), `lines[]` (exactly `rows` strings, each padded with spaces to `cols`, no escape sequences), `cursor{row,col,visible}`, and `alt_screen` (true when the program is on the alternate screen buffer). The daemon maintains one live emulator per session, fed the same bytes as the ring, so the grid is correct regardless of ring size. The raw `data` field is **omitted** when `render` is set; `render` omitted/false returns raw scrollback bytes in `data` exactly as before. Rendering carries **no interpretation** - it answers "what is on the screen", never "what it means". The emulator **discards** any replies it would generate to terminal queries the program emits (DSR, device attributes, cursor-position reports): the daemon observes the program's output, it does not answer the program's queries back - that is the attached client's real terminal's job. A program that queries the terminal therefore renders fine and never stalls the session.
9. **settle read** - `settle_ms > 0` makes `capture_pane` hold its reply until the PTY has produced no output for a continuous `settle_ms` window (snapshot taken once quiet). `settle_ms ≤ 0` snapshots immediately. `timeout_ms` (≤ 0 ⇒ the *capture settle default timeout*) bounds the **whole** capture - the settle wait *and* taking the snapshot; if the snapshot cannot be taken within it the daemon replies `error` rather than hanging the client. Applies to both raw and rendered capture; it only delays this one reply and never blocks the PTY or other connections.
10. **raw session** - `new_session` with `raw:true` creates a session for which the daemon runs **no terminal emulator**, trading rendered capture for lower per-byte CPU and latency. Effects: `capture_pane` with `render:true` returns `error` (raw scrollback capture without `render` works normally); `SessionInfo.raw` is `true`. Everything else - attach, write, fan-out, resize, scrollback, gc, kill - behaves identically. `raw` omitted/false is the default and is byte-identical to prior behaviour. Independent of the raw firehose below (either can be used without the other).
11. **caller-supplied id** - `new_session` with `requested_id` uses that string as the session id instead of a daemon-generated UUID. If a session with that id is already **alive**: with `get_or_create:true` the daemon returns `ok{session}` for the existing session and starts **no** new process (continuation - same id, same live program); without it the daemon replies `error` ("session id already exists"). A `requested_id` whose only matches are dead/reaped sessions creates fresh. Both fields omitted is the prior behaviour (a fresh UUID per session).

12. **child cwd and environment** - `new_session` carries `cwd` and `env` for the process the daemon spawns. `cwd` omitted or empty means the daemon's own working directory; anything else is used as given, so a caller that means "where I am" must send an absolute path (the daemon runs from somewhere else entirely, and resolves a relative one against its own cwd). `env` omitted, null or empty means the child inherits the **daemon's** environment; a non-empty map **replaces** it wholesale, so it must carry everything the program needs, `PATH` and `TERM` included, not just the variables the caller wants to change. There is deliberately no "inherit plus these" form: an empty map is indistinguishable from an absent one on the wire, and the daemon never reports its own environment for a client to extend. Note what the daemon's environment actually is when it runs as a managed service - a service environment, typically `TERM=dumb` and a PATH without a login shell's additions - so a caller that wants a program to behave "as if I had run it here" should send `env` explicitly. `SessionInfo.cwd` echoes the requested `cwd` (empty when none was sent); the environment is never echoed back.

13. **exited vs lost** - when a session's program exits on its own, the daemon keeps its exit code for the *exit retention* time, whether or not a client was attached. Within it, `attach` to that `(namespace, id)` replies `error{message:"session exited with code N", exit_code:N}` (carrying the request `id`) instead of `attached`, and every client that attaches hears it; the session itself is gone from `list_sessions`. A `new_session` that reuses the id clears it. A program killed by a signal (also by the system, e.g. an out-of-memory kill of its scope, or systemd stopping the scope at logout while the daemon runs) has exited: its code is 128+N for signal N, as a shell reports it (143 for SIGTERM), never -1; the same code is in `exit`. The daemon also keeps the *exit output tail* with the code, for the same time: the last 64 KiB of the session's scrollback, taken once the program had finished writing, so it holds every byte a short program wrote. The `attach` error carries it as `data` (base64, as in `output`; omitted when the program wrote nothing, and a daemon that predates it sends none): up to the last 64 KiB, so it may start in the middle of a UTF-8 character or an escape sequence. It is the way for a client that attaches after a short program has finished to still see what it printed. Clients expose it on the exited error (parity matrix: attach to an exited session). A reused id clears the tail with the code. A session ended by `kill`, `gc` or a daemon shutdown keeps neither. So for `attach`, an `error` with `exit_code` present means *the program finished, with this code*, and an `error` "session not found" (no `exit_code`) means *lost*: never existed, killed, reaped, past retention, or the daemon has restarted since. The reply is an `error`, not a distinct type, so a client that predates it fails the call instead of waiting for an `attached` that never comes. Clients surface it as a distinct error carrying the code (parity matrix: attach to an exited session). `exit_code` and, with it, `data` are set only on this reply.
14. **daemon shutdown** - on stop the daemon first closes every connection, so no client receives `exit` or `session_closed` for a session the shutdown ended: to a client it is lost (semantics 13), which a client that restarts sessions can tell apart from a program that finished. It then hangs every session up the way closing a terminal window does - SIGHUP to the terminal's foreground process group and to the child's own group, master closed (on Windows: the pseudoconsole closed, which sends CTRL_CLOSE_EVENT) - and waits up to the *shutdown grace* for the programs to exit their own way, an agent finishing its transcript or a shell writing its history. What is left then gets SIGKILL, also when the program itself has already exited: the groups signalled, every process still in the child's session (Linux: any process whose session id is the child's pid, found in `/proc`, so jobs in other process groups go too) and, under a scope (semantics 15), everything left in the scope, so a background job that ignored the hangup does not outlive the session holding its port and the PTY. Once the program itself has been reaped its pid and group ids may belong to someone else, so on Linux only processes in the session's own cgroup (its scope, or the daemon's own when it has none) are killed then, one by one, and elsewhere nothing is. The daemon refuses new connections and `new_session` (`error` "daemon shutting down") from the moment it starts stopping; a `new_session` already under way is waited for (at most the *shutdown wait for a create under way*) and its session is ended with the rest. `kill` and `gc` end a session by the same last step (SIGKILL of the groups, the session's members and the scope, then waiting for the session to leave the registry at most the *shutdown wait after SIGKILL*), so a background job holding the terminal cannot keep them waiting. They reply `ok` only after the session has left the registry, so a `list_sessions` right after never shows it. If the wait runs out, because a process outside every killed group, session and scope (one that called `setsid` and was then moved out of the scope, say) still holds the terminal and the read loop cannot end, the daemon deregisters the session anyway and sends `session_closed` to the connections attached to it; that process may outlive the session, and a later end of the read loop announces nothing more. The worst case of a `kill` is the scope kill plus that wait, 4 s with the defaults. The worst case from the start of a stop to exit is the sum of the *shutdown wait for a create under way*, the *shutdown grace*, the *shutdown scope kill* and the *shutdown wait after SIGKILL*, 11 s with the defaults, plus up to 7 s more (5 s to finish, 2 s to end the scope) only when a placement whose budget ran out (semantics 15) is still bringing its scope up, which the daemon waits for so the scope is ended with the session's; a normal stop is much shorter. On Windows only the direct child is killed: there is no job object yet, so what it started may outlive it.
15. **systemd scopes (Linux, not on the wire)** - under a systemd user manager each session's child is filed under a transient scope, in a slice per namespace, in one slice for the daemon: `pupptyeer.slice` / `pupptyeer-<namespace>.slice` / `pupptyeer-<namespace>-<id>.scope`. Namespace and id are escaped as `systemd-escape` does except that `/` is escaped too (`-` becomes `\x2d`), so neither opens another level of the hierarchy; a part too long for a unit name keeps a readable prefix plus a hash. A session's processes forked before placement are swept into the scope too (everything in the child's session), but a process that forked and exited or escaped the session in the instant before placement can still be missed. When the id's scope name is taken, because a `nohup` job of an earlier session with the same id is still running in it, the scope gets a generation suffix instead: `pupptyeer-<namespace>-<id>-2.scope`, then `-3`, up to `-16`. A session whose main program has exited before placement still has its remaining processes (found by session id) placed in a scope. Scopes are delegated (needed to move processes in) and carry `KillSignal=SIGHUP` with a 5 s stop timeout, so when systemd stops one itself (logout, reboot) the programs get the same hangup and grace as on a daemon shutdown. When a session ends, its scope is stopped if it is empty, and then its own namespace slice if that is empty too; one that still holds a `nohup` survivor is never stopped (cgroup v2 only; on v1 or hybrid hierarchies nothing is cleaned up, and on pure v1, with no `0::` line in `/proc/self/cgroup`, the daemon also cannot find the cgroup's members, so the sweep, placing a session whose program has already exited, and the per-process kills after the program was reaped do nothing; the scope-wide SIGKILL when a session is killed or the daemon shuts down still works). The daemon only ever stops its own sessions' scopes and namespaces' slices, and a scope only while it is still the invocation the daemon started (a scope's `InvocationID` is recorded at placement), since systemd reuses a unit name for the next scope started under it, so a kill practically never lands on another client's or daemon's new session of the same namespace and id (the check and the stop by unit name are not atomic, so a narrow race within one D-Bus round trip remains). A slice is not collected when it empties, so a survivor that exits later or a daemon that crashed leaves an empty one behind: these are harmless, and `systemctl --user stop 'pupptyeer-*.slice'` removes them, but only when no daemon is running. A narrow race remains between two daemons sharing a namespace: one can stop the namespace's empty slice in the instant the other starts a session in it. Because sessions are filed in `pupptyeer.slice` and not under the daemon's own service, limits set on that service (`TasksMax=`, `MemoryHigh=`, `MemoryMax=` in a drop-in for `pupptyeer.service`) cover only the daemon; set them on `pupptyeer.slice` instead. Scopes are outside the daemon's own cgroup, so a daemon that crashes would leave its sessions running: when the daemon itself runs in a systemd `.service` unit, each scope gets `BindsTo=` that service, so systemd stops the scopes (with the hangup and 5 s timeout above) when the service stops or crashes, and `Before=` it, so on a normal stop the scopes are stopped only after the service has, and the daemon's own hangup sequence (semantics 14) runs first. A daemon in a terminal, in a container or in a test adds neither, and leftover scopes are never killed at startup, since another daemon on another socket may own them. Placement is best-effort and all of one `new_session`'s placement shares a budget of 2 s (the *shutdown wait for a create under way*), under the shortest client call timeout (5 s), so a user manager that does not answer leaves the session in the daemon's cgroup instead of failing the create (when the budget runs out after systemd has taken the start job, the scope may still come up with the child in it: the daemon then finishes in the background, which takes at most 5 s, and the session adopts the scope if it is still running; for a session that was killed or whose daemon is shutting down, the late scope is SIGKILLed (ended), and for one whose program has exited it is released, each with its own timeout (2 s and 5 s). A shutdown waits for such a finish, see semantics 14): without a user manager, with no user bus at all (a container, silently), or with `PUPPTYEER_SYSTEMD_SCOPES=0` in the daemon's environment, sessions stay in the daemon's own cgroup.
16. **PNG capture** - `capture_pane` with `render:true` and `format:"png"` returns the visible screen drawn as an image: `capture{format:"png", data, cols, rows}`, where `data` is the base64 of a PNG and `cols`×`rows` is the grid it was drawn from. `lines`, `cursor` and `alt_screen` are omitted. It is the same snapshot as rendered capture (semantics 8) with the same settle and timeout (semantics 9), and errors the same way on a raw session (semantics 10). `format` without `render`, or any `format` other than `"png"`, is an `error`; `format` omitted is today's behaviour, byte-identical. The image is a fixed 8×17 px cell per grid cell, so it is `cols*8`×`rows*17` pixels, and a grid above 500 columns or 200 rows is an `error` (the image is held in memory as RGBA, so the size a client can ask for is bounded), drawn in the Go Mono fonts on a dark theme (default background `#1e1e1e`, foreground `#d4d4d4`, the xterm 16-colour palette, the 256-colour cube and greys, truecolor). Bold, italic, faint, underline, strikethrough, reverse video and invisible text are honoured, a wide character spans two cells, and a visible cursor is drawn as an inverted cell. The PNG is written paletted when the image has at most 256 distinct colours, which is typical and far smaller, and as RGBA otherwise, with the best compression either way. A character the font lacks draws as the font's missing-glyph box. A reply whose whole line would exceed the *PNG capture reply limit* is refused with an `error` ("PNG capture too large for the wire ...") instead of being sent, since a line over the decoder max line makes a client drop the whole connection; a screen of many colours, antialiased text over a 256-colour background from about 130 columns by 45 rows, is the usual way to reach it, and the connection stays usable. A daemon that predates PNG capture ignores `format` and answers a plain rendered screen: a client therefore treats a reply whose `format` is not `"png"`, or whose `data` is empty, as an error ("daemon does not support PNG capture") and never returns an empty image.

17. **child pid** - `pid` (int) is the session child's process id: in the `ok` of `new_session`, also when `get_or_create` returns an existing session, and in `SessionInfo` (so `list_sessions` and `gc`'s `reaped` carry it). It is omitted only when the session has none; a client reads a missing `pid` as 0. It lets a client inspect the child, for instance its foreground process group in `/proc`. Once the child has exited its pid may belong to someone else.
18. **attach without output** - `attach` with `output:false` (default true) attaches the connection in every respect except bytes: it counts in `attached`, its `cols`/`rows` and later `resize` vote in the smallest-wins size (semantics 5), it receives `exit` and `session_closed` (semantics 13, 14), and an exited session answers `error{exit_code}` as for any attach. It gets no scrollback replay and no `output` frames; the reply is still `attached` then `scrollback_end`. It suits a control connection kept beside a raw firehose connection, which carries the bytes. Attaching again on the same connection replaces the attachment, so a connection can switch between output and output-less; switching to output replays the scrollback. `detach` ends it like any attach. A daemon that predates it ignores `output` and streams anyway.

## Raw firehose (optional extension - NOT part of the parity matrix)
A throughput/latency fast path for consumers that don't need NDJSON, base64, framing, or rendered
capture. It is **out of band**: a second unix socket at `<sock>.raw` (mode 0600), alongside the main
socket; the NDJSON socket and everything above are unchanged. Like `mcp/tools.go`, it is **exempt
from the client parity matrix and `conformance/run.sh`** - the daemon implements it and clients add it
only where it's wanted (today: the Go client's `AttachRaw`; `socat`/`nc` work with no client at all).

Per connection, newline-terminated handshake then pure bytes:
```
client → "<session-id>\n"                 (the default namespace)
      or  "<namespace>\t<session-id>\n"   (tab-delimited, to target another namespace)
server → "OK\n"             then: raw scrollback replay, then live PTY bytes (unframed)
      or  "EXITED <code>\n" then: the output tail, then EOF  (a session that has exited, see below)
      or  "ERR <message>\n" then: the daemon closes the connection
```
A bare id keeps targeting the `default` namespace, so existing `socat`/`nc` users are unaffected.
After `OK` the stream is a transparent bidirectional pipe to that one session's PTY: bytes the client
writes go straight to PTY input; bytes the PTY emits stream straight back - no base64, no JSON, no
framing, no terminal emulation. One session per raw connection (no multiplexing - that is the cost of
zero framing). A raw client disconnect is a **detach**, not a kill (the session keeps running). When
the session ends (the child exits, a `kill` or `gc`, a daemon shutdown) the daemon first writes what
is still queued for the connection, then ends the stream with EOF and closes: after `OK`, EOF is
the only end-of-stream signal and carries no exit code, so use the NDJSON connection for control and
metadata (semantics 14 holds: no exit is carried). This is bounded: the daemon gives a client
1 s to take what is queued and to hang up, and closes regardless. A raw client that connects in the
instant between the child's exit and the session leaving the registry gets the scrollback replay,
then EOF. A `(namespace, id)` that is not live but whose exit is still kept (semantics 13) gets
`EXITED <code>\n` instead of `OK`, where `<code>` is the exit code, then its output tail (up to the
last 64 KiB, semantics 13), then EOF. The distinct status keeps a client that requires `OK` from
taking the tail plus EOF for a live stream it should redial; such a client fails as for any other
non-`OK` status. A client that reads the tail is bounded: it is at most 64 KiB, then EOF. The Go
client's `AttachRaw` returns an `*ExitedError` carrying the code and the tail, like `Attach`. Input
written to an exited session's raw connection is discarded. Backpressure matches the NDJSON path: a
raw client that can't keep up, one with more than the *raw subscriber queue* (8 MiB) of output queued and
unwritten, is dropped at once, with nothing after the chunk it missed ever written, never
stalling the PTY or other clients. A client dropped that way sees a plain EOF, like a session that
ended; the NDJSON connection tells the two apart, since the session is still live (listed, and
`attach` does not answer exited).
Pair with a `raw:true` session to also skip terminal emulation for the maximum-throughput path.

## Conformance
The canonical scenario every client must pass against a live daemon lives in
[`conformance/scenario.md`](conformance/scenario.md); run all clients with
[`conformance/run.sh`](conformance/run.sh).
