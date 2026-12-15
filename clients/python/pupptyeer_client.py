"""Thin Python client for the pupptyeer daemon (NDJSON over a unix
socket). Standard library only.

    from pupptyeer_client import PupptyeerClient
    c = PupptyeerClient.connect(namespace="my-app")
    sid = c.new_session(command="bash")
    c.on_output(sid, lambda b: sys.stdout.buffer.write(b))
    c.attach(sid, cols=80, rows=24)
    c.write_pane(sid, "echo hi\\n")
"""
from __future__ import annotations

# Released version of this client, kept in step with the pupptyeer project
# release (see PROTOCOL.md / git tags).
__version__ = "0.12.0"

import base64
import json
import os
import socket
import threading
from dataclasses import dataclass, field
from typing import Callable, List, Optional

# The namespace a connection uses when none is given. Session identity is
# (namespace, id): ids are unique within a namespace but may repeat across
# namespaces. A client that never sets a namespace operates entirely here,
# matching pre-namespace behaviour.
DEFAULT_NAMESPACE = "default"


def default_socket_path() -> str:
    """Resolve the daemon socket the way the CLI and the other clients do:
    $PUPPTYEER_SOCK, else $XDG_RUNTIME_DIR/pupptyeer/daemon.sock, else
    $TMPDIR/pupptyeer-<uid>/daemon.sock (<uid> is the numeric uid on POSIX)."""
    sock = os.environ.get("PUPPTYEER_SOCK")
    if sock:
        return sock
    xdg = os.environ.get("XDG_RUNTIME_DIR")
    if xdg:
        return os.path.join(xdg, "pupptyeer", "daemon.sock")
    uid = str(os.getuid()) if hasattr(os, "getuid") else "shared"
    import tempfile
    return os.path.join(tempfile.gettempdir(), "pupptyeer-" + uid, "daemon.sock")


@dataclass
class SessionRef:
    """What create_session returns: the session id and the child's process id
    (0 when the daemon reports none)."""
    id: str
    pid: int


@dataclass
class Cursor:
    """Cursor position in a rendered capture; 0-based, col may equal cols."""
    row: int = 0
    col: int = 0
    visible: bool = False


@dataclass
class Screen:
    """The rendered visible terminal grid returned by capture_screen.
    lines holds exactly rows strings, each space-padded to cols."""
    cols: int = 0
    rows: int = 0
    lines: List[str] = field(default_factory=list)
    cursor: Cursor = field(default_factory=Cursor)
    alt_screen: bool = False


class SessionExited(RuntimeError):
    """Raised by attach for a session whose program has exited (within the
    daemon's exit retention window). A plain "session not found" error
    instead means the session is lost."""

    def __init__(self, session: str, exit_code: int, output: bytes = b""):
        super().__init__("session %s exited with code %d" % (session, exit_code))
        self.session = session
        self.exit_code = exit_code
        # The last bytes the program wrote (up to 64 KiB, possibly starting
        # mid UTF-8 or escape sequence); empty if none.
        self.output = output


class _ReplyError(RuntimeError):
    """An error reply, kept whole so attach can read its exit_code."""

    def __init__(self, reply: dict):
        super().__init__(reply.get("message", "error"))
        self.reply = reply


class PupptyeerClient:
    def __init__(self, sock: socket.socket, namespace: str = DEFAULT_NAMESPACE):
        self._sock = sock
        self.namespace = namespace or DEFAULT_NAMESPACE
        self._lock = threading.Lock()
        self._next_id = 0
        self._pending: dict[int, list] = {}  # id -> [Event, result]
        # output handlers keyed by (namespace, session)
        self._output_handlers: dict[tuple, list[Callable[[bytes], None]]] = {}
        self._event_handlers: list[Callable[[dict], None]] = []
        self._closed = False
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()

    @classmethod
    def connect(cls, socket_path: Optional[str] = None,
                namespace: Optional[str] = None) -> "PupptyeerClient":
        """Connect to the daemon. With no socket_path it resolves the default
        location (default_socket_path); on an unreachable daemon it raises ONE
        canonical, actionable error. It never spawns a daemon. namespace sets
        the connection's default namespace (per-call args override it)."""
        sock_path = socket_path or default_socket_path()
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            s.connect(sock_path)
        except OSError as e:
            s.close()
            raise ConnectionError(
                "no pupptyeer daemon at %s; install/start it "
                "(`pupptyeer daemon install`) or set PUPPTYEER_SOCK: %s"
                % (sock_path, e)
            ) from e
        return cls(s, namespace or DEFAULT_NAMESPACE)

    def _ns(self, namespace: Optional[str]) -> str:
        """Resolve a per-call namespace override against the connection default."""
        return namespace or self.namespace

    def _read_loop(self) -> None:
        buf = b""
        f = self._sock
        while True:
            try:
                chunk = f.recv(65536)
            except OSError:
                break
            if not chunk:
                break
            buf += chunk
            while b"\n" in buf:
                line, buf = buf.split(b"\n", 1)
                if not line:
                    continue
                try:
                    msg = json.loads(line)
                except json.JSONDecodeError:
                    continue
                self._route(msg)
        self._closed = True
        with self._lock:
            for slot in self._pending.values():
                slot[1] = {"type": "error", "message": "connection closed"}
                slot[0].set()
            self._pending.clear()

    def _route(self, msg: dict) -> None:
        mid = msg.get("id")
        if mid:
            with self._lock:
                slot = self._pending.pop(mid, None)
            if slot is not None:
                slot[1] = msg
                slot[0].set()
                return
        if msg.get("type") == "output":
            key = (self._ns(msg.get("namespace")), msg.get("session", ""))
            hs = self._output_handlers.get(key)
            if hs:
                data = base64.b64decode(msg.get("data", "") or "")
                # Copy so a handler that unsubscribes mid-dispatch is safe.
                for fn in list(hs):
                    fn(data)
        for fn in list(self._event_handlers):
            fn(msg)

    def _send(self, msg: dict) -> None:
        self._sock.sendall((json.dumps(msg) + "\n").encode())

    def _call(self, msg: dict, timeout: float = 5.0) -> dict:
        ev = threading.Event()
        slot = [ev, None]  # _route fills slot[1] then sets ev
        with self._lock:
            self._next_id += 1
            mid = self._next_id
            self._pending[mid] = slot
        msg["id"] = mid
        self._send(msg)
        if not ev.wait(timeout):
            raise TimeoutError("no reply for id %d" % mid)
        reply = slot[1] or {}
        if reply.get("type") == "error":
            raise _ReplyError(reply)
        return reply

    def on_output(self, session: str, fn: Callable[[bytes], None],
                  namespace: Optional[str] = None) -> Callable[[], None]:
        """Register fn for a session's live output. Multiple handlers per
        session are supported (they all fire). Returns a callable that
        unsubscribes this handler. Output is keyed by (namespace, session);
        namespace defaults to the connection's."""
        key = (self._ns(namespace), session)
        hs = self._output_handlers.setdefault(key, [])
        hs.append(fn)

        def off() -> None:
            cur = self._output_handlers.get(key)
            if cur is None:
                return
            try:
                cur.remove(fn)
            except ValueError:
                return
            if not cur:
                self._output_handlers.pop(key, None)

        return off

    def on_event(self, fn: Callable[[dict], None]) -> Callable[[], None]:
        """Register fn for all unsolicited messages. Returns a callable
        that unsubscribes this handler."""
        self._event_handlers.append(fn)

        def off() -> None:
            try:
                self._event_handlers.remove(fn)
            except ValueError:
                pass

        return off

    def new_session(self, command: str, args=None, cwd: str = "", env=None,
                    cols: int = 80, rows: int = 24, raw: bool = False,
                    requested_id: str = "", get_or_create: bool = False,
                    namespace: Optional[str] = None) -> str:
        return self.create_session(command, args, cwd, env, cols, rows, raw,
                                   requested_id, get_or_create, namespace).id

    def create_session(self, command: str, args=None, cwd: str = "", env=None,
                       cols: int = 80, rows: int = 24, raw: bool = False,
                       requested_id: str = "", get_or_create: bool = False,
                       namespace: Optional[str] = None) -> SessionRef:
        """new_session returning a SessionRef (session id and child pid)."""
        # raw=True creates a session with no terminal emulator on the daemon
        # (lower CPU/latency); rendered capture (capture_screen) is then
        # unavailable, raw capture_pane still works.
        # requested_id uses that string as the session id instead of a daemon
        # UUID; with get_or_create, an alive session already holding it is
        # returned as is (continuation) instead of erroring on the clash.
        # namespace selects the session's namespace (default: the connection's).
        r = self._call({"type": "new_session", "namespace": self._ns(namespace),
                         "command": command,
                         "args": args or [], "cwd": cwd, "env": env,
                         "cols": cols, "rows": rows, "raw": raw,
                         "requested_id": requested_id,
                         "get_or_create": get_or_create})
        return SessionRef(r.get("session", ""), r.get("pid", 0))

    def ensure_session(self, session_id: str, command: str, args=None,
                       cwd: str = "", env=None, cols: int = 80, rows: int = 24,
                       raw: bool = False, namespace: Optional[str] = None) -> bool:
        """Continue if alive, else create: if an alive session already holds
        session_id it is returned (False); otherwise a new session is spawned
        with that id (True). command/args/cwd/env/cols/rows are used only when a
        session is actually created."""
        ns = self._ns(namespace)
        for s in self.list_sessions(namespace=ns):
            if s.get("id") == session_id and s.get("alive"):
                return False
        self.new_session(command, args, cwd, env, cols, rows, raw,
                         requested_id=session_id, get_or_create=True,
                         namespace=ns)
        return True

    def list_sessions(self, namespace: Optional[str] = None,
                      all: bool = False) -> list:
        """List sessions in namespace (default: the connection's), or across
        every namespace with all=True."""
        msg = ({"type": "list_sessions", "all": True} if all
               else {"type": "list_sessions", "namespace": self._ns(namespace)})
        return self._call(msg).get("sessions") or []

    def attach(self, session: str, cols: int = 0, rows: int = 0,
               namespace: Optional[str] = None, output: bool = True) -> None:
        # output=False attaches without output: this connection still counts as
        # attached, votes on the size and hears exit and session_closed, but
        # gets no scrollback replay and no output frames.
        try:
            self._call({"type": "attach", "namespace": self._ns(namespace),
                        "session": session, "cols": cols, "rows": rows,
                        "output": output})
        except _ReplyError as e:
            if e.reply.get("exit_code") is not None:
                raise SessionExited(
                    session, e.reply["exit_code"],
                    base64.b64decode(e.reply.get("data", ""))) from None
            raise

    def detach(self, session: str, namespace: Optional[str] = None) -> None:
        self._send({"type": "detach", "namespace": self._ns(namespace),
                    "session": session})

    def write_pane(self, session: str, text, namespace: Optional[str] = None) -> None:
        data = text.encode() if isinstance(text, str) else bytes(text)
        self._send({"type": "write_pane", "namespace": self._ns(namespace),
                    "session": session,
                    "data": base64.b64encode(data).decode()})

    def capture_pane(self, session: str, settle_ms: int = 0,
                     timeout_ms: int = 0, namespace: Optional[str] = None) -> bytes:
        """Return the session's raw scrollback bytes. With settle_ms > 0,
        first waits for the screen to go quiet."""
        r = self._call({"type": "capture_pane", "namespace": self._ns(namespace),
                        "session": session,
                        "settle_ms": settle_ms, "timeout_ms": timeout_ms})
        return base64.b64decode(r.get("data", "") or "")

    def capture_screen_png(self, session: str, settle_ms: int = 0,
                           timeout_ms: int = 0, namespace: Optional[str] = None) -> bytes:
        """Return the rendered screen drawn as PNG bytes (fixed cell size).
        Errors on a raw session, like capture_screen. With settle_ms > 0,
        first waits for the screen to go quiet."""
        r = self._call({"type": "capture_pane", "namespace": self._ns(namespace),
                        "session": session,
                        "render": True, "format": "png", "settle_ms": settle_ms,
                        "timeout_ms": timeout_ms})
        # An older daemon ignores format and answers a rendered screen.
        if r.get("format") != "png" or not r.get("data"):
            raise RuntimeError("daemon does not support PNG capture")
        return base64.b64decode(r["data"])

    def capture_screen(self, session: str, settle_ms: int = 0,
                       timeout_ms: int = 0, namespace: Optional[str] = None) -> Screen:
        """Return the daemon's authoritative rendered screen (the visible
        grid, not scrollback). With settle_ms > 0, first waits for the
        screen to go quiet - the usual way to read a TUI after sending
        input."""
        r = self._call({"type": "capture_pane", "namespace": self._ns(namespace),
                        "session": session,
                        "render": True, "settle_ms": settle_ms,
                        "timeout_ms": timeout_ms})
        c = r.get("cursor") or {}
        # An omitted cursor means the daemon didn't report one; default it to
        # not-visible so callers treat an unknown cursor as untrustworthy rather
        # than as a real cursor parked at row 0 (matches the Go client, whose
        # nil/zero-value cursor is not visible).
        return Screen(
            cols=r.get("cols", 0),
            rows=r.get("rows", 0),
            lines=r.get("lines") or [],
            cursor=Cursor(row=c.get("row", 0), col=c.get("col", 0),
                          visible=c.get("visible", False)),
            alt_screen=bool(r.get("alt_screen", False)),
        )

    def resize(self, session: str, cols: int, rows: int,
               namespace: Optional[str] = None) -> None:
        self._send({"type": "resize", "namespace": self._ns(namespace),
                    "session": session, "cols": cols, "rows": rows})

    def kill(self, session: str, namespace: Optional[str] = None) -> None:
        self._call({"type": "kill", "namespace": self._ns(namespace),
                    "session": session})

    def gc(self, max_idle_seconds: int, namespace: Optional[str] = None,
           all: bool = False) -> list:
        """Reap sessions idle (no PTY input/output) for >= max_idle_seconds in
        namespace (default: the connection's) or across every namespace with
        all=True; returns the reaped SessionInfo dicts. max_idle_seconds <= 0
        reaps all (matching)."""
        msg = ({"type": "gc", "max_idle_seconds": max_idle_seconds, "all": True}
               if all else {"type": "gc", "max_idle_seconds": max_idle_seconds,
                            "namespace": self._ns(namespace)})
        return self._call(msg).get("sessions") or []

    def close(self) -> None:
        try:
            self._sock.close()
        except OSError:
            pass
