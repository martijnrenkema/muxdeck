// The audio thread's half of voice.js: microphone samples out as 16-bit
// frames for the daemon, the daemon's frames in for the speaker.
const RATE = 24000; // what the daemon speaks, both ways
const FRAME = 480; // 20 ms

// Converts between sample rates with a windowed sinc. Only at work when the
// browser would not run its audio at 24 kHz (Firefox, with a microphone).
class Resampler {
  constructor(from, to) {
    this.step = from / to;
    this.taps = this.step === 1 ? 1 : 32;
    this.cut = Math.min(1, to / from) * 0.92;
    this.past = new Float32Array(this.taps);
    this.pos = 0; // of the next output sample, in input samples after `past`
    this.table = new Map();
  }
  // Filter for an output sample `frac` past an input sample.
  filter(frac) {
    const key = Math.round(frac * 64);
    let h = this.table.get(key);
    if (h) return h;
    h = new Float32Array(this.taps);
    const mid = this.taps / 2 - 1 + key / 64;
    let sum = 0;
    for (let i = 0; i < this.taps; i++) {
      const x = i - mid, w = 0.5 + 0.5 * Math.cos((2 * Math.PI * x) / this.taps);
      const a = Math.PI * x * this.cut;
      h[i] = (Math.abs(x) < 1e-9 ? 1 : Math.sin(a) / a) * w;
      sum += h[i];
    }
    for (let i = 0; i < this.taps; i++) h[i] /= sum;
    this.table.set(key, h);
    return h;
  }
  run(input) {
    if (this.step === 1) return input;
    const all = new Float32Array(this.past.length + input.length);
    all.set(this.past);
    all.set(input, this.past.length);
    const out = [];
    let at = this.pos;
    for (; Math.floor(at) + this.taps <= all.length; at += this.step) {
      const i = Math.floor(at), h = this.filter(at - i);
      let v = 0;
      for (let k = 0; k < this.taps; k++) v += all[i + k] * h[k];
      out.push(v);
    }
    const used = Math.min(Math.floor(at), all.length);
    this.past = all.slice(used);
    this.pos = at - used;
    return Float32Array.from(out);
  }
}

// What came over the network, waiting to be played. A little is held back
// before playing starts, so a late packet is not a gap; after a stall the
// pauses in the speech are shortened until the delay is gone.
class Playout {
  constructor(rate) { this.rate = rate; this.clear(); }
  clear() { this.chunks = []; this.at = 0; this.size = 0; this.going = false; }
  push(chunk) {
    if (this.size > this.rate * 0.16 && chunk.every((v) => Math.abs(v) < 0.004)) return;
    this.chunks.push(chunk);
    this.size += chunk.length;
    while (this.size > this.rate * 2) this.size -= this.chunks.shift().length - this.at, this.at = 0;
  }
  // Fills out; false while there is nothing to hear.
  pull(out) {
    if (!this.going) {
      if (this.size < this.rate * 0.06) return false;
      this.going = true;
    }
    for (let i = 0; i < out.length; i++) {
      const c = this.chunks[0];
      if (!c) { this.going = false; this.at = 0; return true; }
      out[i] = c[this.at++];
      this.size--;
      if (this.at >= c.length) { this.chunks.shift(); this.at = 0; }
    }
    return true;
  }
}

if (typeof registerProcessor === "function") registerProcessor("muxdeck-voice", class extends AudioWorkletProcessor {
  constructor() {
    super();
    this.down = new Resampler(sampleRate, RATE);
    this.up = new Resampler(RATE, sampleRate);
    this.frame = new Int16Array(FRAME);
    this.n = 0;
    this.play = new Playout(sampleRate);
    this.port.onmessage = (e) => {
      if (e.data === "clear") { this.play.clear(); return; }
      const pcm = new Int16Array(e.data);
      this.play.push(this.up.run(Float32Array.from(pcm, (v) => v / 32768)));
    };
  }
  process(inputs, outputs) {
    const mic = inputs[0]?.[0];
    if (mic) {
      for (const v of this.down.run(mic)) {
        this.frame[this.n++] = Math.max(-1, Math.min(1, v)) * 32767;
        if (this.n === FRAME) {
          this.port.postMessage(this.frame.buffer, [this.frame.buffer]);
          this.frame = new Int16Array(FRAME);
          this.n = 0;
        }
      }
    }
    const out = outputs[0];
    if (out?.[0] && this.play.pull(out[0])) for (let c = 1; c < out.length; c++) out[c].set(out[0]);
    return true;
  }
});

if (typeof module !== "undefined") module.exports = { Resampler, Playout, RATE };
