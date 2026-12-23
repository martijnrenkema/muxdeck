// End-to-end test for voice: Claude Code's microphone and speaker are the
// browser's. A sandboxed daemon (own HOME, tmux server, port and device
// names), a stand-in for Claude that records and plays through ALSA, and
// headless Chrome with a fake microphone.
//
// Usage: MUXDECK_BIN=/path/to/muxdeck node voice.test.mjs
// Needs PipeWire running for this user, pipewire-alsa and alsa-utils; it is
// skipped without. PUPPETEER_EXECUTABLE_PATH picks the browser.

import { spawn, execFileSync } from "node:child_process";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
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
await writeFile(join(home, ".claude", "settings.json"), '{"voice":{"enabled":true,"mode":"hold"}}');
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

const env = { ...process.env, HOME: home, TMUX_TMPDIR: home, XDG_CONFIG_HOME: join(home, ".config"), MUXDECK_VOICE: device, ALSA_CONFIG_PATH: alsa };
for (const k of Object.keys(env)) if (/^(TMUX|TMUX_PANE|MUXDECK_(?!VOICE).*)$/.test(k)) delete env[k];
const tmux = (...a) => execFileSync("tmux", ["-f", "/dev/null", ...a], { env });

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
const url = `http://127.0.0.1:${proxy.address().port}/#work`;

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

async function open() {
  const page = await (await browser.createBrowserContext()).newPage();
  page.on("pageerror", (e) => assert("no script errors", false, e.message));
  await page.evaluateOnNewDocument(() => {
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
  await page.goto(url, { waitUntil: "load" });
  await until(page, () => panes[0].ws?.readyState === 1 && panes[0].voiceKey === "hold" && !document.querySelector(".p-mic").hidden, "the talk button shows");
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
async function hears(hz = 700) {
  const b = await readFile(join(home, "mic.raw")), n = b.length >> 1, size = 800;
  let tone = 0, all = 0;
  for (let from = Math.max(0, n - 16000); from + size <= n; from += size) {
    let re = 0, im = 0;
    for (let i = from; i < from + size; i++) {
      const v = b.readInt16LE(i * 2) / 32768, w = (2 * Math.PI * hz * i) / 16000;
      re += v * Math.cos(w); im += v * Math.sin(w); all += v * v;
    }
    tone += (2 * (re * re + im * im)) / size;
  }
  return all < 0.1 ? 0 : tone / all;
}

try {
  tmux("new-session", "-d", "-s", "work", "-x", "90", "-y", "30", join(here, "voice-agent.sh"), home, join(home, "reply.wav"));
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

  console.log("talk button");
  const spot = await mac.evaluate(() => { const r = document.querySelector(".p-mic").getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2]; });
  await mac.mouse.move(...spot);
  await mac.mouse.down();
  await until(mac, () => voice.debug().want?.mic && voice.debug().ws === 1, "holding it dictates");
  await sleep(1300);
  assert("Claude hears it", (await hears()) > 0.8, (await hears()).toFixed(2));
  await mac.mouse.up();
  await until(mac, () => !voice.debug().mic && document.querySelector("#voice-pill").hidden, "letting go ends it", 1800);
  await mac.mouse.down();
  await sleep(80);
  await mac.mouse.up();
  await until(mac, () => voice.debug().want?.mic && voice.debug().ws === 1, "a tap starts it too");
  await sleep(1300);
  assert("and leaves it on", (await debug(mac)).mic);
  await mac.mouse.down();
  await mac.mouse.up();
  await until(mac, () => !voice.debug().mic && document.querySelector("#voice-pill").hidden, "until the next tap", 1800);

  console.log("another program");
  await type(mac, "x");
  await sleep(2500);
  assert("the microphone stays off for a program that is not Claude", !(await debug(mac)).mic && !(await debug(mac)).want);
  assert("and that records silence", (await hears()) === 0);
  await type(mac, "q");

  console.log("call");
  const phone = await open();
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
  await until(phone, () => !voice.debug().mic && document.querySelector("#voice-pill").hidden, "hanging up ends it", 1500);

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
