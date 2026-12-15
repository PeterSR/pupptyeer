# Conformance scenario

The canonical end-to-end scenario every client must pass against a live daemon. Each client
implements it identically (`conformance/go`, `conformance/ts.mjs`, `conformance/py.py`) and
`run.sh` runs all three against one daemon. A client that diverges is a **parity break**.

Each runner uses a unique marker (`<LANG>-<nanotime>`) and `$PUPPTYEER_SOCK`.

1. **connect** to `$PUPPTYEER_SOCK`.
2. **new_session** running `cat` at 80×24 → assert a non-empty session id.
3. **attach** to the id.
4. **write_pane** `"<marker>\n"`.
5. **live output**: within 3s, the streamed output contains `<marker>`.
6. **capture_pane**: the snapshot contains `<marker>`.
7. **list_sessions**: includes the id.
8. **detach**.
9. **reattach** with a *second* connection → within 3s the **scrollback replay** contains `<marker>` (proves persistence across disconnect + replay).
10. **kill** the session.
11. within 2s, **list_sessions** no longer includes the id.
12. **rendered capture + settle**: `new_session` running `sh -c "printf 'A\033[1;10HB'; sleep 2"` at 80×24 (`id3`). This prints `A` at column 1, moves the cursor to row 1 column 10, then prints `B` - so a naive ANSI strip would collapse it to `AB`. Call the **rendered** capture with a **settle** of 200ms (timeout 2000ms). Assert the grid is 80×24 with 24 lines and `lines[0]` is `A` + 8 spaces + `B` (i.e. `B` at index 9), proving the daemon applied the cursor move instead of stripping it. Then **kill** `id3`.
13. **gc**: `new_session` a second `cat` (`id2`), then `gc(0)` → the returned reaped list includes `id2`, and within 2s `list_sessions` no longer includes `id2`.
14. **raw session**: `new_session` running `cat` with `raw:true` (`id4`) → assert a non-empty id and that its `SessionInfo` in `list_sessions` reports `raw == true`. Then **kill** `id4`.
15. **caller-supplied id**: `new_session` running `cat` with `requested_id = "conf-<marker>"` (`id5`) → assert the returned id **equals** the requested id. Then `new_session` again with the **same** `requested_id` and `get_or_create:true` → assert it returns the **same** id (continuation, no new process). Then `new_session` once more with the same `requested_id` **without** `get_or_create` → assert it **errors** (a live clash). Then **kill** `id5`.
16. **namespaces**: session identity is `(namespace, id)`. Pick two namespaces `nsA = "nsA-<marker>"`,
    `nsB = "nsB-<marker>"` and one shared id `dup = "dup-<marker>"`.
    1. `new_session` `cat` with `requested_id = dup` in `nsA` → assert the returned id equals `dup`.
    2. `new_session` `cat` with `requested_id = dup` in `nsB` → assert it **also** returns `dup`
       (the same id in a different namespace is **not** a collision; no error).
    3. **scoped list**: `list_sessions` filtered to `nsA` includes `dup` and every entry reports
       `namespace == nsA`; likewise the `nsB` list includes `dup` and reports `namespace == nsB`.
    4. **isolation**: `kill` `dup` in `nsA`, then within 2s `list_sessions(nsA)` no longer includes
       `dup`, **but** `list_sessions(nsB)` **still** includes `dup` (an op in one namespace cannot
       touch another's session).
    5. **omitted namespace lands in `default`**: `new_session` `cat` with `requested_id = "def-<marker>"`
       using the connection's default namespace (no per-call namespace) → assert it appears in the
       `default` list and **not** in the `nsB` list.
    6. Clean up: `kill` `dup` in `nsB` and the default session.
17. **exited vs lost**: `new_session` running `sh -c "echo exitout-<marker>; exit 7"` with `requested_id = "exit-<marker>"`, wait (up to 2s) until `list_sessions` no longer includes it, then **attach** to it → the daemon answers `error` with `exit_code` `7` and the output tail; assert the client's *exited* error with exit code `7` and an output that is exactly `exitout-<marker>\r\n` (the PTY turns `\n` into `\r\n`). Then **attach** to the session killed in step 10 → assert a plain error containing `not found`, **not** the exited error.
18. **PNG capture**: `new_session` running `sh -c "printf '\033[41mX\033[0m'; sleep 2"` at 80×24, then the **PNG** capture (rendered capture with `format:"png"`) with a **settle** of 200ms (timeout 2000ms). Assert the returned bytes start with the 8-byte PNG signature and that the IHDR width and height (big-endian u32 at byte offsets 16 and 20) are both > 0 with width > height (80 columns by 24 rows). Then **kill** the session.
19. **PNG capture against a daemon without it**: against a fake daemon of the runner's own on a temporary socket that answers every `capture_pane` with a plain rendered screen (`capture` with `cols`, `rows`, `lines`, and no `format`), the client's PNG capture must fail with an error containing `does not support PNG capture`, never return an empty image.
20. **child pid**: `new_session` running `cat` (`idp`) → the client's create result carries a `pid` > 0; its `SessionInfo` in `list_sessions` reports the same `pid`; `new_session` again with `requested_id` = `idp` and `get_or_create:true` reports that same `pid`. Then **kill** `idp`.
21. **attach without output**: `new_session` running `cat` at 80×24 (`idq`). Connection `w` attaches normally at 80×24, writes `<marker>-1` and hears it. Connection `v` then attaches with `output:false` at 40×10 and, within 3s, receives `scrollback_end` having received **no** `output` (the scrollback holds `<marker>-1`, so a replay would show). `w` writes `<marker>-2` and hears it; after a further 300ms `v` has still received no `output`. `list_sessions` reports `attached == 2` for `idq`, and the rendered capture is 40×10 (`v`'s size vote counts). `v` resizes to 30×8 → the rendered capture is 30×8. Then `new_session` running `sh -c "sleep 1; exit 3"` (`ide`): `v` attaches to it with `output:false` and within 5s receives `exit` with `exit_code` 3 and then `session_closed`. **Kill** `idq`.
22. print `OK <lang>` and exit 0. Any failed assertion → print `FAIL[<lang>] …` and exit non-zero.

This exercises: server-assigned ids, attach/stream, write+echo, capture, list, detach,
persistence, reattach replay, kill+reap, rendered capture + settle, PNG capture, gc-by-idle,
caller-supplied ids with get-or-create continuation, namespace isolation, exited vs lost
sessions, and the refusal of a PNG capture an older daemon cannot answer - i.e. the whole
verb set and the load-bearing semantics from [PROTOCOL.md](../PROTOCOL.md).
