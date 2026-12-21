// End-to-end test for what a phone does to muxdeck: it throws the app out of
// memory, drops sockets in the background and wakes up on a network that is
// not there yet. A sandboxed daemon (own HOME and tmux server, spare port)
// sits behind a small proxy that can refuse or swallow connections, and
// headless Chrome plays the phone.
//
// Usage: MUXDECK_BIN=/path/to/muxdeck node mobile.test.mjs
// (default binary path: ../../muxdeck; PUPPETEER_EXECUTABLE_PATH picks the
// browser). With MUXDECK_OLD_BIN, a build with other web files, it starts on
// that one and updates to the first.

import { spawn, execFileSync } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import net from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import puppeteer from "puppeteer";

const here = dirname(fileURLToPath(import.meta.url));
const bin = resolve(process.env.MUXDECK_BIN || join(here, "..", "..", "muxdeck"));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

let passed = 0;
const failures = [];
function assert(name, cond, detail = "") {
  if (cond) passed++;
  else failures.push(name);
  console.log(`${cond ? "  ok" : "FAIL"} ${name}${detail !== "" ? ` — ${detail}` : ""}`);
}

const home = await mkdtemp(join(tmpdir(), "muxdeck-mobile-"));
const env = { ...process.env, HOME: home, TMUX_TMPDIR: home, XDG_CONFIG_HOME: join(home, ".config") };
for (const k of Object.keys(env)) if (/^(TMUX|TMUX_PANE|MUXDECK_.*)$/.test(k)) delete env[k];
const tmux = (...a) => execFileSync("tmux", ["-f", "/dev/null", ...a], { env });
const sent = join(home, "sent.txt");

// --- the network: up, refusing, or swallowing everything

const net_ = { mode: "up", bytes: 0, conns: new Set() };
let port;
const daemonPort = await new Promise((r) => {
  const s = net.createServer().listen(0, "127.0.0.1", () => { const p = s.address().port; s.close(() => r(p)); });
});
const proxy = net.createServer((c) => {
  c.on("error", () => {});
  if (net_.mode === "refuse") { c.destroy(); return; }
  const conn = { c, dead: net_.mode === "swallow", up: null };
  net_.conns.add(conn);
  c.on("close", () => { net_.conns.delete(conn); conn.up?.destroy(); });
  if (conn.dead) { c.resume(); return; }
  const up = (conn.up = net.connect(daemonPort, "127.0.0.1"));
  up.on("error", () => c.destroy());
  up.on("close", () => { if (!conn.dead) c.destroy(); });
  c.on("data", (d) => { if (!conn.dead) up.write(d); });
  up.on("data", (d) => { if (!conn.dead) { net_.bytes += d.length; c.write(d); } });
});
await new Promise((r) => proxy.listen(0, "127.0.0.1", r));
port = proxy.address().port;
const dropAll = () => { for (const x of net_.conns) x.c.destroy(); };
const killQuietly = () => { for (const x of net_.conns) x.dead = true; }; // no close: a zombie

// --- daemon and page

tmux("new-session", "-d", "-s", "work", "-x", "50", "-y", "30", `${process.execPath} ${join(here, "agent.mjs")} ${sent}`);
tmux("new-session", "-d", "-s", "other", "-x", "50", "-y", "30", "sh");
const startDaemon = async (b) => {
  const d = spawn(b, ["-addr", `127.0.0.1:${daemonPort}`], { env, stdio: "ignore" });
  for (let i = 0; i < 100; i++) {
    try { await fetch(`http://127.0.0.1:${daemonPort}/api/version`); return d; } catch { await sleep(50); }
  }
  throw new Error("the daemon does not start");
};
const daemons = [await startDaemon(process.env.MUXDECK_OLD_BIN || bin)];
const stopDaemon = (d) => new Promise((r) => { d.on("exit", r); d.kill(); });

const browser = await puppeteer.launch({ args: ["--no-sandbox"] });
const phone = { viewport: { width: 380, height: 780, deviceScaleFactor: 2, isMobile: true, hasTouch: true }, userAgent: "Mozilla/5.0 (Linux; Android 16) Chrome/140 Mobile" };
const url = `http://127.0.0.1:${port}/`;
async function open(path = "", wait = "load") {
  const page = await browser.newPage();
  await page.emulate(phone);
  page.on("pageerror", (e) => assert("no script errors", false, e.message));
  // Visibility is the page's own; tests set it through __hide / __show.
  await page.evaluateOnNewDocument(() => {
    let hidden = false, off = 0;
    const now = Date.now.bind(Date);
    Date.now = () => now() + off;
    Object.defineProperty(document, "hidden", { get: () => hidden });
    window.__hide = () => { hidden = true; document.dispatchEvent(new Event("visibilitychange")); };
    window.__show = (away) => { off += away; hidden = false; document.dispatchEvent(new Event("visibilitychange")); };
  });
  await page.goto(url + path, { waitUntil: wait, timeout: 10000 });
  return page;
}
const state = (page) => page.evaluate(() => {
  const p = panes[0], b = p.term?.buffer.active;
  let text = "";
  for (let i = 0; b && i < p.term.rows; i++) text += `${b.getLine(b.baseY + i)?.translateToString(true) || ""}\n`;
  return { session: p.session, open: p.ws?.readyState === 1, text, msg: p.el.querySelector(".pane-msg").textContent };
});
// Milliseconds until the pane shows the session over a live socket.
async function untilLive(page, name, limit = 10000) {
  const t = Date.now();
  while (Date.now() - t < limit) {
    const s = await state(page).catch(() => null);
    if (s?.session === name && s.open && (name !== "work" || s.text.includes("run the tests"))) return Date.now() - t;
    await sleep(15);
  }
  return Infinity;
}
const within = (name, ms, max) => assert(name, ms <= max, `${ms} ms (max ${max})`);

// Also when the test is interrupted: a tmux server and a daemon would stay.
let cleaned = false;
async function cleanup() {
  if (cleaned) return;
  cleaned = true;
  try { tmux("kill-server"); } catch {}
  for (const d of daemons) await stopDaemon(d);
  await browser.close();
  proxy.close();
  await rm(home, { recursive: true, force: true, maxRetries: 5 });
}
for (const sig of ["SIGINT", "SIGTERM"]) process.on(sig, () => cleanup().finally(() => process.exit(1)));

try {
  // --- an update of the daemon reaches an open page
  if (process.env.MUXDECK_OLD_BIN) {
    console.log("update");
    let page = await open("#work");
    await untilLive(page, "work");
    await page.waitForFunction(() => navigator.serviceWorker.controller, { timeout: 5000 });
    const old = await page.evaluate(() => caches.keys());
    await stopDaemon(daemons.pop());
    daemons.push(await startDaemon(bin));
    await page.evaluate(() => navigator.serviceWorker.getRegistration().then((r) => r.update()));
    const swapped = await page.waitForFunction(async (o) => {
      const k = await caches.keys();
      return k.length === 1 && !o.includes(k[0]);
    }, { timeout: 8000 }, old).then(() => true, () => false);
    assert("a new build replaces the cached one", swapped, old.join());
    // Only a build that has this itself: the one before did not.
    if (await page.evaluate(() => typeof loadUpdate === "function")) {
      await page.waitForFunction(() => !document.querySelector("#update-offer").hidden, { timeout: 2000 }).catch(() => {});
      assert("an open page offers it", await page.evaluate(() => !document.querySelector("#update-offer").hidden));
      await untilLive(page, "work");
      const reloaded = page.waitForNavigation({ timeout: 4000 }).then(() => true, () => false);
      await page.evaluate(() => { __hide(); __show(60000); });
      assert("and loads it on the return to the app", await reloaded);
      within("with the session back", await untilLive(page, "work"), 1500);
    }
    await page.close();
  }

  console.log("cold start");
  let page = await open("#work");
  within("a session in the hash attaches", await untilLive(page, "work"), 1500);
  await page.waitForFunction(() => navigator.serviceWorker.controller, { timeout: 5000 });
  await sleep(300);
  await page.close();

  net_.bytes = 0;
  page = await open();
  within("the bare start URL brings the last session back", await untilLive(page, "work"), 1500);
  assert("without loading the app again", net_.bytes < 60000, `${Math.round(net_.bytes / 1000)} kB`);
  await page.close();

  net_.mode = "swallow";
  let t = Date.now();
  page = await open("", "domcontentloaded").catch(() => null);
  assert("the app starts while the network hangs", !!page && (await page.evaluate(() => panes[0].session)) === "work", `${Date.now() - t} ms`);
  net_.mode = "up";
  if (page) within("and connects once it works", await untilLive(page, "work"), 3500);
  await page?.close();
  page = await open();
  await untilLive(page, "work");

  console.log("back from the background");
  // What the logs of a real phone show: the socket is gone, and the network
  // refuses everything for the first moment.
  const away = async (ms, during) => {
    await page.evaluate(() => __hide());
    await during();
    await page.evaluate((m) => { panes[0].term.write("\x1bc"); __show(m); }, ms);
  };
  await away(600000, async () => { dropAll(); net_.mode = "refuse"; await sleep(200); });
  setTimeout(() => { net_.mode = "up"; }, 250);
  within("network refuses for 0.25 s", await untilLive(page, "work"), 800);

  await away(600000, async () => { dropAll(); net_.mode = "refuse"; await sleep(200); });
  setTimeout(() => { net_.mode = "up"; }, 2000);
  within("network refuses for 2 s", (await untilLive(page, "work")) - 2000, 900);

  await away(600000, async () => { dropAll(); net_.mode = "swallow"; await sleep(200); });
  setTimeout(() => { net_.mode = "up"; }, 3000);
  within("network hangs for 3 s", (await untilLive(page, "work")) - 3000, 1300);

  // Reachable, but attaching keeps failing: that has to back off.
  await page.evaluate(() => {
    window.__made = 0;
    window.__WS = WebSocket;
    window.WebSocket = class { constructor() { window.__made++; this.readyState = 0; setTimeout(() => { this.readyState = 3; this.onclose?.({ code: 1006 }); }, 5); } close() {} };
    Object.assign(window.WebSocket, { CONNECTING: 0, OPEN: 1, CLOSED: 3 });
    panes[0].forceReconnect();
  });
  await sleep(4000);
  const tries = await page.evaluate(() => { window.WebSocket = __WS; panes[0].reconnectNow(); return __made; });
  assert("a failing attach is not hammered", tries <= 12, `${tries} tries in 4 s`);
  await untilLive(page, "work");

  await sleep(500);
  const before = await page.evaluate(() => panes[0].connectStarted);
  await page.evaluate(() => { __hide(); __show(20000); });
  await sleep(1600);
  assert("a socket that still works is kept", before === await page.evaluate(() => panes[0].connectStarted));

  await page.evaluate(() => __hide());
  killQuietly();
  await page.evaluate(() => { panes[0].term.write("\x1bc"); __show(5000); });
  within("a dead socket that looks open is replaced", await untilLive(page, "work"), 2500);

  await page.evaluate(() => {
    window.__made = 0;
    const W = WebSocket;
    window.WebSocket = class extends W { constructor(...a) { super(...a); window.__made++; } };
    for (let i = 0; i < 5; i++) networkMoved("test");
  });
  await sleep(1200);
  assert("a burst of network changes makes one new connection", (await page.evaluate(() => __made)) === 1, await page.evaluate(() => __made));

  console.log("typing");
  await page.evaluate(() => __hide());
  dropAll(); net_.mode = "refuse"; await sleep(100);
  await page.evaluate(() => { __show(60000); panes[0].send("abc"); });
  await sleep(300); net_.mode = "up";
  await untilLive(page, "other", 1); await sleep(1500);
  assert("what is typed while reconnecting arrives", (await state(page)).text.includes("abc"));
  tmux("send-keys", "-t", "work", "Enter");
  await page.waitForFunction(() => !document.querySelector(".suggest").hidden, { timeout: 3000 }).catch(() => {});

  console.log("suggestions");
  const box = () => page.evaluate(() => {
    const s = document.querySelector(".suggest");
    if (s.hidden) return null;
    const r = s.getBoundingClientRect(), scr = panes[0].term.element.querySelector(".xterm-screen").getBoundingClientRect();
    const row = scr.height / panes[0].term.rows;
    return { bottom: r.bottom, right: r.right, input: scr.top + panes[0].term.buffer.active.cursorY * row, w: innerWidth };
  });
  let r = await box();
  assert("the buttons show next to a suggestion", !!r);
  assert("and leave it readable", r && r.bottom <= r.input && r.right <= r.w, JSON.stringify(r));
  if (process.env.SHOT) await page.screenshot({ path: process.env.SHOT });
  const lines = async () => (await readFile(sent, "utf8").catch(() => "")).trim().split("\n").filter(Boolean);
  const n = (await lines()).length;
  await page.tap(".s-take");
  await sleep(700);
  assert("accept puts it in the input", (await page.evaluate(() => panes[0].typedNearCursor("run the tests and commit"))));
  assert("without sending it", (await lines()).length === n);
  assert("and the buttons go", (await box()) === null);
  tmux("send-keys", "-t", "work", "Enter");
  await page.waitForFunction(() => !document.querySelector(".suggest").hidden, { timeout: 3000 }).catch(() => {});
  await page.tap(".s-send");
  await sleep(900);
  assert("send takes it and sends it", (await lines()).slice(n).join("|") === "run the tests and commit|run the tests and commit", (await lines()).slice(n).join("|"));
  await page.tap(".p-right");
  await sleep(500);
  assert("the arrow in the pane's head works too", await page.evaluate(() => panes[0].typedNearCursor("run the tests and commit")));

  console.log("notifications");
  // Headless Chrome has no push service, so the browser's side is played.
  const handed = await page.evaluate(async () => {
    const got = [], real = api;
    let n = 1, sub = null;
    const make = async () => (sub = { endpoint: `e${n++}`, options: {}, toJSON() { return { endpoint: this.endpoint }; }, unsubscribe: async () => { sub = null; } });
    await make();
    const mine = sub; mine.options.applicationServerKey = new Uint8Array([1]).buffer;
    Object.defineProperty(navigator.serviceWorker, "ready", { configurable: true, value: Promise.resolve({ pushManager: { getSubscription: async () => sub, subscribe: make } }) });
    api = async (path, o) => {
      if (path !== "/api/push") return real(path, o);
      if (!o) return { key: "AQ" };
      got.push(JSON.parse(o.body).endpoint);
      if (got.at(-1) === "e1") throw Object.assign(new Error("gone"), { status: 410 });
    };
    const ok = await enablePush();
    api = real;
    delete navigator.serviceWorker.ready;
    pushActive = false;
    return `${got.join(",")} ${ok}`;
  });
  assert("a subscription that was dropped is replaced", handed === "e1,e2 true", handed);

  console.log("a session that ends");
  await page.evaluate(() => panes[0].attach("other"));
  await untilLive(page, "other");
  tmux("kill-session", "-t", "other");
  await sleep(1500);
  const s = await state(page);
  assert("is reported and not retried", s.session === null && s.msg === "session ended", JSON.stringify(s.msg));
  await page.close();
  page = await open();
  await sleep(600);
  assert("and does not come back at the next start", (await state(page)).session === null);
} catch (err) {
  assert("the test runs to its end", false, err.message.split("\n")[0]);
} finally {
  await cleanup();
}
console.log(`\n${passed} passed, ${failures.length} failed`);
process.exit(failures.length ? 1 : 0);
