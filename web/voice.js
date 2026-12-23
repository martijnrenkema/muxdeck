// Voice in Claude Code and Codex, with the microphone and speaker of this
// device. The machine they run on has a virtual pair (internal/voice in the
// daemon); when an agent opens those, the daemon says so over the attach
// socket of the page that is being typed in, and that page carries the audio
// over a socket of its own until the agent is done. Nothing listens in
// between.
window.voice = (() => {
  const page = crypto.randomUUID?.() || Math.random().toString(36).slice(2);
  const can = !!(window.isSecureContext && navigator.mediaDevices?.getUserMedia && window.AudioWorkletNode);
  const on = () => can && prefs.voice;
  const pill = $("#voice-pill");
  // Chrome on Android settles what a sound is when it starts: part of a call
  // while a microphone is open, media without one. A car or a headset that
  // goes over to the call does not play the media any more. So the microphone
  // comes first there, and the sound starts anew once it is open.
  const android = /Android/i.test(navigator.userAgent);

  let want = null; // what an agent has open here: { key, agent, mic, speaker }
  let offer = null; // the same, but not on this device
  let muted = false, problem = "";

  // --- the audio graph, made on first use

  let graph = null, building = null, hint = "interactive";
  async function build(options) {
    const ctx = new AudioContext({ latencyHint: hint, ...options });
    await ctx.audioWorklet.addModule("voice-worklet.js");
    const node = new AudioWorkletNode(ctx, "muxdeck-voice", { outputChannelCount: [1], channelCount: 1, channelCountMode: "explicit" });
    node.port.onmessage = (e) => heard(e.data);
    node.connect(ctx.destination);
    ctx.onstatechange = paint;
    return { ctx, node };
  }
  // The daemon speaks 24 kHz, and a context at that rate leaves converting to
  // the browser. Without one the worklet converts.
  function audio(options) {
    building ||= (options ? build(options) : build({ sampleRate: 24000 }).catch(() => build({})))
      .then((g) => (graph = g), (err) => { building = null; throw err; });
    return building.then((g) => { if (busy()) g.ctx.resume().catch(() => {}); return g; });
  }
  // A new graph in place of the one there is. Chrome keeps the output of the
  // last one for some seconds and hands it to the next that asks for the same,
  // so this one asks for something else.
  function renew(options) {
    const old = building;
    building = null;
    hint = hint === "interactive" ? "balanced" : "interactive";
    old?.then((g) => g.ctx.close()).catch(() => {});
    return audio(options);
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
      let g = await (android ? renew() : audio());
      if (!needMic()) {
        for (const tr of stream.getTracks()) tr.stop();
        if (!busy()) g.ctx.suspend().catch(() => {});
        return;
      }
      let src;
      try {
        src = g.ctx.createMediaStreamSource(stream);
        src.connect(g.node);
      } catch {
        // Firefox: a microphone only connects to a context at its own rate.
        g = await renew({});
        src = g.ctx.createMediaStreamSource(stream);
        src.connect(g.node);
      }
      mic = { stream, src };
      for (const tr of stream.getTracks()) {
        tr.enabled = !muted;
        // Unplugged, or taken away by the system.
        tr.onended = () => { closeMic(); if (want?.mic) openMic(); };
      }
      logDevices("voice-mic", { ms: Date.now() - t });
    })().catch((err) => {
      problem = err.name === "NotAllowedError" ? "microphone blocked: allow it for this site in the browser"
        : err.name === "NotFoundError" ? "no microphone on this device" : `microphone: ${err.message}`;
      wsdbg.log("voice-mic-failed", { err: `${err.name} ${err.message}`.slice(0, 160) });
      if (android && want) audio().catch(() => {}); // it waited for the microphone
    }).finally(() => { opening = null; paint(); });
    return opening;
  }

  // A phone in a car: whether the browser saw the car is what one wants to
  // know afterwards.
  async function logDevices(ev, detail = {}) {
    if (android) {
      const all = await navigator.mediaDevices.enumerateDevices().catch(() => []);
      detail.in = all.filter((d) => d.kind === "audioinput").map((d) => d.label).join(", ").slice(0, 160);
      detail.sound = graph?.ctx.state;
    }
    wsdbg.log(ev, detail);
  }
  if (can && android) navigator.mediaDevices.addEventListener("devicechange", () => { if (mic) logDevices("voice-devices"); });

  function closeMic() {
    if (!mic) return;
    mic.src.disconnect();
    for (const tr of mic.stream.getTracks()) { tr.onended = null; tr.stop(); }
    mic = null;
  }

  // Opens the microphone ahead of the agent asking for it, so that the first
  // words are not lost; closes it again when it does not ask.
  function warm(ms) {
    if (!on()) return;
    warmUntil = Date.now() + ms;
    clearTimeout(warmTimer);
    warmTimer = setTimeout(settle, ms + 20);
    if (!android) audio().catch(() => {});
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
      // The network, not the agent: a call goes on over a new socket.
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
      want = { key, agent: m.agent, mic: m.mic, speaker: m.speaker };
      // What it was opened early for is here: from now on the agent decides.
      if (m.mic) warmUntil = 0;
      if (calling?.key === key) called("");
      if (offer?.key === key) offer = null;
      settle();
    } else {
      if (want?.key === key) end();
      // A dictation on another device is over in seconds; a call, or one
      // that no device feeds, can be brought here.
      if (uses && (!m.owner || (m.mic && m.speaker))) offer = { key, agent: m.agent, free: !m.owner };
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
      // On Android openMic does it, unless there is no microphone to wait for.
      if (!android || mic || problem || !needMic()) audio().catch((err) => { problem = `audio: ${err.message}`; paint(); });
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
    for (const p of panes) paintButton(p);
    const call = want?.mic && want.speaker;
    let text = "", live = false;
    const acts = [];
    if (problem) text = problem;
    else if (want) {
      live = !!mic && !muted && ws?.readyState === WebSocket.OPEN;
      text = lostAt ? "reconnecting" : want.mic && !mic ? "opening the microphone" : muted ? "muted" : call ? "on a call" : want.mic ? "listening" : "speaking";
    } else if (note) text = note;
    else if (calling) {
      live = !!mic;
      text = `calling ${AGENT_LABELS[calling.agent]}`;
    } else if (offer) {
      text = offer.free ? `${AGENT_LABELS[offer.agent] || "Claude"} wants a microphone` : "on a call on another device";
      acts.push("take");
    } else if (mic) { text = "microphone on"; live = true; }
    if (want?.speaker && graph?.ctx.state === "suspended") acts.push("sound");
    if (call) acts.push(muted ? "unmute" : "mute", "hang up");
    if (note && !want && !problem) acts.push("ok");
    const key = want?.key || calling?.key || offer?.key || "";
    const now = JSON.stringify([text, live, acts, key]);
    if (now === painted) return;
    painted = now;
    pill.hidden = !text;
    pill.classList.toggle("live", live);
    pill.classList.toggle("bad", !!problem || acts.includes("ok"));
    const label = document.createElement("span");
    label.className = "v-text";
    label.textContent = key && (call || offer) && !acts.includes("ok") ? `${key} · ${text}` : text;
    pill.replaceChildren(label, ...acts.map((a) => ({
      ok: () => button("ok", "", () => say("")),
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

  // Not over a pane's socket: the pane may show another session by now.
  function hangUp() {
    api(keyApi(want.key, "/voice"), { method: "DELETE" }).catch(() => {});
  }

  function take() {
    const p = panes.find((x) => x.session === offer?.key && x.ws?.readyState === WebSocket.OPEN);
    if (!p) return;
    warm(4000); // inside the tap: browsers that want one are satisfied
    p.ws.send('{"type":"voice-take"}');
  }

  // --- the button in a pane's head, for Claude and for Codex. A tap calls
  // the agent, or hangs up; the daemon knows how for each. Holding it dictates
  // instead, where Claude has that on: it presses Claude's dictation key, held
  // down (a run of spaces) or once at either end.

  const agentOf = (p) => allSessions().find((s) => s.key === p.session)?.agent?.agent;
  const callable = (p) => ["claude-code", "codex"].includes(agentOf(p));
  const dictates = (p) => !!p.voiceKey && agentOf(p) === "claude-code";
  const inCall = (key) => !!(want?.key === key && want.mic && want.speaker);

  let press = null; // the button is down: { pane, timer, held }
  let pressedAt = 0;
  let calling = null; // a call was asked for: { key, agent, timer }
  let talk = null; // dictating with the button

  function paintButton(p) {
    const b = p.el.querySelector(".p-mic");
    b.hidden = !(on() && p.voiceKey != null && p.session && !p.view && callable(p));
    if (b.hidden) return;
    const busy = calling?.key === p.session, call = inCall(p.session);
    b.classList.toggle("armed", call || talk?.pane === p || (!!want?.mic && want.key === p.session));
    b.classList.toggle("calling", busy);
    const who = AGENT_LABELS[agentOf(p)];
    const title = call ? `hang up on ${who}` : busy ? `calling ${who}` : `call ${who}${dictates(p) ? ", or hold to dictate" : ""}`;
    if (b.title !== title) { b.title = title; b.setAttribute("aria-label", title); }
  }

  function pressDown(p) {
    if (press || talk || calling) return;
    press = { pane: p, held: false, timer: 0 };
    if (!dictates(p) || want?.key === p.session) return;
    press.timer = setTimeout(() => { press.held = true; talkDown(p); }, 300);
  }

  function pressUp(tapped) {
    const was = press;
    press = null;
    pressedAt = Date.now();
    if (!was) return;
    clearTimeout(was.timer);
    if (was.held) talkEnd();
    else if (tapped) tap(was.pane);
  }

  function tap(p) {
    if (inCall(p.session)) hangUp();
    else if (offer?.key === p.session) take();
    else if (want?.key !== p.session) call(p);
  }

  function call(p) {
    if (calling || p.ws?.readyState !== WebSocket.OPEN) return;
    say("");
    const c = calling = { key: p.session, agent: agentOf(p), timer: 0 };
    warm(60000); // inside the tap: browsers that want one are satisfied
    // The microphone first: the browser may have to ask for it, and without
    // it there is nothing to call with.
    openMic().then(() => {
      if (calling !== c) return;
      if (problem || p.session !== c.key || p.ws?.readyState !== WebSocket.OPEN) { called(problem || "the call did not start"); return; }
      // The daemon gives the agent 15 seconds, and says so when that was not
      // enough; a connection that broke says nothing.
      warm(20000);
      c.timer = setTimeout(() => called("the call did not start"), 20000);
      p.ws.send('{"type":"voice-call"}');
    });
    paint();
  }

  // The call is there, or it is not and this is why.
  function called(error) {
    if (!calling) return;
    clearTimeout(calling.timer);
    calling = null;
    if (error) {
      say(error);
      if (!want) { warmUntil = 0; settle(); }
    }
    paint();
  }

  let note = "", noteTimer = 0;
  function say(text) {
    note = text;
    clearTimeout(noteTimer);
    if (text) noteTimer = setTimeout(() => say(""), 12000);
    paint();
  }

  function talkDown(p) {
    const t = talk = { pane: p, key: p.session, sent: 0, timer: 0 };
    warm(6000);
    // Claude starts to listen as soon as the key is pressed; wait for the
    // microphone, so it hears the first word.
    Promise.race([openMic(), new Promise((r) => setTimeout(r, 2500))]).then(() => {
      if (talk !== t) return;
      if (problem) { talkStop(); return; }
      t.sent = Date.now();
      if (p.voiceKey === "tap") { p.send(" "); return; }
      const beat = () => {
        const listening = want?.mic && want.key === t.key;
        t.heard ||= listening;
        // Not listening (any more): these would be typed as spaces.
        if (p.session !== t.key || p.ws?.readyState !== WebSocket.OPEN || (!listening && (t.heard || Date.now() - t.sent > 2500))) { talkStop(); return; }
        p.send(" ", true);
      };
      t.timer = setInterval(beat, 40);
      beat();
    });
    paint();
  }

  // A little longer than the finger: the last syllable is still on its way.
  function talkEnd() {
    if (!talk || talk.ending) return;
    talk.ending = true;
    setTimeout(talkStop, talk.sent ? 300 : 0);
  }

  function talkStop() {
    const t = talk;
    talk = null;
    clearInterval(t?.timer);
    if (t?.sent && t.pane.voiceKey === "tap" && t.pane.session === t.key) t.pane.send(" ");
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
    if (p?.voiceKey === "hold" && dictates(p) && !p.view) warm(1500);
  }, true);

  function hello(p) {
    if (can && p.ws?.readyState === WebSocket.OPEN) p.ws.send(JSON.stringify({ type: "voice", data: prefs.voice ? page : "" }));
  }

  const api_ = {
    can,
    hello,
    message(p, m) {
      if (m.type === "voice-call") { if (calling?.key === p.session) called(m.error); return; }
      p.voiceKey = m.key;
      state(p.session, m);
    },
    bind(p) {
      const b = p.el.querySelector(".p-mic");
      b.addEventListener("pointerdown", (e) => {
        e.preventDefault(); // the terminal keeps focus, the keyboard its place
        b.setPointerCapture?.(e.pointerId);
        pressDown(p);
      });
      b.addEventListener("pointerup", () => pressUp(true));
      b.addEventListener("pointercancel", () => pressUp(false));
      // From the keyboard, or a screen reader: no pointer comes with it.
      b.addEventListener("click", () => { if (Date.now() - pressedAt > 700) tap(p); });
      b.addEventListener("contextmenu", (e) => e.preventDefault());
    },
    refresh() { for (const p of panes) paintButton(p); },
    // The setting changed.
    apply() {
      if (!prefs.voice) { called(""); offer = null; warmUntil = 0; end(); }
      for (const p of panes) hello(p);
      paint();
    },
    debug: () => ({ want, offer, mic: !!mic, muted, problem, ctx: graph?.ctx.state, rate: graph?.ctx.sampleRate, ws: ws?.readyState, page }),
  };
  // Panes made and connected before this file was in.
  for (const p of panes) { api_.bind(p); hello(p); }
  return api_;
})();
