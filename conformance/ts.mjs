// Conformance runner (TypeScript/Node) - implements conformance/scenario.md.
import { PupptyeerClient, SessionExitedError } from "../clients/typescript/index.mjs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import fs from "node:fs";

const sock = process.env.PUPPTYEER_SOCK;
function fail(msg) { console.error("FAIL[ts] " + msg); process.exit(1); }
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
if (!sock) fail("PUPPTYEER_SOCK not set");

const marker = "TS-" + process.hrtime.bigint();

const c = await PupptyeerClient.connect(sock);
const id = await c.newSession({ command: "cat", cols: 80, rows: 24 });
if (!id) fail("empty session id");

let acc = Buffer.alloc(0);
c.onOutput(id, (b) => { acc = Buffer.concat([acc, b]); });
await c.attach(id, { cols: 80, rows: 24 });
c.writePane(id, marker + "\n");

let deadline = Date.now() + 3000;
while (Date.now() < deadline && !acc.includes(marker)) await sleep(40);
if (!acc.toString().includes(marker)) fail("marker not in live output");

const cap = await c.capturePane(id);
if (!cap.toString().includes(marker)) fail("capture missing marker");

const sessions = await c.listSessions();
if (!sessions.find((s) => s.id === id)) fail("session not listed");

c.detach(id);

// reattach with a second connection → scrollback replay
const b = await PupptyeerClient.connect(sock);
let racc = Buffer.alloc(0);
b.onOutput(id, (buf) => { racc = Buffer.concat([racc, buf]); });
await b.attach(id, { cols: 80, rows: 24 });
deadline = Date.now() + 3000;
while (Date.now() < deadline && !racc.includes(marker)) await sleep(40);
if (!racc.toString().includes(marker)) fail("scrollback replay missing marker");

await b.kill(id);
deadline = Date.now() + 2000;
let gone = false;
while (Date.now() < deadline) {
  const ss = await c.listSessions();
  if (!ss.find((s) => s.id === id)) { gone = true; break; }
  await sleep(40);
}
if (!gone) fail("session still listed after kill");

// rendered capture + settle: a cursor-positioned layout that naive ANSI
// stripping would collapse to "AB".
const id3 = await c.newSession({ command: "sh", args: ["-c", "printf 'A\\033[1;10HB'; sleep 2"], cols: 80, rows: 24 });
const scr = await c.captureScreen(id3, { settleMs: 200, timeoutMs: 2000 });
if (scr.cols !== 80 || scr.rows !== 24) fail(`render dims ${scr.cols}x${scr.rows}`);
if (scr.lines.length !== 24) fail(`render line count ${scr.lines.length}`);
if (scr.lines[0].slice(0, 10) !== "A        B") fail(`render line0 not cursor-positioned: ${JSON.stringify(scr.lines[0].slice(0, 12))}`);
await c.kill(id3);

// gc: a fresh session reaped by gc(0) (reap all idle sessions).
const id2 = await c.newSession({ command: "cat", cols: 80, rows: 24 });
const reaped = await c.gc(0);
if (!reaped.find((s) => s.id === id2)) fail("gc did not report reaping the session");
deadline = Date.now() + 2000;
gone = false;
while (Date.now() < deadline) {
  const ss = await c.listSessions();
  if (!ss.find((s) => s.id === id2)) { gone = true; break; }
  await sleep(40);
}
if (!gone) fail("session still listed after gc");

// raw session: no terminal emulator; raw=true is reflected in SessionInfo.
const idr = await c.newSession({ command: "cat", cols: 80, rows: 24, raw: true });
if (!idr) fail("empty raw session id");
const infor = (await c.listSessions()).find((s) => s.id === idr);
if (!infor) fail("raw session not listed");
if (!infor.raw) fail("raw session not flagged raw in list_sessions");
await c.kill(idr);

// caller-supplied id: requested_id becomes the session id; a second create with
// get_or_create continues it; a clash without get_or_create errors.
const wantId = "conf-" + marker;
const id5 = await c.newSession({ command: "cat", cols: 80, rows: 24, requestedId: wantId });
if (id5 !== wantId) fail(`requested_id not honoured: got ${id5} want ${wantId}`);
const again = await c.newSession({ command: "cat", cols: 80, rows: 24, requestedId: wantId, getOrCreate: true });
if (again !== wantId) fail(`get_or_create did not continue: got ${again} want ${wantId}`);
let clashed = false;
try { await c.newSession({ command: "cat", cols: 80, rows: 24, requestedId: wantId }); }
catch { clashed = true; }
if (!clashed) fail("clash without get_or_create did not error");
await c.kill(id5);

// namespaces: identity is (namespace, id). The same id in two namespaces is not
// a collision; ops in one namespace cannot see or touch another's.
const nsA = "nsA-" + marker;
const nsB = "nsB-" + marker;
const dup = "dup-" + marker;
const gotA = await c.newSession({ command: "cat", cols: 80, rows: 24, requestedId: dup, namespace: nsA });
if (gotA !== dup) fail(`nsA id = ${gotA} want ${dup}`);
const gotB = await c.newSession({ command: "cat", cols: 80, rows: 24, requestedId: dup, namespace: nsB });
if (gotB !== dup) fail(`nsB id = ${gotB} want ${dup} (same id different namespace must not collide)`);
for (const ns of [nsA, nsB]) {
  const ss = await c.listSessions({ namespace: ns });
  if (!ss.find((s) => s.id === dup)) fail(`namespace ${ns} list missing ${dup}`);
  if (ss.some((s) => s.namespace !== ns)) fail(`list_sessions(${ns}) returned a foreign namespace`);
}
await c.kill(dup, { namespace: nsA });
deadline = Date.now() + 2000;
gone = false;
while (Date.now() < deadline) {
  const ss = await c.listSessions({ namespace: nsA });
  if (!ss.find((s) => s.id === dup)) { gone = true; break; }
  await sleep(40);
}
if (!gone) fail("dup still in nsA after kill");
if (!(await c.listSessions({ namespace: nsB })).find((s) => s.id === dup))
  fail("killing dup in nsA also removed it from nsB (namespace isolation broken)");
const defId = "def-" + marker;
await c.newSession({ command: "cat", cols: 80, rows: 24, requestedId: defId });
if (!(await c.listSessions()).find((s) => s.id === defId)) fail("default session not in default list");
if ((await c.listSessions({ namespace: nsB })).find((s) => s.id === defId))
  fail("default session leaked into nsB list");
await c.kill(dup, { namespace: nsB });
await c.kill(defId);

// exited vs lost: an exited program's code is kept for a later attach; a
// killed session is simply not found.
const exId = "exit-" + marker;
await c.newSession({ command: "sh", args: ["-c", `echo exitout-${marker}; exit 7`], cols: 80, rows: 24, requestedId: exId });
deadline = Date.now() + 2000;
while (Date.now() < deadline && (await c.listSessions()).find((s) => s.id === exId)) await sleep(40);
let exErr = null;
try { await c.attach(exId); } catch (e) { exErr = e; }
if (!(exErr instanceof SessionExitedError)) fail(`attach to an exited session: ${exErr}`);
if (exErr.exitCode !== 7) fail(`exited session code ${exErr.exitCode}, want 7`);
if (exErr.output.toString() !== `exitout-${marker}\r\n`) fail(`exited session output ${JSON.stringify(exErr.output.toString())}`);
let lostErr = null;
try { await c.attach(id); } catch (e) { lostErr = e; }
if (!lostErr || lostErr instanceof SessionExitedError || !String(lostErr.message).includes("not found"))
  fail(`attach to a killed session: ${lostErr}`);

// PNG capture: a red-background cell renders to a real image, wider than tall at 80x24.
const idPng = await c.newSession({ command: "sh", args: ["-c", "printf '\\033[41mX\\033[0m'; sleep 2"], cols: 80, rows: 24 });
const png = await c.captureScreenPng(idPng, { settleMs: 200, timeoutMs: 2000 });
if (png.length < 24 || !png.subarray(0, 8).equals(Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])))
  fail("PNG capture does not start with the PNG signature");
const pngW = png.readUInt32BE(16), pngH = png.readUInt32BE(20);
if (pngW === 0 || pngH === 0 || pngW <= pngH) fail(`PNG size ${pngW}x${pngH}, want width > height > 0`);
await c.kill(idPng);

// A daemon that predates PNG capture ignores `format` and answers a plain rendered screen:
// the client must refuse it, not return an empty image.
const oldDir = fs.mkdtempSync(path.join(os.tmpdir(), "pupptyeer-old-"));
const oldPath = path.join(oldDir, "old.sock");
const oldSrv = net.createServer((conn) => {
  let buf = "";
  conn.on("data", (d) => {
    buf += d.toString();
    let i;
    while ((i = buf.indexOf("\n")) >= 0) {
      const req = JSON.parse(buf.slice(0, i));
      buf = buf.slice(i + 1);
      conn.write(JSON.stringify({ type: "capture", id: req.id, session: req.session || "", cols: 2, rows: 1, lines: ["hi"] }) + "\n");
    }
  });
});
await new Promise((r) => oldSrv.listen(oldPath, r));
const old = await PupptyeerClient.connect(oldPath);
let oldErr = null;
try { await old.captureScreenPng("s"); } catch (e) { oldErr = e; }
if (!oldErr || !String(oldErr.message).includes("does not support PNG capture"))
  fail(`PNG capture from a daemon without PNG support: ${oldErr}`);
old.close();
oldSrv.close();
fs.rmSync(oldDir, { recursive: true, force: true });

// child pid
const refP = await c.createSession({ command: "cat", cols: 80, rows: 24 });
if (!(refP.pid > 0)) fail(`create pid = ${refP.pid}, want > 0`);
const listedP = (await c.listSessions()).find((s) => s.id === refP.id);
if (!listedP || listedP.pid !== refP.pid) fail(`listed pid ${listedP && listedP.pid}, create pid ${refP.pid}`);
const again2 = await c.createSession({ command: "cat", requestedId: refP.id, getOrCreate: true });
if (again2.id !== refP.id || again2.pid !== refP.pid) fail(`get_or_create pid ${again2.pid}, want ${refP.pid}`);
await c.kill(refP.id);

// attach without output
const idq = await c.newSession({ command: "cat", cols: 80, rows: 24 });
const w = await PupptyeerClient.connect(sock);
let wacc = "";
w.onOutput(idq, (buf) => { wacc += buf.toString(); });
await w.attach(idq, { cols: 80, rows: 24 });
w.writePane(idq, marker + "-1\n");
deadline = Date.now() + 3000;
while (Date.now() < deadline && !wacc.includes(marker + "-1")) await sleep(40);
if (!wacc.includes(marker + "-1")) fail("w did not hear the first marker");
const v = await PupptyeerClient.connect(sock);
const vTypes = {};
let vExit = -1;
v.onEvent((m) => {
  vTypes[m.type] = (vTypes[m.type] || 0) + 1;
  if (m.type === "exit") vExit = m.exit_code;
});
const waitV = async (type, ms) => {
  const end = Date.now() + ms;
  while (Date.now() < end && !vTypes[type]) await sleep(20);
  return !!vTypes[type];
};
await v.attach(idq, { cols: 40, rows: 10, output: false });
if (!(await waitV("scrollback_end", 3000))) fail("v got no scrollback_end");
w.writePane(idq, marker + "-2\n");
deadline = Date.now() + 3000;
while (Date.now() < deadline && !wacc.includes(marker + "-2")) await sleep(40);
if (!wacc.includes(marker + "-2")) fail("w did not hear the second marker");
await sleep(300);
if (vTypes.output) fail(`output-less attach received ${vTypes.output} output frames`);
const listedQ = (await c.listSessions()).find((s) => s.id === idq);
if (!listedQ || listedQ.attached !== 2) fail(`attached = ${listedQ && listedQ.attached}, want 2`);
let scrQ = await c.captureScreen(idq, { settleMs: 200, timeoutMs: 2000 });
if (scrQ.cols !== 40 || scrQ.rows !== 10) fail(`capture after output-less attach ${scrQ.cols}x${scrQ.rows}, want 40x10`);
v.resize(idq, 30, 8);
await sleep(200);
scrQ = await c.captureScreen(idq, { settleMs: 200, timeoutMs: 2000 });
if (scrQ.cols !== 30 || scrQ.rows !== 8) fail(`capture after output-less resize ${scrQ.cols}x${scrQ.rows}, want 30x8`);
const ide = await c.newSession({ command: "sh", args: ["-c", "sleep 1; exit 3"], cols: 80, rows: 24 });
await v.attach(ide, { output: false });
if (!(await waitV("session_closed", 5000))) fail("output-less attach did not hear session_closed");
if (vExit !== 3) fail(`output-less attach heard exit ${vExit}, want 3`);
await c.kill(idq);
v.close();
w.close();

c.close();
b.close();
console.log("OK ts");
process.exit(0);
