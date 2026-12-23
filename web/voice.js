// Claude Code's /voice, with the microphone and speaker of this device. The
// machine Claude runs on has a virtual pair (internal/voice in the daemon);
// when Claude opens those, the daemon says so over the attach socket of the
// page that is being typed in, and that page carries the audio over a socket
// of its own until Claude is done. Nothing listens in between.
window.voice = (() => {
  const page = crypto.randomUUID?.() || Math.random().toString(36).slice(2);
  const can = !!(window.isSecureContext && navigator.mediaDevices?.getUserMedia && window.AudioWorkletNode);
  const on = () => can && prefs.voice;
  const pill = $("#voice-pill");

  let want = null; // what Claude has open here: { key, mic, speaker }
  let offer = null; // the same, but not on this device
  let muted = false, problem = "";

  // --- the audio graph, made on first use

  let graph = null, building = null;
  async function build(options) {
    const ctx = new AudioContext({ latencyHint: "interactive", ...options });
    await ctx.audioWorklet.addModule("voice-worklet.js");
    const node = new AudioWorkletNode(ctx, "muxdeck-voice", { outputChannelCount: [1], channelCount: 1, channelCountMode: "explicit" });
    node.port.onmessage = (e) => heard(e.data);
    node.connect(ctx.destination);
    ctx.onstatechange = paint;
    return { ctx, node };
  }
  // The daemon speaks 24 kHz, and a context at that rate leaves converting to
  // the browser. Without one the worklet converts.
  function audio() {
    building ||= build({ sampleRate: 24000 }).catch(() => build({}))
      .then((g) => (graph = g), (err) => { building = null; throw err; });
    return building.then((g) => { if (busy()) g.ctx.resume().catch(() => {}); return g; });
  }

  // --- the microphone

  let mic = null, opening = null, warmUntil = 0, warmTimer = 0;
  const needMic = () => !!want?.mic || Date.now() < warmUntil;
  const busy = () => !!want || Date.now() < warmUntil;

  function openMic() {
    if (mic) return Promise.resolve();
    opening ||= (async () => {
      const t = Date.now();
      problem = "";
      const stream = await navigator.mediaDevices.getUserMedia({
        // A call plays through the same device's speaker.
        audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
      });
      let g = await audio();
      if (!needMic()) { for (const tr of stream.getTracks()) tr.stop(); return; }
      let src;
      try {
        src = g.ctx.createMediaStreamSource(stream);
        src.connect(g.node);
      } catch {
        // Firefox: a microphone only connects to a context at its own rate.
        g.ctx.close().catch(() => {});
        building = build({}).then((n) => (graph = n));
        g = await building;
        g.ctx.resume().catch(() => {});
        src = g.ctx.createMediaStreamSource(stream);
        src.connect(g.node);
      }
      mic = { stream, src };
      for (const tr of stream.getTracks()) {
        tr.enabled = !muted;
        // Unplugged, or taken away by the system.
        tr.onended = () => { closeMic(); if (want?.mic) openMic(); };
      }
      wsdbg.log("voice-mic", { ms: Date.now() - t });
    })().catch((err) => {
      problem = err.name === "NotAllowedError" ? "microphone blocked: allow it for this site in the browser"
        : err.name === "NotFoundError" ? "no microphone on this device" : `microphone: ${err.message}`;
      wsdbg.log("voice-mic-failed", { err: `${err.name} ${err.message}`.slice(0, 160) });
    }).finally(() => { opening = null; paint(); });
    return opening;
  }

  function closeMic() {
    if (!mic) return;
    mic.src.disconnect();
    for (const tr of mic.stream.getTracks()) { tr.onended = null; tr.stop(); }
    mic = null;
  }

  // Opens the microphone ahead of Claude asking for it, so that the first
  // words are not lost; closes it again when Claude does not ask.
  function warm(ms) {
    if (!on()) return;
    warmUntil = Date.now() + ms;
    clearTimeout(warmTimer);
    warmTimer = setTimeout(settle, ms + 20);
    audio().catch(() => {});
    openMic();
  }

  // --- the audio socket

  let ws = null, retry = 0, lostAt = 0;
  let held = []; // recorded before the socket was up

  function heard(buf) {
    if (!needMic() || !mic) return;
    if (want?.mic && ws?.readyState === WebSocket.OPEN) {
      // Seconds behind: the connection is gone, and this would arrive late.
      if (ws.bufferedAmount < 150000) ws.send(buf);
      return;
    }
    held.push(buf);
    if (held.length > 100) held.shift();
  }

  function openSocket() {
    if (ws || !want) return;
    const key = want.key;
    const s = new WebSocket(`${location.protocol === "https:" ? "wss:" : "ws:"}//${location.host}${keyApi(key, `/voice?page=${page}`)}`);
    s.binaryType = "arraybuffer";
    ws = s;
    s.onopen = () => {
      if (ws !== s) return;
      lostAt = 0;
      if (want?.mic) for (const b of held) s.send(b);
      held = [];
    };
    s.onmessage = (e) => {
      if (ws !== s) return;
      if (typeof e.data !== "string") { graph?.node.port.postMessage(e.data, [e.data]); return; }
      try { state(key, JSON.parse(e.data)); } catch {}
    };
    s.onclose = (e) => {
      if (ws !== s) return;
      ws = null;
      if (!want || want.key !== key) return;
      if (e.code === 1000) { end(); return; }
      // The network, not Claude: a call goes on over a new socket.
      lostAt ||= Date.now();
      if (Date.now() - lostAt > 30000) { end(); return; }
      clearTimeout(retry);
      retry = setTimeout(openSocket, 400);
      paint();
    };
  }

  function closeSocket() {
    clearTimeout(retry);
    lostAt = 0;
    const s = ws;
    ws = null;
    if (s) { s.onclose = null; s.close(); }
  }

  // --- what the daemon says

  function state(key, m) {
    const uses = m.mic || m.speaker;
    if (uses && m.owner === "here") {
      if (want && want.key !== key) closeSocket();
      if (!want) muted = false;
      want = { key, mic: m.mic, speaker: m.speaker };
      // What it was opened early for is here: from now on Claude decides.
      if (m.mic) warmUntil = 0;
      if (offer?.key === key) offer = null;
      settle();
    } else {
      if (want?.key === key) end();
      // A dictation on another device is over in seconds; a call, or one
      // that no device feeds, can be brought here.
      if (uses && (!m.owner || (m.mic && m.speaker))) offer = { key, free: !m.owner };
      else if (offer?.key === key) offer = null;
    }
    paint();
  }

  function end() {
    want = null;
    settle();
  }

  // Brings microphone, socket and audio in line with what is wanted.
  function settle() {
    if (want) {
      openSocket();
      audio().catch((err) => { problem = `audio: ${err.message}`; paint(); });
    } else closeSocket();
    if (needMic()) openMic();
    else { closeMic(); held = []; }
    if (!busy()) {
      problem = "";
      graph?.node.port.postMessage("clear");
      graph?.ctx.suspend().catch(() => {});
    }
    paint();
  }

  // --- the pill: always there while the microphone is on

  function button(label, title, fn) {
    const b = document.createElement("button");
    b.type = "button";
    b.textContent = label;
    b.title = title;
    b.addEventListener("pointerdown", (e) => e.preventDefault()); // the terminal keeps focus
    b.addEventListener("click", fn);
    return b;
  }

  let painted = "";
  function paint() {
    for (const p of panes) paintTalk(p);
    const call = want?.mic && want.speaker;
    let text = "", live = false;
    const acts = [];
    if (problem) text = problem;
    else if (want) {
      live = !!mic && !muted && ws?.readyState === WebSocket.OPEN;
      text = lostAt ? "reconnecting" : want.mic && !mic ? "opening the microphone" : muted ? "muted" : call ? "on a call" : want.mic ? "listening" : "speaking";
    } else if (offer) {
      text = offer.free ? "Claude wants a microphone" : "on a call on another device";
      acts.push("take");
    } else if (mic) { text = "microphone on"; live = true; }
    if (want?.speaker && graph?.ctx.state === "suspended") acts.push("sound");
    if (call) acts.push(muted ? "unmute" : "mute", "hang up");
    const key = want?.key || offer?.key || "";
    const now = JSON.stringify([text, live, acts, key]);
    if (now === painted) return;
    painted = now;
    pill.hidden = !text;
    pill.classList.toggle("live", live);
    pill.classList.toggle("bad", !!problem);
    const label = document.createElement("span");
    label.className = "v-text";
    label.textContent = key && (call || offer) ? `${key} · ${text}` : text;
    pill.replaceChildren(label, ...acts.map((a) => ({
      take: () => button("use this device", "bring the microphone and speaker here", take),
      sound: () => button("turn sound on", "the browser wants a tap before it plays sound", () => { graph.ctx.resume().catch(() => {}); }),
      mute: () => button("mute", "keep this device's microphone silent", () => setMuted(true)),
      unmute: () => button("unmute", "", () => setMuted(false)),
      "hang up": () => button("hang up", "end the call", hangUp),
    })[a]()));
  }

  function setMuted(v) {
    muted = v;
    for (const tr of mic?.stream.getTracks() || []) tr.enabled = !v;
    paint();
  }

  // Claude's own shortcut for it, sent to the session the call is in: the
  // pane may show another one by now.
  function hangUp() {
    api(keyApi(want.key, "/send"), { method: "POST", body: JSON.stringify({ text: "\x18h", enter: false }) }).catch(() => {});
  }

  function take() {
    const p = panes.find((x) => x.session === offer?.key && x.ws?.readyState === WebSocket.OPEN);
    if (!p) return;
    warm(4000); // inside the tap: browsers that want one are satisfied
    p.ws.send('{"type":"voice-take"}');
  }

  // --- the talk button in a pane's head, for devices without a space bar to
  // hold. Hold it while speaking, or tap it to start and again to stop. It
  // presses Claude's dictation key: held down (a run of spaces) or once.

  let talk = null;

  function paintTalk(p) {
    const b = p.el.querySelector(".p-mic");
    const claude = allSessions().find((s) => s.key === p.session)?.agent?.agent === "claude-code";
    b.hidden = !(on() && p.voiceKey && p.session && claude && !p.view);
    b.classList.toggle("armed", talk?.pane === p || (!!want?.mic && !want.speaker && want.key === p.session));
  }

  function talkDown(p) {
    if (talk) { talkEnd(); return; }
    if (p.voiceKey === "tap") {
      const stop = want?.mic && want.key === p.session;
      if (!stop) warm(4000);
      Promise.race([stop || openMic(), new Promise((r) => setTimeout(r, 1500))]).then(() => p.send(" "));
      return;
    }
    const t = talk = { pane: p, key: p.session, at: Date.now(), sent: 0, timer: 0 };
    warm(6000);
    // Claude starts to listen as soon as the key is held; wait for the
    // microphone, so it hears the first word.
    Promise.race([openMic(), new Promise((r) => setTimeout(r, 2500))]).then(() => {
      if (talk !== t) return;
      if (problem) { talkStop(); return; }
      const beat = () => {
        const listening = want?.mic && want.key === t.key;
        t.heard ||= listening;
        // Not listening (any more): these would be typed as spaces.
        if (p.session !== t.key || p.ws?.readyState !== WebSocket.OPEN || (!listening && (t.heard || Date.now() - t.sent > 2500))) { talkStop(); return; }
        p.send(" ", true);
      };
      t.sent = Date.now();
      t.timer = setInterval(beat, 40);
      beat();
    });
    paint();
  }

  function talkUp() {
    // A short tap keeps it on until the next one.
    if (talk && !talk.ending && Date.now() - talk.at > 400) talkEnd();
  }

  // A little longer than the finger: the last syllable is still on its way.
  function talkEnd() {
    if (!talk || talk.ending) return;
    talk.ending = true;
    setTimeout(talkStop, talk.sent ? 300 : 0);
  }

  function talkStop() {
    clearInterval(talk?.timer);
    talk = null;
    if (!want?.mic) { warmUntil = 0; settle(); }
    paint();
  }

  // A held space bar: open the microphone while Claude is still deciding
  // that it is one. Only where that asks nothing of the user.
  let granted = false;
  if (can) navigator.permissions?.query({ name: "microphone" }).then((p) => {
    granted = p.state === "granted";
    p.onchange = () => { granted = p.state === "granted"; };
  }, () => {});
  document.addEventListener("keydown", (e) => {
    if (e.code !== "Space" || !e.repeat || !granted || mic || opening || !on() || e.ctrlKey || e.metaKey || e.altKey) return;
    const p = panes.find((x) => x.term && x.el.contains(e.target));
    if (p?.voiceKey === "hold" && !p.el.querySelector(".p-mic").hidden) warm(1500);
  }, true);

  function hello(p) {
    if (can && p.ws?.readyState === WebSocket.OPEN) p.ws.send(JSON.stringify({ type: "voice", data: prefs.voice ? page : "" }));
  }

  const api_ = {
    can,
    hello,
    message(p, m) { p.voiceKey = m.key; state(p.session, m); },
    bind(p) {
      const b = p.el.querySelector(".p-mic");
      b.addEventListener("pointerdown", (e) => {
        e.preventDefault(); // the terminal keeps focus, the keyboard its place
        b.setPointerCapture?.(e.pointerId);
        talkDown(p);
      });
      b.addEventListener("pointerup", talkUp);
      b.addEventListener("pointercancel", talkUp);
      b.addEventListener("contextmenu", (e) => e.preventDefault());
    },
    refresh() { for (const p of panes) paintTalk(p); },
    // The setting changed.
    apply() {
      if (!prefs.voice) { offer = null; warmUntil = 0; end(); }
      for (const p of panes) hello(p);
      paint();
    },
    debug: () => ({ want, offer, mic: !!mic, muted, problem, ctx: graph?.ctx.state, rate: graph?.ctx.sampleRate, ws: ws?.readyState, page }),
  };
  // Panes made and connected before this file was in.
  for (const p of panes) { api_.bind(p); hello(p); }
  return api_;
})();
