#!/usr/bin/env python3
"""Conformance runner (Python) - implements conformance/scenario.md."""
import json
import os
import socket
import struct
import sys
import tempfile
import threading
import time

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "clients", "python"))
from pupptyeer_client import PupptyeerClient, SessionExited  # noqa: E402


def fail(msg):
    print("FAIL[python] " + msg, file=sys.stderr)
    sys.exit(1)


sock = os.environ.get("PUPPTYEER_SOCK")
if not sock:
    fail("PUPPTYEER_SOCK not set")

marker = ("PY-%d" % time.time_ns()).encode()

c = PupptyeerClient.connect(sock)
sid = c.new_session(command="cat", cols=80, rows=24)
if not sid:
    fail("empty session id")

acc = bytearray()
c.on_output(sid, lambda b: acc.extend(b))
c.attach(sid, cols=80, rows=24)
c.write_pane(sid, marker + b"\n")

deadline = time.time() + 3.0
while time.time() < deadline and marker not in bytes(acc):
    time.sleep(0.04)
if marker not in bytes(acc):
    fail("marker not in live output")

if marker not in c.capture_pane(sid):
    fail("capture missing marker")

if not any(s["id"] == sid for s in c.list_sessions()):
    fail("session not listed")

c.detach(sid)

# reattach with a second connection → scrollback replay
b = PupptyeerClient.connect(sock)
racc = bytearray()
b.on_output(sid, lambda x: racc.extend(x))
b.attach(sid, cols=80, rows=24)
deadline = time.time() + 3.0
while time.time() < deadline and marker not in bytes(racc):
    time.sleep(0.04)
if marker not in bytes(racc):
    fail("scrollback replay missing marker")

b.kill(sid)
deadline = time.time() + 2.0
gone = False
while time.time() < deadline:
    if not any(s["id"] == sid for s in c.list_sessions()):
        gone = True
        break
    time.sleep(0.04)
if not gone:
    fail("session still listed after kill")

# rendered capture + settle: a cursor-positioned layout that naive ANSI
# stripping would collapse to "AB".
sid3 = c.new_session(command="sh", args=["-c", "printf 'A\\033[1;10HB'; sleep 2"],
                     cols=80, rows=24)
scr = c.capture_screen(sid3, settle_ms=200, timeout_ms=2000)
if scr.cols != 80 or scr.rows != 24:
    fail("render dims %dx%d" % (scr.cols, scr.rows))
if len(scr.lines) != 24:
    fail("render line count %d" % len(scr.lines))
if scr.lines[0][:10] != "A        B":
    fail("render line0 not cursor-positioned: %r" % scr.lines[0][:12])
c.kill(sid3)

# gc: a fresh session reaped by gc(0) (reap all idle sessions).
sid2 = c.new_session(command="cat", cols=80, rows=24)
reaped = c.gc(0)
if not any(s["id"] == sid2 for s in reaped):
    fail("gc did not report reaping the session")
deadline = time.time() + 2.0
gone = False
while time.time() < deadline:
    if not any(s["id"] == sid2 for s in c.list_sessions()):
        gone = True
        break
    time.sleep(0.04)
if not gone:
    fail("session still listed after gc")

# raw session: no terminal emulator; raw=true is reflected in SessionInfo.
sidr = c.new_session(command="cat", cols=80, rows=24, raw=True)
if not sidr:
    fail("empty raw session id")
infor = next((s for s in c.list_sessions() if s["id"] == sidr), None)
if infor is None:
    fail("raw session not listed")
if not infor.get("raw"):
    fail("raw session not flagged raw in list_sessions")
c.kill(sidr)

# caller-supplied id: requested_id becomes the session id; a second create with
# get_or_create continues it; a clash without get_or_create errors.
want_id = "conf-" + marker.decode()
sid5 = c.new_session(command="cat", cols=80, rows=24, requested_id=want_id)
if sid5 != want_id:
    fail("requested_id not honoured: got %r want %r" % (sid5, want_id))
again = c.new_session(command="cat", cols=80, rows=24, requested_id=want_id,
                      get_or_create=True)
if again != want_id:
    fail("get_or_create did not continue: got %r want %r" % (again, want_id))
clashed = False
try:
    c.new_session(command="cat", cols=80, rows=24, requested_id=want_id)
except Exception:
    clashed = True
if not clashed:
    fail("clash without get_or_create did not error")
c.kill(sid5)

# namespaces: identity is (namespace, id). The same id in two namespaces is not
# a collision; ops in one namespace cannot see or touch another's.
m = marker.decode()
ns_a = "nsA-" + m
ns_b = "nsB-" + m
dup = "dup-" + m
got_a = c.new_session(command="cat", cols=80, rows=24, requested_id=dup, namespace=ns_a)
if got_a != dup:
    fail("nsA id = %r want %r" % (got_a, dup))
got_b = c.new_session(command="cat", cols=80, rows=24, requested_id=dup, namespace=ns_b)
if got_b != dup:
    fail("nsB id = %r want %r (same id different namespace must not collide)" % (got_b, dup))
for ns in (ns_a, ns_b):
    ss = c.list_sessions(namespace=ns)
    if not any(s["id"] == dup for s in ss):
        fail("namespace %s list missing %s" % (ns, dup))
    if any(s.get("namespace") != ns for s in ss):
        fail("list_sessions(%s) returned a foreign namespace" % ns)
c.kill(dup, namespace=ns_a)
deadline = time.time() + 2.0
gone = False
while time.time() < deadline:
    if not any(s["id"] == dup for s in c.list_sessions(namespace=ns_a)):
        gone = True
        break
    time.sleep(0.04)
if not gone:
    fail("dup still in nsA after kill")
if not any(s["id"] == dup for s in c.list_sessions(namespace=ns_b)):
    fail("killing dup in nsA also removed it from nsB (namespace isolation broken)")
def_id = "def-" + m
c.new_session(command="cat", cols=80, rows=24, requested_id=def_id)
if not any(s["id"] == def_id for s in c.list_sessions()):
    fail("default session not in default list")
if any(s["id"] == def_id for s in c.list_sessions(namespace=ns_b)):
    fail("default session leaked into nsB list")
c.kill(dup, namespace=ns_b)
c.kill(def_id)

# exited vs lost: an exited program's code is kept for a later attach; a
# killed session is simply not found.
ex_id = "exit-" + marker.decode()
c.new_session(command="sh", args=["-c", "echo exitout-%s; exit 7" % marker.decode()], cols=80, rows=24,
                  requested_id=ex_id)
deadline = time.time() + 2
while time.time() < deadline and any(s["id"] == ex_id for s in c.list_sessions()):
    time.sleep(0.04)
try:
    c.attach(ex_id)
    fail("attach to an exited session succeeded")
except SessionExited as e:
    if e.exit_code != 7:
        fail("exited session code %d, want 7" % e.exit_code)
    want_out = b"exitout-" + marker + b"\r\n"
    if e.output != want_out:
        fail("exited session output %r, want %r" % (e.output, want_out))
try:
    c.attach(sid)
    fail("attach to a killed session succeeded")
except SessionExited:
    fail("a killed session reported an exit")
except RuntimeError as e:
    if "not found" not in str(e):
        fail("attach to a killed session: %s" % e)

# PNG capture: a red-background cell renders to a real image, wider than tall at 80x24.
id_png = c.new_session(command="sh", args=["-c", "printf '\\033[41mX\\033[0m'; sleep 2"],
                       cols=80, rows=24)
png = c.capture_screen_png(id_png, settle_ms=200, timeout_ms=2000)
if len(png) < 24 or not png.startswith(b"\x89PNG\r\n\x1a\n"):
    fail("PNG capture does not start with the PNG signature")
png_w, png_h = struct.unpack(">II", png[16:24])
if png_w == 0 or png_h == 0 or png_w <= png_h:
    fail("PNG size %dx%d, want width > height > 0" % (png_w, png_h))
c.kill(id_png)

# A daemon that predates PNG capture ignores `format` and answers a plain rendered screen:
# the client must refuse it, not return an empty image.
old_dir = tempfile.mkdtemp()
old_path = os.path.join(old_dir, "old.sock")
old_srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
old_srv.bind(old_path)
old_srv.listen(1)


def old_daemon():
    conn, _ = old_srv.accept()
    f = conn.makefile("rwb")
    for line in f:
        req = json.loads(line)
        reply = {"type": "capture", "id": req["id"], "session": req.get("session", ""),
                 "cols": 2, "rows": 1, "lines": ["hi"]}
        f.write((json.dumps(reply) + "\n").encode())
        f.flush()


threading.Thread(target=old_daemon, daemon=True).start()
old = PupptyeerClient.connect(old_path)
try:
    old.capture_screen_png("s")
    fail("PNG capture from a daemon without PNG support succeeded")
except RuntimeError as e:
    if "does not support PNG capture" not in str(e):
        fail("PNG capture from an old daemon: %s" % e)
old.close()
old_srv.close()
os.unlink(old_path)
os.rmdir(old_dir)

# child pid
ref_p = c.create_session("cat")
if not ref_p.pid > 0:
    fail("create pid = %r, want > 0" % ref_p.pid)
listed_p = [s for s in c.list_sessions() if s["id"] == ref_p.id]
if not listed_p or listed_p[0].get("pid") != ref_p.pid:
    fail("listed pid %r, create pid %r" % (listed_p, ref_p.pid))
again2 = c.create_session("cat", requested_id=ref_p.id, get_or_create=True)
if again2 != ref_p:
    fail("get_or_create pid %r, want %r" % (again2, ref_p))
c.kill(ref_p.id)

# attach without output
idq = c.new_session(command="cat", cols=80, rows=24)
w = PupptyeerClient.connect(sock)
wacc = bytearray()
w.on_output(idq, lambda d: wacc.extend(d))
w.attach(idq, cols=80, rows=24)
w.write_pane(idq, marker + b"-1\n")


def wait_until(cond, secs):
    end = time.time() + secs
    while time.time() < end and not cond():
        time.sleep(0.02)
    return cond()


if not wait_until(lambda: marker + b"-1" in bytes(wacc), 3.0):
    fail("w did not hear the first marker")
v = PupptyeerClient.connect(sock)
v_types = {}
v_exit = []


def on_v(m):
    v_types[m["type"]] = v_types.get(m["type"], 0) + 1
    if m["type"] == "exit":
        v_exit.append(m.get("exit_code"))


v.on_event(on_v)
v.attach(idq, cols=40, rows=10, output=False)
if not wait_until(lambda: v_types.get("scrollback_end"), 3.0):
    fail("v got no scrollback_end")
w.write_pane(idq, marker + b"-2\n")
if not wait_until(lambda: marker + b"-2" in bytes(wacc), 3.0):
    fail("w did not hear the second marker")
time.sleep(0.3)
if v_types.get("output"):
    fail("output-less attach received %d output frames" % v_types["output"])
listed_q = [s for s in c.list_sessions() if s["id"] == idq]
if not listed_q or listed_q[0]["attached"] != 2:
    fail("attached = %r, want 2" % listed_q)
scr_q = c.capture_screen(idq, settle_ms=200, timeout_ms=2000)
if (scr_q.cols, scr_q.rows) != (40, 10):
    fail("capture after output-less attach %dx%d, want 40x10" % (scr_q.cols, scr_q.rows))
v.resize(idq, 30, 8)
time.sleep(0.2)
scr_q = c.capture_screen(idq, settle_ms=200, timeout_ms=2000)
if (scr_q.cols, scr_q.rows) != (30, 8):
    fail("capture after output-less resize %dx%d, want 30x8" % (scr_q.cols, scr_q.rows))
ide = c.new_session(command="sh", args=["-c", "sleep 1; exit 3"], cols=80, rows=24)
v.attach(ide, output=False)
if not wait_until(lambda: v_types.get("session_closed"), 5.0):
    fail("output-less attach did not hear session_closed")
if v_exit != [3]:
    fail("output-less attach heard exit %r, want [3]" % v_exit)
c.kill(idq)
v.close()
w.close()

c.close()
b.close()
print("OK python")
