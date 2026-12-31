'use strict';

const { spawn } = require('node:child_process');
const { EventEmitter } = require('node:events');
const path = require('node:path');
const { ADPCM_FRAME_MS } = require('./audio-profiles');

function parsePacket(body, channels) {
  const peak = body.readFloatLE(0);
  const size = body.readUInt32LE(4);
  if (!size || size % (channels * 4) || size > body.length - 8) throw new Error('Invalid PCM size');
  const pcm = body.subarray(8, 8 + size);
  const frames = [];
  for (let offset = 8 + size; offset < body.length;) {
    const end = offset + body.readUInt16LE(offset + 6) + body.readUInt16LE(offset + 18);
    if (body.toString('ascii', offset, offset + 4) !== 'ADP1' || end <= offset || end > body.length) {
      throw new Error('Invalid ADP1 frame');
    }
    frames.push(body.subarray(offset, end));
    offset = end;
  }
  return { pcm, peak, frames };
}

// One local worker per server. Only bind metadata and subscription changes
// travel to stdin. Stdout events may span multiple reads or share one read.
function createGoMedia(onFailure) {
  const binary = path.join(__dirname, '..', 'build', 'airband-media');
  const child = spawn(binary, [], { stdio: ['pipe', 'pipe', 'inherit'] });
  const sockets = new Map();
  let nextId = 0;
  let pending = Buffer.alloc(0);
  let stopped = false;
  const kill = () => child.kill();
  process.once('exit', kill);

  function fail(error) {
    if (stopped) return;
    stopped = true;
    kill();
    onFailure('Go media backend: ' + error.message);
  }
  child.on('error', fail);
  child.stdin.on('error', fail);
  child.stdout.on('error', fail);
  child.once('exit', (code, signal) => {
    process.removeListener('exit', kill);
    fail(new Error('worker exited (' + (signal || code) + ')'));
  });

  child.stdout.on('data', chunk => {
    pending = pending.length ? Buffer.concat([pending, chunk]) : chunk;
    while (pending.length >= 9) {
      const kind = String.fromCharCode(pending[0]);
      const socket = sockets.get(pending.readUInt32LE(1));
      const end = 9 + pending.readUInt32LE(5);
      if (!socket || end > 128 * 1024) return fail(new Error('Invalid event header'));
      if (pending.length < end) return;
      const body = pending.subarray(9, end);
      pending = pending.subarray(end);
      if (kind === 'C') {
        sockets.delete(socket.id);
        socket.emit('close');
      } else if (kind === 'B') {
        socket.emit('listening', Number(body.toString()));
      } else if (kind === 'A') {
        socket.emit('subscription');
      } else if (kind === 'E') {
        socket.emit('error', new Error(body.toString()));
      } else if (kind === 'M') {
        let packet;
        try {
          packet = parsePacket(body, socket.channels);
        } catch (error) {
          return fail(error);
        }
        socket.emit('message', packet.pcm, packet);
      } else {
        return fail(new Error('Unknown worker event'));
      }
    }
  });

  function createSocket(stream) {
    const socket = new EventEmitter();
    const id = ++nextId;
    socket.id = id;
    socket.channels = stream.channels;
    sockets.set(id, socket);
    const command = (op, values) => child.stdin.write(JSON.stringify({ op, id, ...values }) + '\n');
    let enabled = Array.from(stream.opusClients).some(client => client.mode === 'adpcm');
    socket.bind = (port, host, callback) => {
      socket.once('listening', callback);
      command('bind', {
        port, host, channels: stream.channels, rate: stream.sampleRate,
        frameMS: ADPCM_FRAME_MS, sequence: stream.adpcmSequence, enabled,
      });
    };
    socket.setAdpcm = value => {
      if (enabled === value) return;
      enabled = value;
      command('adpcm', { enabled });
    };
    socket.close = callback => {
      socket.once('close', callback);
      command('close');
    };
    return socket;
  }

  function stop() {
    stopped = true;
    child.stdin.end();
    return new Promise(resolve => child.once('close', resolve));
  }

  return { createSocket, stop };
}

module.exports = { createGoMedia };
