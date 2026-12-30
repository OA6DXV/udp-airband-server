'use strict';

function encodeOpusConfigFrame({ inputSampleRate, channels, frameDurationMs, description }) {
  if (!Buffer.isBuffer(description) || description.length < 19 || description.length > 65535) {
    throw new RangeError('Opus identification header is invalid');
  }
  const frame = Buffer.alloc(13 + description.length);
  frame.write('OPC1', 0, 4, 'ascii');
  frame.writeUInt32LE(inputSampleRate, 4);
  frame.writeUInt8(channels, 8);
  frame.writeUInt16LE(frameDurationMs, 9);
  frame.writeUInt16LE(description.length, 11);
  description.copy(frame, 13);
  return frame;
}

function encodeOpusPacketFrame({ sequence, timestampUs, resume = false, data }) {
  if (!Buffer.isBuffer(data) || data.length === 0) throw new RangeError('Opus packet must not be empty');
  const timed = timestampUs !== undefined;
  if (timed && (!Number.isSafeInteger(timestampUs) || timestampUs < 0)) throw new RangeError('Opus timestamp is invalid');
  const headerBytes = timed ? 17 : 8;
  const frame = Buffer.alloc(headerBytes + data.length);
  frame.write(timed ? 'OPU2' : 'OPU1', 0, 4, 'ascii');
  frame.writeUInt32LE(sequence >>> 0, 4);
  if (timed) {
    frame.writeDoubleLE(timestampUs, 8);
    frame.writeUInt8(resume ? 1 : 0, 16);
  }
  data.copy(frame, headerBytes);
  return frame;
}

module.exports = { encodeOpusConfigFrame, encodeOpusPacketFrame };
