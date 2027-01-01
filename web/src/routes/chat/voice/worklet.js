/**
 * The audio side of a voice call, on the browser's audio thread.
 *
 * Two processors:
 * - janus-mic: the microphone at whatever rate the device has, turned into
 *   24 kHz mono 16-bit PCM, 40 ms at a time, with its loudness.
 * - janus-speaker: speech from Janus behind a small buffer that evens out the
 *   network. It can be emptied at once, and it reports which parts of the
 *   stream were really played: that is how Janus knows what was heard.
 *
 * This file is loaded as it is (an AudioWorklet cannot use the app's bundle),
 * so it imports nothing.
 */

/* global AudioWorkletProcessor, registerProcessor, sampleRate */

const RATE = 24000;
const CHUNK = 960; // 40 ms

/**
 * Changes a sample rate. A windowed sinc: plain interpolation would fold
 * everything above 12 kHz back into the speech.
 */
class Resampler {
  constructor(from, to) {
    this.step = from / to;
    this.half = Math.ceil(12 * Math.max(1, this.step));
    this.history = new Float32Array(2 * this.half);
    this.at = 0; // place of the next output sample, from the start of history
    const cut = 0.92 * Math.min(1, to / from);
    this.fine = 128;
    this.table = new Float32Array(this.half * this.fine + 2);
    for (let i = 0; i < this.table.length; i++) {
      const x = i / this.fine;
      const w = x >= this.half ? 0 : 0.5 + 0.5 * Math.cos((Math.PI * x) / this.half);
      this.table[i] = w * (x === 0 ? cut : Math.sin(Math.PI * cut * x) / (Math.PI * x));
    }
  }

  push(input) {
    if (this.step === 1) return input.slice();
    const all = new Float32Array(this.history.length + input.length);
    all.set(this.history);
    all.set(input, this.history.length);
    const out = [];
    let at = this.at;
    while (at + 2 * this.half < all.length) {
      const middle = at + this.half;
      const first = Math.floor(middle) - this.half + 1;
      let sum = 0;
      for (let i = Math.max(0, first); i < first + 2 * this.half && i < all.length; i++) {
        const d = Math.abs(i - middle) * this.fine;
        const n = d | 0;
        if (n + 1 < this.table.length) sum += all[i] * (this.table[n] + (d - n) * (this.table[n + 1] - this.table[n]));
      }
      out.push(sum);
      at += this.step;
    }
    const keep = Math.min(Math.floor(at), all.length);
    this.history = all.slice(keep);
    this.at = at - keep;
    return Float32Array.from(out);
  }
}

function loudness(samples) {
  let sum = 0;
  for (const s of samples) sum += s * s;
  return samples.length ? Math.sqrt(sum / samples.length) : 0;
}

class Microphone extends AudioWorkletProcessor {
  constructor() {
    super();
    this.resampler = new Resampler(sampleRate, RATE);
    this.chunk = new Float32Array(CHUNK);
    this.filled = 0;
  }

  process(inputs) {
    const channels = inputs[0];
    if (!channels || channels.length === 0) return true;
    let mono = channels[0];
    if (channels.length > 1) {
      mono = new Float32Array(channels[0].length);
      for (const c of channels) for (let i = 0; i < mono.length; i++) mono[i] += c[i] / channels.length;
    }
    for (const s of this.resampler.push(mono)) {
      this.chunk[this.filled++] = s;
      if (this.filled === CHUNK) this.send();
    }
    return true;
  }

  send() {
    const pcm = new Int16Array(CHUNK);
    for (let i = 0; i < CHUNK; i++) pcm[i] = Math.max(-32768, Math.min(32767, Math.round(this.chunk[i] * 32767)));
    this.port.postMessage({ pcm: pcm.buffer, level: loudness(this.chunk) }, [pcm.buffer]);
    this.filled = 0;
  }
}

/** Speech waits until this much of it is there, or until it is this old. */
const BUFFER_MS = 80;
const PATIENCE_MS = 120;
/** How often the page hears what was played. */
const REPORT_MS = 100;

class Speaker extends AudioWorkletProcessor {
  constructor() {
    super();
    this.perMs = sampleRate / 1000;
    this.empty();
    this.spans = [];
    this.sum = 0;
    this.count = 0;
    this.port.onmessage = (e) => {
      const m = e.data;
      if (m.flush) this.empty();
      else if (m.hold !== undefined) this.held = m.hold;
      else if (m.pcm) this.add(m.at, new Int16Array(m.pcm));
    };
  }

  empty() {
    this.queue = []; // {at, samples, next}
    this.waiting = 0; // samples queued
    this.playing = false;
    this.held = false; // silent for a moment, and nothing is lost
    this.waited = 0;
    this.resampler = new Resampler(RATE, sampleRate);
    this.expected = -1;
  }

  add(at, pcm) {
    const input = new Float32Array(pcm.length);
    for (let i = 0; i < pcm.length; i++) input[i] = pcm[i] / 32768;
    // Speech that was dropped on the way leaves a gap: do not smear over it.
    if (this.expected >= 0 && Math.abs(at - this.expected) > 5) this.resampler = new Resampler(RATE, sampleRate);
    this.expected = at + (pcm.length * 1000) / RATE;
    const samples = this.resampler.push(input);
    this.queue.push({ at, samples, next: 0 });
    this.waiting += samples.length;
  }

  process(_inputs, outputs) {
    const out = outputs[0];
    const first = out[0];
    if (!first) return true;
    if (!this.playing && this.waiting > 0) {
      this.waited += first.length;
      this.playing = this.waiting >= BUFFER_MS * this.perMs || this.waited >= PATIENCE_MS * this.perMs;
    }
    let n = 0;
    while (this.playing && !this.held && n < first.length && this.queue.length > 0) {
      const head = this.queue[0];
      const take = Math.min(first.length - n, head.samples.length - head.next);
      first.set(head.samples.subarray(head.next, head.next + take), n);
      this.played(head.at + head.next / this.perMs, take / this.perMs);
      head.next += take;
      n += take;
      this.waiting -= take;
      if (head.next >= head.samples.length) this.queue.shift();
    }
    if (this.queue.length === 0) {
      this.playing = false; // ran dry: fill the buffer again before going on
      this.waited = 0;
    }
    for (let c = 1; c < out.length; c++) out[c].set(first);
    for (const s of first) this.sum += s * s;
    this.count += first.length;
    if (this.count >= REPORT_MS * this.perMs) this.report();
    return true;
  }

  played(at, ms) {
    const last = this.spans[this.spans.length - 1];
    if (last && Math.abs(at - last[1]) < 3) last[1] = at + ms;
    else this.spans.push([at, at + ms]);
  }

  report() {
    this.port.postMessage({ spans: this.spans, level: Math.sqrt(this.sum / this.count) });
    // The next report goes on from here.
    this.spans = [];
    this.sum = 0;
    this.count = 0;
  }
}

registerProcessor('janus-mic', Microphone);
registerProcessor('janus-speaker', Speaker);
