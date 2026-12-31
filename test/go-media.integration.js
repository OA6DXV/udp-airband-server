'use strict';

const assert = require('node:assert/strict');
const dgram = require('node:dgram');
const { once } = require('node:events');
const { setTimeout: delay } = require('node:timers/promises');
const { createGoMedia } = require('../lib/go-media');
const { ADPCM_FRAME_MS } = require('../lib/audio-profiles');
const { encodeAdpcmFrames } = require('../lib/compressed/adpcm');

const host = '127.0.0.1';
const close = socket => new Promise(resolve => socket.close(resolve));

function bind(socket, port = 0) {
  return new Promise((resolve, reject) => {
    socket.once('error', reject);
    socket.bind(port, host, resolve);
  });
}

async function main() {
  const media = createGoMedia(message => { throw new Error(message); });
  const source = dgram.createSocket('udp4');
  let count = 0;

  async function exercise(sampleRate, channels) {
    const stream = { sampleRate, channels, adpcmSequence: 0xfffffffe, opusClients: new Set() };
    const socket = media.createSocket(stream);
    const port = await bind(socket);
    const duplicate = media.createSocket(stream);
    await assert.rejects(bind(duplicate, port));
    await close(duplicate);

    async function check(frames, enabled) {
      const pcm = Buffer.alloc(frames * channels * 4);
      let peak = 0;
      for (let i = 0; i < frames * channels; i++) {
        const value = Math.fround(1.1 * Math.sin((i + 1) * (i % 2 ? 0.63 : 0.21)));
        peak = Math.max(peak, Math.abs(value));
        pcm.writeFloatLE(value, i * 4);
      }
      const response = once(socket, 'message', { signal: AbortSignal.timeout(2000) });
      source.send(pcm, port, host);
      const [raw, packet] = await response;
      assert.deepEqual(raw, pcm);
      assert.equal(packet.peak, Math.min(1, peak));
      const expected = enabled ? encodeAdpcmFrames(stream, pcm, ADPCM_FRAME_MS) : [];
      assert.equal(packet.frames.length, expected.length);
      for (let i = 0; i < expected.length; i++) {
        assert.deepEqual(packet.frames[i], expected[i]);
        count++;
      }
    }

    // Reject incomplete samples or stereo pairs. Idle encoders emit no frames.
    source.send(Buffer.alloc(channels * 4 - 1), port, host);
    await check(5, false);
    socket.setAdpcm(true);
    await once(socket, 'subscription');
    for (const frames of [1, 2, 19, sampleRate / 8, 641, Math.floor(65507 / (channels * 4))]) {
      await check(frames, true);
    }
    socket.setAdpcm(false);
    await once(socket, 'subscription');
    await check(100, false);
    await delay(520);
    socket.setAdpcm(true);
    await once(socket, 'subscription');
    await check(41, true);
    await close(socket);
    const replacement = media.createSocket(stream);
    await bind(replacement, port);
    await close(replacement);
  }

  try {
    await Promise.all([exercise(8000, 1), exercise(8000, 2), exercise(16000, 1), exercise(16000, 2)]);
    console.log('Go media passed. RAW and ' + count + ' ADP1 frames matched Node byte for byte.');
  } finally {
    source.close();
    assert.equal(await media.stop(), 0);
  }
}

main().catch(error => { console.error(error); process.exitCode = 1; });
