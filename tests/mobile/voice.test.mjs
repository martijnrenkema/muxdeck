// End-to-end test for voice: the microphone and speaker of Claude Code and
// Codex are the browser's. A sandboxed daemon (own HOME, tmux server, port and
// device names), stand-ins for the agents that record and play through ALSA,
// and headless Chrome with a fake microphone.
//
// Usage: MUXDECK_BIN=/path/to/muxdeck node voice.test.mjs
// Needs PipeWire running for this user, pipewire-alsa and alsa-utils; it is
// skipped without. PUPPETEER_EXECUTABLE_PATH picks the browser.

import { spawn, execFileSync } from "node:child_process";
import { chmod, copyFile, mkdir, mkdtemp, readFile, realpath, rm, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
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

// --- the worklet's own arithmetic, without a browser

{
  console.log("resampling");
  const { Resampler, Playout, RATE } = createRequire(import.meta.url)("../../web/voice-worklet.js");
  const tone = (rate, hz, n) => Float32Array.from({ length: n }, (_, i) => 0.5 * Math.sin((2 * Math.PI * hz * i) / rate));
  const level = (a) => Math.sqrt(a.reduce((s, v) => s + v * v, 0) / a.length);
  // What is left of a signal once a pure tone of hz is taken out, and how
  // strong that tone was.
  const fit = (a, hz, rate) => {
    let re = 0, im = 0;
    a.forEach((v, i) => { re += v * Math.cos((2 * Math.PI * hz * i) / rate); im += v * Math.sin((2 * Math.PI * hz * i) / rate); });
    re *= 2 / a.length; im *= 2 / a.length;
    return { size: Math.hypot(re, im), rest: level(a.map((v, i) => v - re * Math.cos((2 * Math.PI * hz * i) / rate) - im * Math.sin((2 * Math.PI * hz * i) / rate))) };
  };
  for (const [from, to] of [[48000, RATE], [44100, RATE], [RATE, 48000], [RATE, 44100]]) {
    const r = new Resampler(from, to), input = tone(from, 1000, from), out = [];
    for (let i = 0; i < input.length; i += 128) out.push(...r.run(input.slice(i, i + 128)));
    const { size, rest } = fit(out.slice(200, 200 + to / 2), 1000, to);
    assert(`${from} to ${to} Hz keeps a tone`, Math.abs(out.length - to) < 40 && Math.abs(size - 0.5) < 0.01 && rest < 0.005, `${out.length} samples, level ${size.toFixed(3)}, rest ${rest.toFixed(4)}`);
  }
  const r = new Resampler(48000, RATE), hiss = [];
  const high = tone(48000, 17000, 48000);
  for (let i = 0; i < high.length; i += 128) hiss.push(...r.run(high.slice(i, i + 128)));
  assert("what 24 kHz cannot carry is filtered out", level(hiss) < 0.01, level(hiss).toFixed(4));
  const p = new Playout(RATE), out = new Float32Array(128);
  p.push(tone(RATE, 500, 480));
  assert("playing waits for a small reserve", !p.pull(out));
  for (let i = 0; i < 200; i++) p.push(tone(RATE, 500, 480));
  assert("a backlog is bounded", p.size <= RATE * 2 && p.pull(out), p.size);
}

for (const tool of ["pw-cat", "arecord", "aplay"]) {
  try { execFileSync("which", [tool]); } catch { console.log(`skipped: no ${tool}`); process.exit(failures.length ? 1 : 0); }
}

// --- sandbox

const home = await mkdtemp(join(tmpdir(), "muxdeck-voice-"));
const device = `muxdeck-test-${process.pid}`;
const alsa = join(home, "asound.conf");
await writeFile(alsa, `pcm.default { type pipewire capture_node "${device}-mic" playback_node "${device}-speaker" }\nctl.default { type pipewire }\n`);
await mkdir(join(home, ".claude"), { recursive: true });
const wav = (hz, seconds) => {
  const rate = 24000, n = rate * seconds, b = Buffer.alloc(44 + n * 2);
  b.write("RIFF", 0); b.writeUInt32LE(36 + n * 2, 4); b.write("WAVEfmt ", 8); b.writeUInt32LE(16, 16);
  b.writeUInt16LE(1, 20); b.writeUInt16LE(1, 22); b.writeUInt32LE(rate, 24); b.writeUInt32LE(rate * 2, 28);
  b.writeUInt16LE(2, 32); b.writeUInt16LE(16, 34); b.write("data", 36); b.writeUInt32LE(n * 2, 40);
  for (let i = 0; i < n; i++) b.writeInt16LE(Math.round(9000 * Math.sin((2 * Math.PI * hz * i) / rate)), 44 + i * 2);
  return b;
};
await writeFile(join(home, "speech.wav"), wav(700, 5)); // what the browser's microphone hears, on a loop
await writeFile(join(home, "reply.wav"), wav(440, 60)); // what "Claude" says

// The agents go by the names of their programs.
const which = (tool) => realpath(execFileSync("which", [tool]).toString().trim());
const agents = { claude: join(home, "agents", "claude"), codex: join(home, "agents", "codex") };
await mkdir(join(home, "agents"));
await mkdir(join(home, "codex", "voice"), { recursive: true });
for (const to of Object.values(agents)) await copyFile(await which("bash"), to);
await copyFile(await which("arecord"), join(home, "codex", "voice", "codex-voice-host"));
// What the launcher starts: it only says which display it was given.
await mkdir(join(home, "bin"));
await writeFile(join(home, "bin", "codex"), '#!/bin/sh\necho "display is <$DISPLAY$WAYLAND_DISPLAY>"\n');
await chmod(join(home, "bin", "codex"), 0o755);

const env = { ...process.env, PATH: `${join(home, "bin")}:${process.env.PATH}`, DISPLAY: ":77", WAYLAND_DISPLAY: "wayland-77", HOME: home, TMUX_TMPDIR: home, XDG_CONFIG_HOME: join(home, ".config"), MUXDECK_VOICE: device, ALSA_CONFIG_PATH: alsa };
for (const k of Object.keys(env)) if (/^(TMUX|TMUX_PANE|MUXDECK_(?!VOICE).*)$/.test(k)) delete env[k];
// The socket by its path: never the tmux server this test is started from.
const sockets = join(home, `tmux-${process.getuid()}`);
await mkdir(sockets, { mode: 0o700 });
const tmux = (...a) => execFileSync("tmux", ["-S", join(sockets, "default"), "-f", "/dev/null", ...a], { env });

const daemonPort = await new Promise((r) => {
  const s = net.createServer().listen(0, "127.0.0.1", () => { const p = s.address().port; s.close(() => r(p)); });
});
// Between browser and daemon, to cut connections.
const conns = new Set();
const proxy = net.createServer((c) => {
  const up = net.connect(daemonPort, "127.0.0.1");
  conns.add(c);
  for (const [a, b] of [[c, up], [up, c]]) { a.on("error", () => b.destroy()); a.on("close", () => { b.destroy(); conns.delete(c); }); a.pipe(b); }
});
await new Promise((r) => proxy.listen(0, "127.0.0.1", r));
const url = `http://127.0.0.1:${proxy.address().port}/`;
const settings = (voice) => writeFile(join(home, ".claude", "settings.json"), JSON.stringify({ voice }));

const browser = await puppeteer.launch({ args: ["--no-sandbox", "--use-fake-ui-for-media-stream", "--use-fake-device-for-media-stream",
  `--use-file-for-fake-audio-capture=${join(home, "speech.wav")}`] });
let daemon, log = "";
let cleaned = false;
async function cleanup() {
  if (cleaned) return;
  cleaned = true;
  try { tmux("kill-server"); } catch {}
  if (daemon) await new Promise((r) => { daemon.on("exit", r); daemon.kill(); });
  await browser.close();
  proxy.close();
  await rm(home, { recursive: true, force: true, maxRetries: 5 });
}
for (const sig of ["SIGINT", "SIGTERM"]) process.on(sig, () => cleanup().finally(() => process.exit(1)));

const ANDROID = "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Mobile Safari/537.36";
async function open(session = "work", agent = "") {
  const page = await (await browser.createBrowserContext()).newPage();
  if (agent) await page.setUserAgent(agent);
  page.on("pageerror", (e) => assert("no script errors", false, e.message));
  await page.evaluateOnNewDocument(() => {
    // What was opened, in order.
    const opened = (window.__opened = []), contexts = [];
    const ask = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
    navigator.mediaDevices.getUserMedia = async (c) => { const s = await ask(c); opened.push("mic"); return s; };
    window.AudioContext = class extends AudioContext {
      constructor(o) { super(o); contexts.push(this); opened.push(`sound ${o.latencyHint}`); }
      resume() { if (this.state === "suspended") opened.push("resumed"); return super.resume(); }
    };
    window.__open = () => contexts.filter((c) => c.state !== "closed").length;
    // Hears what goes to the speaker.
    const connect = AudioNode.prototype.connect;
    window.__peak = () => {
      if (!window.__tap) return 0;
      const b = new Float32Array(2048);
      window.__tap.getFloatTimeDomainData(b);
      return Math.max(...b.map(Math.abs));
    };
    AudioNode.prototype.connect = function (to, ...r) {
      if (to instanceof AudioDestinationNode) connect.call(this, (window.__tap = this.context.createAnalyser()));
      return connect.call(this, to, ...r);
    };
  });
  await page.goto(`${url}#${session}`, { waitUntil: "load" });
  await until(page, () => panes[0].ws?.readyState === 1 && panes[0].voiceKey != null && !document.querySelector(".p-mic").hidden, `the button shows for ${session}`);
  return page;
}
async function until(page, fn, name, limit = 8000) {
  const t = Date.now();
  let ok = false;
  while (!(ok = await page.evaluate(fn).catch(() => false)) && Date.now() - t < limit) await sleep(25);
  if (name) assert(name, ok, `${Date.now() - t} ms${ok ? "" : ` ${JSON.stringify(await page.evaluate(() => voice.debug()))}`}`);
  return ok;
}
const type = async (page, key) => { await page.focus(".xterm-helper-textarea"); await page.keyboard.press(key); };
const debug = (page) => page.evaluate(() => ({ ...voice.debug(), pill: document.querySelector("#voice-pill").hidden ? "" : document.querySelector("#voice-pill").textContent }));
const click = (page, label) => page.evaluate((l) => [...document.querySelectorAll("#voice-pill button")].find((b) => b.textContent === l)?.click(), label);
// Share of a recording's last second that is the test tone, in blocks of
// 50 ms: a tone that starts over halfway is still that tone.
async function hears(file = "mic.raw", rate = 16000, hz = 700) {
  const b = await readFile(join(home, file)), n = b.length >> 1, size = rate / 20;
  let tone = 0, all = 0;
  for (let from = Math.max(0, n - rate); from + size <= n; from += size) {
    let re = 0, im = 0;
    for (let i = from; i < from + size; i++) {
      const v = b.readInt16LE(i * 2) / 32768, w = (2 * Math.PI * hz * i) / rate;
      re += v * Math.cos(w); im += v * Math.sin(w); all += v * v;
    }
    tone += (2 * (re * re + im * im)) / size;
  }
  return all < 0.1 ? 0 : tone / all;
}
const screen = (session) => tmux("capture-pane", "-p", "-t", `=${session}:`).toString();
// Where the button is, once the head around it has settled.
async function button(page) {
  await page.bringToFront();
  for (let was = "", i = 0; ; i++) {
    const spot = await page.evaluate(() => {
      const b = document.querySelector(".p-mic"), r = b.getBoundingClientRect(), at = [r.x + r.width / 2, r.y + r.height / 2];
      return b.contains(document.elementFromPoint(...at)) ? at : null;
    });
    if ((spot && `${spot}` === was) || i > 40) return spot || [0, 0];
    was = `${spot}`;
    await sleep(100);
  }
}
async function press(page, ms) {
  await page.mouse.move(...(await button(page)));
  await page.mouse.down();
  await sleep(ms);
  await page.mouse.up();
}
const tap = (page) => press(page, 60);
const quiet = () => !voice.debug().mic && !voice.debug().want && document.querySelector("#voice-pill").hidden;
const calls = () => voice.debug().mic && voice.debug().want?.mic && voice.debug().want.speaker && voice.debug().ws === 1;

try {
  await settings({ enabled: true, mode: "hold" });
  for (const [session, kind] of [["work", "claude"], ["second", "codex"]]) tmux("new-session", "-d", "-s", session, "-x", "90", "-y", "30", agents[kind], join(here, "voice-agent.sh"), kind, home, join(home, "reply.wav"));
  daemon = spawn(bin, ["-addr", `127.0.0.1:${daemonPort}`], { env });
  for (const s of [daemon.stdout, daemon.stderr]) s.on("data", (b) => { log += b; });
  for (let i = 0; i < 100; i++) { try { await fetch(`http://127.0.0.1:${daemonPort}/api/version`); break; } catch { await sleep(50); } }
  await sleep(1500); // PipeWire makes the devices
  const mac = await open();

  console.log("dictation");
  assert("the microphone is off to begin with", !(await debug(mac)).mic);
  await type(mac, "d");
  await until(mac, () => voice.debug().mic && voice.debug().ws === 1, "typing the key opens it");
  await sleep(1800);
  assert("Claude hears the browser's microphone", (await hears()) > 0.8, (await hears()).toFixed(2));
  assert("the page says that it listens", (await debug(mac)).pill === "listening", (await debug(mac)).pill);
  await type(mac, "q");
  await until(mac, () => !voice.debug().mic && !voice.debug().want && document.querySelector("#voice-pill").hidden, "it closes when Claude is done");

  console.log("the button, held");
  await mac.mouse.move(...(await button(mac)));
  await mac.mouse.down();
  await until(mac, () => voice.debug().want?.mic && voice.debug().ws === 1, "holding it dictates");
  await sleep(1300);
  assert("Claude hears it", (await hears()) > 0.8, (await hears()).toFixed(2));
  assert("which is no call", !(await debug(mac)).want.speaker);
  await mac.mouse.up();
  await until(mac, quiet, "letting go ends it", 5000);

  console.log("the button, tapped");
  await mac.focus(".xterm-helper-textarea");
  await mac.keyboard.type("half a thought");
  await sleep(300);
  await tap(mac);
  assert("it says that it calls", (await debug(mac)).pill === "calling Claude", (await debug(mac)).pill);
  await until(mac, calls, "a tap calls Claude");
  await sleep(1300);
  assert("Claude hears the browser", (await hears()) > 0.8, (await hears()).toFixed(2));
  await until(mac, () => window.__peak() > 0.1, "and is heard");
  assert("only the command was sent", screen("work").startsWith("❯ /voice call\n"), JSON.stringify(screen("work").slice(0, 40)));
  assert("what stood in the input stands there again", screen("work").includes("❯ half a thought\n"));
  await tap(mac);
  await until(mac, quiet, "the next tap hangs up", 5000);
  await mac.keyboard.press("Enter");
  await type(mac, "?");
  await sleep(300);
  await tap(mac);
  await until(mac, () => document.querySelector("#voice-pill").textContent.includes("answer that first"), "a question on screen comes first");
  assert("and is not answered by the tap", screen("work").includes("1. Yes") && !screen("work").includes("answered"));
  assert("the microphone is off again", !(await debug(mac)).mic);
  await click(mac, "ok");
  await type(mac, "n");
  await settings({ enabled: false, mode: "hold" });
  await until(mac, () => panes[0].voiceKey === "" && !document.querySelector(".p-mic").hidden, "the page hears that dictation was switched off");
  await press(mac, 700);
  await until(mac, calls, "without dictation, holding it calls as well");

  console.log("Codex");
  await fetch(`http://127.0.0.1:${daemonPort}/api/agent/status`, { method: "POST", headers: { "Content-Type": "application/json" }, body: '{"session":"second","agent":"codex","state":"idle"}' });
  const other = await open("second");
  assert("the button names it", (await other.evaluate(() => document.querySelector(".p-mic").title)) === "call Codex");
  await other.focus(".xterm-helper-textarea");
  await other.keyboard.type("not yet");
  assert("Claude is still on the phone", await mac.evaluate(calls));
  await tap(other);
  await until(other, calls, "a tap calls Codex");
  assert("as Codex", (await debug(other)).want.agent === "codex");
  await until(mac, quiet, "which ends the call with Claude");
  await sleep(1300);
  assert("Codex hears the browser", (await hears("codex.raw", 48000)) > 0.8, (await hears("codex.raw", 48000)).toFixed(2));
  await until(other, () => window.__peak() > 0.1, "and is heard");
  assert("the input is left alone", screen("second").includes("› not yet\n"));
  await tap(other);
  await until(other, quiet, "the next tap hangs up", 5000);
  assert("once", screen("second").includes("conversation ended"));
  await writeFile(join(home, "locked"), "");
  await tap(other);
  await until(other, () => document.querySelector("#voice-pill").textContent.includes("computer is locked"), "it says why a locked computer has no call");
  assert("with the microphone off", !(await debug(other)).mic);
  await fetch(`http://127.0.0.1:${daemonPort}/api/sessions`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ name: "third", dir: home, agent: "codex" }) });
  await sleep(1500);
  assert("started from here, Codex is not part of the desktop", screen("third").includes("display is <>"), JSON.stringify(screen("third").slice(-120)));
  await other.close();

  console.log("a dictation key that is tapped");
  await settings({ enabled: true, mode: "tap" });
  await until(mac, () => panes[0].voiceKey === "tap", "the page hears of it");
  await mac.mouse.move(...(await button(mac)));
  await mac.mouse.down();
  await until(mac, () => voice.debug().want?.mic, "holding the button presses it once");
  await sleep(200);
  await mac.mouse.up();
  await sleep(1200);
  await type(mac, "q");
  await until(mac, quiet, "and nothing is left on");

  console.log("another program");
  await type(mac, "x");
  await sleep(2500);
  assert("the microphone stays off for a program that is not Claude", !(await debug(mac)).mic && !(await debug(mac)).want);
  assert("and that records silence", (await hears()) === 0);
  await type(mac, "q");

  console.log("a phone with Android");
  // Its sound belongs to the call, and so goes to a car, only when it starts
  // after the microphone.
  const phone = await open("work", ANDROID);
  const opened = () => phone.evaluate(() => window.__opened.splice(0).filter((x) => x !== "resumed"));
  await tap(phone);
  await until(phone, calls, "a tap calls Claude");
  await until(phone, () => window.__peak() > 0.1, "Claude is heard");
  const first = await opened();
  assert("the microphone comes before the sound", first.length === 2 && first[0] === "mic", first.join(", "));
  await tap(phone);
  await until(phone, quiet, "the next tap hangs up", 5000);
  await tap(phone);
  await until(phone, calls, "and the next calls again");
  const second = await opened();
  assert("with a sound of its own", second.length === 2 && second[0] === "mic" && second[1] !== first[1], second.join(", "));
  await sleep(1300);
  assert("Claude hears the phone", (await hears()) > 0.8, (await hears()).toFixed(2));
  await tap(phone);
  await until(phone, quiet, "it hangs up", 5000);
  await type(phone, "c");
  await until(phone, calls, "a call that Claude starts");
  await until(phone, () => window.__peak() > 0.1, "is heard");
  const third = await opened();
  assert("also after the microphone", third.at(-1)?.startsWith("sound") && third.at(-2) === "mic", third.join(", "));
  assert("nothing is left open", (await phone.evaluate(() => window.__open())) === 1);
  await type(phone, "q");
  await until(phone, quiet, "and ends", 5000);
  await sleep(300);
  assert("the log says which devices there were", /"ev":"voice-mic","in":"[^"]+"/.test(log), log.match(/.*"voice-mic".*/g)?.at(-1));

  console.log("call");
  await type(mac, "c");
  await until(mac, () => voice.debug().mic && voice.debug().want?.speaker && voice.debug().ws === 1, "a call opens microphone and speaker");
  await until(mac, () => window.__peak() > 0.1, "Claude is heard in the browser");
  await until(phone, () => document.querySelector("#voice-pill").textContent.includes("use this device"), "the other device offers to take over");
  assert("but does not listen", !(await debug(phone)).mic);
  await click(mac, "mute");
  await sleep(1800);
  assert("muted is silence", (await hears()) === 0, (await hears()).toFixed(2));
  await click(mac, "unmute");
  await sleep(1800);
  assert("and unmuted is not", (await hears()) > 0.8);
  for (const c of conns) c.destroy();
  await sleep(300);
  await until(mac, () => voice.debug().ws === 1 && voice.debug().mic, "a dropped connection picks the call up again");
  await until(mac, () => window.__peak() > 0.1, "with sound");
  await until(phone, () => document.querySelector("#voice-pill").textContent.includes("use this device") && panes[0].ws?.readyState === 1, "the offer is still there");
  await click(phone, "use this device");
  await until(phone, () => voice.debug().mic && voice.debug().ws === 1 && window.__peak() > 0.1, "the other device takes over");
  await until(mac, () => !voice.debug().mic && !voice.debug().want, "the first one stops listening");
  await sleep(1500);
  assert("Claude hears the new one", (await hears()) > 0.8, (await hears()).toFixed(2));
  await type(phone, "q");
  await until(phone, () => !voice.debug().mic && document.querySelector("#voice-pill").hidden, "hanging up ends it", 5000);

  console.log("nobody asked");
  await sleep(500);
  await mac.evaluate(() => { prefs.voice = false; voice.apply(); });
  assert("switched off, the button is gone", await mac.evaluate(() => document.querySelector(".p-mic").hidden));
  await type(mac, "d");
  await sleep(2000);
  assert("switched off, the page is not asked", !(await debug(mac)).mic);
  assert("nor the device used just before", !(await debug(phone)).mic);
  assert("which offers itself instead", (await debug(phone)).pill.includes("use this device"));
  const pid = daemon.pid;
  await new Promise((r) => { daemon.on("exit", r); process.kill(pid, "SIGKILL"); });
  daemon = null;
  await sleep(700);
  let left = "";
  try { left = execFileSync("pgrep", ["-af", `${device}-(mic|speaker)`]).toString(); } catch {}
  assert("the devices die with a killed daemon", !left.includes("pw-cat"), left);
} catch (e) {
  assert("the test ran to its end", false, e.stack);
} finally {
  await cleanup();
}
if (failures.length) console.log(log.split("\n").filter((l) => /voice/.test(l)).join("\n"));
console.log(`${passed} passed, ${failures.length} failed`);
process.exit(failures.length ? 1 : 0);
