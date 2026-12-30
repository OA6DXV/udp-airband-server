'use strict';

const assert = require('assert');
const { encodeOpusConfigFrame, encodeOpusPacketFrame } = require('../lib/compressed/opus-transport');
const { createSharedOpus } = require('../lib/compressed/shared-opus');
const opusNative = require('../lib/opus-native');
const { createRawPcmFramer } = require('../lib/raw-pcm');
const { renderMultiStreamPage, renderStreamList } = require('../lib/streams');

function makeOpusHead(sampleRate = 8000) {
  const head = Buffer.alloc(19);
  head.write('OpusHead', 0, 8, 'ascii');
  head.writeUInt8(1, 8);
  head.writeUInt8(1, 9);
  head.writeUInt16LE(312, 10);
  head.writeUInt32LE(sampleRate, 12);
  head.writeInt16LE(0, 16);
  head.writeUInt8(0, 18);
  return head;
}

async function main() {
  const testStreams = [{ name: 'cuz-twr', label: 'Tower', sampleRate: 8000, channels: 1 }];
  const prefixedList = renderStreamList(testStreams, { basePath: '/opus/' });
  assert(prefixedList.includes('<base href="/opus/">'));
  assert(prefixedList.includes('href="/opus/cuz-twr"'));
  assert(prefixedList.includes("location.host + '/opus/status'"));
  const prefixedMulti = renderMultiStreamPage(testStreams, { basePath: '/opus/' });
  assert(prefixedMulti.includes('<script src="assets/multi.js"></script>'));
  assert(prefixedMulti.includes('href="assets/style.css"'));
  assert(prefixedMulti.includes('data-mode="raw">RAW</button>'));
  assert(prefixedMulti.includes('data-mode="adpcm">Normal</button>'));
  assert(prefixedMulti.includes('data-mode="opus">Low Data</button>'));

  const head = makeOpusHead();
  const packet = Buffer.from([0xf8, 0xff, 0xfe]);

  const configFrame = encodeOpusConfigFrame({
    inputSampleRate: 8000,
    channels: 1,
    frameDurationMs: 20,
    description: head,
  });
  const packetFrame = encodeOpusPacketFrame({
    sequence: 7,
    data: packet,
  });
  const decoderModule = await import('../assets/opus-webcodecs.mjs');
  for (const sampleRate of [8000, 16000]) {
    const stereoHead = makeOpusHead(sampleRate);
    stereoHead[9] = 2;
    const stereoConfig = decoderModule.parseOpusTransportFrame(encodeOpusConfigFrame({
      inputSampleRate: sampleRate, channels: 2, frameDurationMs: 20, description: stereoHead,
    }));
    assert.strictEqual(stereoConfig.channels, 2);
    const encoder = opusNative.createEncoder(sampleRate, 2, sampleRate === 8000 ? 40000 : 64000);
    try {
      const input = Buffer.alloc(sampleRate / 50 * 2 * 4);
      for (let frame = 0; frame < sampleRate / 50; frame++) {
        input.writeFloatLE(0.4 * Math.sin(frame * Math.PI * 2 * 440 / sampleRate), frame * 8);
        input.writeFloatLE(0.4 * Math.sin(frame * Math.PI * 2 * 880 / sampleRate), frame * 8 + 4);
      }
      const packet = encoder.encode(input);
      assert(packet[0] & 0x04, 'native Opus packet must advertise stereo, never automatic mono');
    } finally { encoder.close(); }
  }
  const parsedConfig = decoderModule.parseOpusTransportFrame(configFrame);
  assert.strictEqual(parsedConfig.type, 'config');
  assert.strictEqual(parsedConfig.inputSampleRate, 8000);
  assert.strictEqual(parsedConfig.frameDurationMs, 20);
  const parsedPacket = decoderModule.parseOpusTransportFrame(packetFrame);
  assert.strictEqual(parsedPacket.sequence, 7);
  assert.strictEqual(parsedPacket.timestampUs, 140000);
  assert.strictEqual(parsedPacket.durationUs, 20000);
  assert.deepStrictEqual(Buffer.from(parsedPacket.data), packet);

  class FakeEncodedAudioChunk {
    constructor(fields) { Object.assign(this, fields); }
  }
  class FakeAudioData {
    constructor(timestamp) {
      this.timestamp = timestamp;
      this.numberOfFrames = 960;
      this.numberOfChannels = 1;
      this.sampleRate = 48000;
      this.closed = false;
    }
    copyTo(destination) { destination.fill(0.25); }
    close() { this.closed = true; }
  }
  class FakeAudioDecoder {
    static async isConfigSupported(config) {
      return { supported: config.codec === 'opus' && config.sampleRate === 48000 && config.numberOfChannels === 1 };
    }
    constructor({ output, error }) {
      this.output = output;
      this.error = error;
      this.state = 'unconfigured';
      this.decodeQueueSize = 0;
    }
    configure(config) {
      this.config = config;
      this.state = 'configured';
    }
    decode(chunk) { this.output(new FakeAudioData(chunk.timestamp)); }
    close() { this.state = 'closed'; }
  }
  const pcm = [];
  const decoder = new decoderModule.OpusWebCodecsDecoder({
    AudioDecoderCtor: FakeAudioDecoder,
    EncodedAudioChunkCtor: FakeEncodedAudioChunk,
    onPcm: (...args) => pcm.push(args),
  });
  await decoder.push(configFrame);
  await decoder.push(packetFrame);
  assert.strictEqual(pcm.length, 1);
  assert.strictEqual(pcm[0][1], 960);
  assert.strictEqual(pcm[0][2], 48000);
  assert.strictEqual(pcm[0][3], 1);
  assert.strictEqual(pcm[0][0][0], 0.25);
  assert.strictEqual(decoder.diagnostics().decodedSamples, 960);
  assert.strictEqual(decoder.diagnostics().droppedPackets, 0);
  await decoder.push(encodeOpusPacketFrame({ sequence: 8, timestampUs: 60000000, resume: true, data: packet }));
  assert.strictEqual(pcm.length, 2, 'an intentional minute-long pause must not allocate or replay that silence');
  assert.strictEqual(pcm[1][4].resume, true);
  assert.strictEqual(decoder.diagnostics().missingPackets, 0, 'idle time is not packet loss');
  decoder.close();

  class RebasingAudioDecoder extends FakeAudioDecoder {
    decode() {
      this.output(new FakeAudioData(this.outputClock || 0));
      this.outputClock = (this.outputClock || 0) + 20000;
    }
  }
  const rebasedOutput = [];
  const rebasedDecoder = new decoderModule.OpusWebCodecsDecoder({
    AudioDecoderCtor: RebasingAudioDecoder, EncodedAudioChunkCtor: FakeEncodedAudioChunk,
    onPcm: (...args) => rebasedOutput.push(args),
  });
  await rebasedDecoder.push(configFrame);
  await rebasedDecoder.push(encodeOpusPacketFrame({ sequence: 0, timestampUs: 1000000, resume: true, data: packet }));
  await rebasedDecoder.push(encodeOpusPacketFrame({ sequence: 1, timestampUs: 60000000, resume: true, data: packet }));
  assert(rebasedOutput.every(args => args[4].resume), 'resume markers must survive WebCodecs timestamp rebasing');
  assert.strictEqual(rebasedOutput.length, 2);
  assert.strictEqual(rebasedDecoder.diagnostics().concealedSamples, 0);
  rebasedDecoder.close();

  // Configuration can be asynchronous. Any bounded-queue loss must be visible,
  // even when the incoming wire sequence has no missing packets.
  let resolveSupport;
  class DelayedAudioDecoder extends FakeAudioDecoder {
    static isConfigSupported() {
      return new Promise((resolve) => { resolveSupport = resolve; });
    }
  }
  const delayedDecoder = new decoderModule.OpusWebCodecsDecoder({
    AudioDecoderCtor: DelayedAudioDecoder,
    EncodedAudioChunkCtor: FakeEncodedAudioChunk,
  });
  const configuring = delayedDecoder.push(configFrame);
  for (let sequence = 0; sequence < 20; sequence += 1) {
    delayedDecoder.push(encodeOpusPacketFrame({ sequence, data: packet }));
  }
  assert.strictEqual(delayedDecoder.diagnostics().receivedPackets, 20);
  assert.strictEqual(delayedDecoder.diagnostics().droppedPackets, 4);
  assert.strictEqual(delayedDecoder.diagnostics().missingPackets, 0);
  resolveSupport({ supported: true });
  await configuring;
  assert.strictEqual(delayedDecoder.diagnostics().submittedPackets, 16);
  assert.strictEqual(delayedDecoder.diagnostics().decodedSamples, 16 * 960);
  await delayedDecoder.push(encodeOpusPacketFrame({ sequence: 19, data: packet }));
  assert.strictEqual(delayedDecoder.diagnostics().duplicatePackets, 1);
  await delayedDecoder.push(encodeOpusPacketFrame({ sequence: 21, data: packet }));
  assert.strictEqual(delayedDecoder.diagnostics().missingPackets, 1);
  assert.strictEqual(delayedDecoder.diagnostics().concealedSamples, 960);
  delayedDecoder.close();

  assert(opusNative.isAvailable(), 'native libopus addon must be built before running the tests');
  for (const sampleRate of [8000, 16000]) {
    const encoder = opusNative.createEncoder(sampleRate, 1, sampleRate === 8000 ? 12000 : 32000);
    const encoded = encoder.encode(Buffer.alloc(sampleRate / 50 * 4));
    assert(encoded.length > 0 && encoded.length < 4000);
    assert.throws(() => encoder.encode(Buffer.alloc(4)), /20 ms/);
    encoder.close();
    assert.throws(() => encoder.encode(Buffer.alloc(sampleRate / 50 * 4)), /closed/);
  }

  const timers = [];
  let creations = 0;
  let closes = 0;
  let encodes = 0;
  const stream = { name: 'tower', sampleRate: 8000, channels: 1, lastUdpAt: Date.now() };
  const shared = createSharedOpus({
    createEncoder: () => {
      creations += 1;
      return { encode: () => { encodes += 1; return Buffer.from([0xf8, 0xff, 0xfe]); }, close: () => { closes += 1; } };
    },
    sendWsBinary: (socket, data) => { socket.frames.push(Buffer.from(data)); return true; },
    setTimer: (callback, ms) => {
      const timer = { callback, ms, cancelled: false };
      timers.push(timer);
      return timer;
    },
    clearTimer: (timer) => { timer.cancelled = true; },
  });
  const client = (id) => ({ clientId: id, socket: { destroyed: false, writableLength: 0, frames: [] }, droppedBytes: 0 });
  const firstClient = client('first');
  const secondClient = client('second');
  shared.attach(stream, firstClient);
  shared.attach(stream, secondClient);
  assert.strictEqual(creations, 1, 'listeners must share one encoder');
  shared.writeInput(stream, Buffer.alloc(640));
  assert.strictEqual(encodes, 1, 'one input frame must be encoded once');
  assert.deepStrictEqual(firstClient.socket.frames[1], secondClient.socket.frames[1]);
  shared.detach(stream, firstClient);
  assert.strictEqual(timers.length, 0, 'encoder must stay active with one listener');
  shared.detach(stream, secondClient);
  assert.strictEqual(timers.length, 1);
  assert.strictEqual(timers[0].ms, 10000);
  const returningClient = client('returning');
  shared.attach(stream, returningClient);
  assert.strictEqual(creations, 1, 'returning listener must reuse the encoder');
  assert(timers[0].cancelled);
  timers[0].callback();
  assert(shared.hasSession(stream), 'stale grace timer must not close a reused encoder');
  shared.detach(stream, returningClient);
  timers[1].callback();
  assert.strictEqual(closes, 1, 'encoder must close after the grace period');
  assert(!shared.hasSession(stream));
  shared.attach(stream, client('new'));
  assert.strictEqual(creations, 2, 'a new listener after grace needs a new encoder');
  shared.closeStream(stream);

  const framer = createRawPcmFramer({ frameMs: 20, now: () => 1000 });
  const frames8k = framer.push({ sampleRate: 8000, channels: 1 }, Buffer.alloc(640));
  assert.strictEqual(frames8k.length, 1);
  assert.strictEqual(frames8k[0].length, 640);
  const frames16k = framer.push({ sampleRate: 16000, channels: 1 }, Buffer.alloc(1280));
  assert.strictEqual(frames16k.length, 1);
  assert.strictEqual(frames16k[0].length, 1280);

  // Feed 100 ms UDP batches while the server checks for silence every 20 ms.
  // Input delivery must not schedule any additional media timers.
  for (const [sampleRate, channels] of [[8000, 1], [16000, 2]]) {
    let time = 1000;
    const pending = [];
    const encoded = [];
    let dropped = 0;
    const testStream = { name: 'batched', sampleRate, channels };
    const transport = createSharedOpus({
      now: () => time,
      setTimer: (callback, delay) => {
        const timer = { callback, at: time + delay + 1, cancelled: false };
        pending.push(timer);
        return timer;
      },
      clearTimer: (timer) => { timer.cancelled = true; },
      logger: { info: () => {}, warn: (event, data) => { dropped += data.frames; } },
      createEncoder: () => ({
        encode: (frame) => { encoded.push(frame.readFloatLE(0)); return Buffer.from([0xf8]); },
        close: () => {},
      }),
      sendWsBinary: () => true,
    });
    transport.attach(testStream, client('batched'));
    const input = Buffer.alloc(sampleRate / 10 * channels * 4);
    for (let offset = 0; offset < input.length; offset += 4) input.writeFloatLE(0.25, offset);
    for (; time < 11000; time += 1) {
      for (const timer of pending.filter((item) => !item.cancelled && item.at <= time)) {
        timer.cancelled = true;
        timer.callback();
      }
      // Check silence first, including at the instant the next batch arrives.
      if (time > 1000 && time % 20 === 0) transport.reportDiagnostics([testStream]);
      if (time % 100 === 0) transport.writeInput(testStream, input);
    }
    assert.strictEqual(pending.length, 0, 'only the browser should pace media playback');
    assert.strictEqual(dropped, 0, 'regular UDP batches must not lose source frames');
    assert.strictEqual(encoded.filter((value) => value === 0.25).length, 500);
    assert(encoded.every((value) => value === 0.25), 'silence must not interrupt real audio');
    assert.strictEqual(transport.getDiagnostics(testStream).unaccountedInputSamples, 0);
    time = 11140;
    transport.reportDiagnostics([testStream]);
    assert.strictEqual(encoded.length, 500, 'UDP inactivity must not generate any audio');
    transport.closeStream(testStream);
  }

  // Reproduce an event-loop stall / burst larger than the former 200 ms queue.
  // All frames must be encoded before writeInput returns, in original order.
  for (const [sampleRate, channels] of [[8000, 1], [16000, 2]]) {
    let time = 1000;
    const encoded = [];
    const testStream = { name: 'burst', sampleRate, channels };
    const transport = createSharedOpus({
      now: () => time,
      createEncoder: () => ({
        encode: (frame) => { encoded.push(frame.readFloatLE(0)); return packet; },
        close: () => {},
      }),
      sendWsBinary: () => true,
    });
    transport.attach(testStream, client('burst'));
    const frameBytes = sampleRate / 50 * channels * 4;
    const batch = Buffer.alloc(25 * frameBytes);
    for (let frame = 0; frame < 25; frame += 1) {
      for (let offset = 0; offset < frameBytes; offset += 4) batch.writeFloatLE(frame / 32, frame * frameBytes + offset);
    }
    transport.writeInput(testStream, batch);
    assert.deepStrictEqual(encoded, Array.from({ length: 25 }, (_, i) => i / 32));
    time += 300;
    transport.writeInput(testStream, batch);
    assert.strictEqual(encoded.length, 50, 'an input burst after a stall must not lose any frames');
    let diagnostics = transport.getDiagnostics(testStream);
    assert.strictEqual(diagnostics.inputSamples, sampleRate);
    assert.strictEqual(diagnostics.encodedInputSamples, sampleRate);
    assert.strictEqual(diagnostics.unaccountedInputSamples, 0);
    assert.strictEqual(diagnostics.silenceFrames, 0);
    // Late timer: flush the old partial frame before accepting another burst.
    transport.writeInput(testStream, batch.subarray(0, frameBytes / 2));
    time += 1000;
    transport.reportDiagnostics([testStream]);
    transport.writeInput(testStream, batch.subarray(frameBytes / 2, frameBytes));
    diagnostics = transport.getDiagnostics(testStream);
    assert.strictEqual(diagnostics.pendingInputSamples, sampleRate / 100);
    assert.strictEqual(diagnostics.encodedInputSamples, sampleRate + sampleRate / 100);
    assert.strictEqual(diagnostics.paddedSamples, sampleRate / 100);
    assert.strictEqual(diagnostics.unaccountedInputSamples, 0);
    assert.strictEqual(diagnostics.unaccountedInputSamples, 0);
    assert.strictEqual(diagnostics.silenceFrames, 0);
    assert.strictEqual(diagnostics.skippedSilenceFrames, 0);
    transport.closeStream(testStream);
  }

  // Idle listeners receive configuration only, regardless of diagnostics ticks.
  {
    let time = 1000;
    let encodes = 0;
    const testStream = { name: 'silent', sampleRate: 8000, channels: 1 };
    const transport = createSharedOpus({
      now: () => time,
      createEncoder: () => ({ encode: () => { encodes += 1; return packet; }, close: () => {} }),
      sendWsBinary: () => true,
    });
    transport.attach(testStream, client('silent'));
    transport.reportDiagnostics([testStream]);
    for (let tick = 1; tick <= 500; tick += 1) {
      time = 1000 + tick * 20 + tick % 2;
      transport.reportDiagnostics([testStream]);
    }
    assert.strictEqual(encodes, 0, 'UDP silence must consume no encoder work');
    assert.strictEqual(transport.getDiagnostics(testStream).skippedSilenceFrames, 0);
    transport.closeStream(testStream);
  }

  const { MonoPcmRingBuffer } = await import('../assets/audio-ring-buffer.mjs');
  for (const rate of [8000, 16000]) {
    for (const channels of [1, 2]) {
      const stream = { name: 'tail', sampleRate: rate, channels };
      const timers = new Set();
      const sent = [];
      const transport = createSharedOpus({
        setTimer(fn) { timers.add(fn); return fn; },
        clearTimer(fn) { timers.delete(fn); },
        sendWsBinary(socket, data) { sent.push(data); return true; },
      });
      transport.attach(stream, client('tail'));
      const samples = rate / 8;
      const pcm = new Float32Array(samples * channels).fill(.2);
      if (channels === 2) transport.writeInput(stream, Buffer.alloc(4));
      transport.writeInput(stream, Buffer.from(pcm.buffer));
      assert.equal(sent.length, 7, 'config and six complete packets delivered immediately');
      assert.equal(timers.size, 1);
      const [finish] = timers;
      finish();
      assert.equal(sent.length, 8, 'one final packet covers 5 ms and codec delay');
      assert.equal(timers.size, 0, 'no continuous silence timer');
      const stats = transport.getDiagnostics(stream);
      assert.equal(stats.encodedInputSamples, samples);
      assert.equal(stats.pendingInputSamples, 0);
      assert.equal(stats.unaccountedInputSamples, 0);
      transport.writeInput(stream, Buffer.from(pcm.buffer));
      finish();
      assert.equal(sent.length, 14, 'a stale callback cannot interrupt the next burst');
      assert.equal(sent[8][16], 1);
      transport.closeStream(stream);
      assert.equal(timers.size, 0);
    }
  }
  // Exercise the actual processor for both RAW and ADPCM, without a resume flag.
  let Processor;
  globalThis.sampleRate = 48000;
  globalThis.AudioWorkletProcessor = class { port = { postMessage() {} }; };
  globalThis.registerProcessor = (_, implementation) => { Processor = implementation; };
  await import('../assets/audio-worklet.mjs');
  for (const duration of [20, 40, 80, 125]) {
    const processor = new Processor();
    processor.handleMessage({ type: 'configure', inputSampleRate: 8000, channels: 2 });
    for (let pass = 0; pass < 2; pass++) {
      const frames = duration * 8;
      const pcm = new Float32Array(frames * 2);
      for (let i = 0; i < frames; i++) pcm[i * 2] = .5;
      processor.handleMessage({ type: 'samples', frames, channels: 2, buffer: pcm.buffer });
      const left = new Float32Array(128), right = new Float32Array(128);
      let audible = 0;
      for (let i = 0; i < 120; i++) {
        processor.process([], [[left, right]]);
        audible += left.filter(value => value > .4).length;
        assert(!right.some(Boolean));
      }
      assert(Math.abs(audible - duration * 48) < duration * 48 * .004 + 2);
      assert.equal(processor.ring.availableFrames(), 0);
    }
  }
  {
    const resumedRing = new MonoPcmRingBuffer({ inputSampleRate: 8000, channels: 1, targetLatencyMs: 100 });
    const real = new Float32Array(160).fill(0.25);
    for (let burst = 0; burst < 2; burst += 1) {
      resumedRing.resumeAfterIdle();
      resumedRing.appendInterleaved(real, 160);
      const output = new Float32Array(1200);
      resumedRing.render(output, 8000);
      const firstAudio = output.findIndex((value) => value > 0.01);
      assert(firstAudio >= 795 && firstAudio <= 805, 'resume latency must remain at the existing 100 ms queue target');
      assert(output.filter((value) => value > 0.01).length >= 158, 'even a single 20 ms transmission must be played in full');
      assert.strictEqual(resumedRing.started, false);
      resumedRing.render(new Float32Array(2000), 8000);
    }
  }
  {
    const jitter = new MonoPcmRingBuffer({ inputSampleRate: 8000 });
    const batch = new Float32Array(800).fill(.25);
    const receive = () => { jitter.resumeAfterIdle(); jitter.appendInterleaved(batch, 800); };
    receive();
    const start = new Float32Array(1600);
    jitter.render(start, 8000);
    assert(start.findIndex(value => value > .1) <= 240);
    assert.equal(jitter.started, false);
    receive();
    receive();
    const recovered = new Float32Array(640);
    jitter.render(recovered, 8000);
    assert(recovered.every(value => value > .1), 'resume immediately after a short stall');
    receive();
    receive();
    assert.equal(jitter.droppedFrames, 0, 'packet bunching after a stall must not force a queue reset');
  }
  const ring = new MonoPcmRingBuffer({ inputSampleRate: 8000, channels: 2, targetLatencyMs: 20, highWaterMs: 100 });
  const stereo = new Float32Array(160 * 2);
  for (let index = 0; index < stereo.length; index += 2) {
    stereo[index] = 0.5;
    stereo[index + 1] = -0.5;
  }
  ring.appendInterleaved(stereo, 160, 2);
  assert.strictEqual(ring.availableFrames(), 160, 'ring buffer must count frames rather than individual channel samples');
  const output = [new Float32Array(128), new Float32Array(128)];
  ring.render(output, 48000);
  const firstReadFrame = ring.readFrame;
  ring.render(output, 48000);
  assert(ring.readFrame > firstReadFrame, 'resampler phase must persist across process blocks');
  assert(Math.abs(ring.lastCorrection) <= 0.004, 'drift correction must remain bounded');
  assert(output[0].every((sample) => sample === 0.5), 'left channel must remain independent');
  assert(output[1].every((sample) => sample === -0.5), 'right channel must remain independent');
  assert.strictEqual(ring.diagnostics().receivedFrames, 160);
  assert.strictEqual(ring.diagnostics().renderedFrames, 256);
  assert(ring.diagnostics().consumedFrames > 0);
  assert.strictEqual(ring.diagnostics().droppedFrames, 0);
  const bunched = new MonoPcmRingBuffer({ inputSampleRate: 8000 });
  bunched.appendInterleaved(new Float32Array(3200), 3200);
  for (let i = 0; i < 25; i++) bunched.render(new Float32Array(128), 8000);
  assert.equal(bunched.droppedFrames, 0, 'a transient 400 ms batch drains without losing audio');
  const sustained = new MonoPcmRingBuffer({ inputSampleRate: 8000 });
  sustained.appendInterleaved(new Float32Array(3200), 3200);
  for (let i = 0; i < 14; i++) {
    sustained.render(new Float32Array(128), 8000);
    sustained.appendInterleaved(new Float32Array(128), 128);
  }
  assert.equal(sustained.overflows, 1, 'sustained excess latency must remain bounded');
  const overflowing = new MonoPcmRingBuffer({ inputSampleRate: 8000, targetLatencyMs: 20, highWaterMs: 100 });
  overflowing.appendInterleaved(new Float32Array(1300), 1300);
  assert.strictEqual(overflowing.diagnostics().receivedFrames, 1300);
  assert.strictEqual(overflowing.diagnostics().droppedFrames, 1140, 'worklet backlog trimming must be measurable');

  console.log('Realtime Opus transport tests passed');
}

main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
