'use strict';

const assert = require('assert');
// Test packets for exercising the browser parser independently of the server.
function encodeOpusConfigFrame({ inputSampleRate, channels, frameDurationMs, description }) {
  const frame = Buffer.alloc(13);
  frame.write('OPC1');
  frame.writeUInt32LE(inputSampleRate, 4);
  frame[8] = channels;
  frame.writeUInt16LE(frameDurationMs, 9);
  frame.writeUInt16LE(description.length, 11);
  return Buffer.concat([frame, description]);
}

function encodeOpusPacketFrame({ sequence, timestampUs, resume, data }) {
  const timed = timestampUs !== undefined;
  const frame = Buffer.alloc(timed ? 17 : 8);
  frame.write(timed ? 'OPU2' : 'OPU1');
  frame.writeUInt32LE(sequence, 4);
  if (timed) {
    frame.writeDoubleLE(timestampUs, 8);
    frame[16] = Number(Boolean(resume));
  }
  return Buffer.concat([frame, data]);
}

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

  const { MonoPcmRingBuffer } = await import('../assets/audio-ring-buffer.mjs');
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
  // Repeated late UDP datagrams on a continuous stream. Render on the
  // worklet clock so the test does not depend on OS scheduling.
  for (const duration of [100, 125]) {
    const jitter = new MonoPcmRingBuffer({ inputSampleRate: 8000 });
    const batch = new Float32Array(8 * duration).fill(.25);
    const out = new Float32Array(128);
    let next = 0, sent = 0;
    for (let tick = 0; tick < 22500; tick++) {
      while (tick * 128 >= next * 48) {
        jitter.resumeAfterIdle();
        jitter.appendInterleaved(batch, batch.length);
        sent++;
        next = sent * duration + (sent % 19 === 3 ? 50 : 0);
      }
      jitter.render(out, 48000);
      assert(Math.abs(jitter.lastCorrection) <= .004);
    }
    assert(jitter.underruns <= 2, 'repeated jitter should not drain every batch');
    assert.equal(jitter.droppedFrames, 0);
    assert.equal(jitter.receivedFrames, sent * batch.length);
    assert(jitter.availableFrames() < 1600);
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
