const DEFAULT_TARGET_LATENCY_MS = 100;
const DEFAULT_HIGH_WATER_MS = 320;
const DEFAULT_CAPACITY_SECONDS = 2;
const DEFAULT_MAX_DRIFT = 0.004;

export class MonoPcmRingBuffer {
  constructor(options = {}) {
    this.underruns = 0;
    this.overflows = 0;
    this.droppedFrames = 0;
    this.maxBufferedFrames = 0;
    this.lastCorrection = 0;
    this.receivedFrames = 0;
    this.consumedFrames = 0;
    this.renderedFrames = 0;
    this.underrunDroppedFrames = 0;
    this.configured = false;
    if (options.inputSampleRate !== undefined) this.configure(options);
  }

  configure({
    inputSampleRate,
    channels = 1,
    targetLatencyMs = DEFAULT_TARGET_LATENCY_MS,
    highWaterMs = DEFAULT_HIGH_WATER_MS,
    capacitySeconds = DEFAULT_CAPACITY_SECONDS,
    maxDrift = DEFAULT_MAX_DRIFT,
  }) {
    if (!Number.isInteger(inputSampleRate) || inputSampleRate < 1000 || inputSampleRate > 96000) {
      throw new RangeError('inputSampleRate must be an integer between 1000 and 96000');
    }
    if (![1, 2].includes(channels)) throw new RangeError('channels must be one or two');
    if (!Number.isFinite(targetLatencyMs) || targetLatencyMs <= 0) throw new RangeError('targetLatencyMs must be positive');
    if (!Number.isFinite(highWaterMs) || highWaterMs <= targetLatencyMs) throw new RangeError('highWaterMs must exceed targetLatencyMs');
    if (!Number.isFinite(capacitySeconds) || capacitySeconds <= highWaterMs / 1000) throw new RangeError('capacitySeconds must exceed highWaterMs');
    if (!Number.isFinite(maxDrift) || maxDrift < 0 || maxDrift > 0.02) throw new RangeError('maxDrift must be between 0 and 0.02');

    this.inputSampleRate = inputSampleRate;
    this.inputChannels = channels;
    this.targetFrames = Math.max(2, Math.round(inputSampleRate * targetLatencyMs / 1000));
    this.highWaterFrames = Math.max(this.targetFrames + 2, Math.round(inputSampleRate * highWaterMs / 1000));
    // A transport stall can dispatch several UDP batches in one render quantum.
    // Allow a short excursion before trimming, without increasing startup delay.
    this.burstAllowance = Math.round(inputSampleRate * Math.min(0.18, highWaterMs / 2000));
    this.capacityFrames = Math.max(this.highWaterFrames + 2, Math.round(inputSampleRate * capacitySeconds));
    this.maxDrift = maxDrift;
    this.buffer = new Float32Array(this.capacityFrames * channels);
    this.configured = true;
    this.reset();
  }

  reset() {
    if (!this.configured) return;
    this.readFrame = 0;
    this.writeFrame = 0;
    this.started = false;
    this.startDelay = 0;
    this.idleSeconds = Infinity;
    this.aboveLimitSeconds = 0;
    this.recoveryFrames = 0;
    this.lastCorrection = 0;
  }

  appendInterleaved(samples, frames, channels = this.inputChannels) {
    if (!this.configured) throw new Error('ring buffer is not configured');
    if (!(samples instanceof Float32Array)) throw new TypeError('samples must be a Float32Array');
    if (channels !== this.inputChannels) throw new RangeError('channel count does not match configuration');
    if (!Number.isInteger(frames) || frames < 1 || samples.length !== frames * channels) {
      throw new RangeError('sample length does not match frames and channels');
    }

    for (let frame = 0; frame < frames; frame += 1) {
      for (let channel = 0; channel < channels; channel += 1) {
        const value = samples[frame * channels + channel];
        this.buffer[(this.writeFrame % this.capacityFrames) * channels + channel] = Number.isFinite(value) ? clamp(value, -1, 1) : 0;
      }
      this.writeFrame += 1;
    }
    this.receivedFrames += frames;

    const buffered = this.availableFrames();
    this.maxBufferedFrames = Math.max(this.maxBufferedFrames, Math.min(this.capacityFrames, Math.ceil(buffered)));
    // A full UDP batch already supplies the startup queue. Leave a small
    // jitter margin instead of waiting an additional full target interval.
    if (!this.started && buffered >= this.targetFrames) this.startDelay = Math.min(this.startDelay, 0.03);
    if (buffered > Math.min(this.capacityFrames - 2, this.highWaterFrames + this.burstAllowance)) this.trimBacklog();
  }

  trimBacklog() {
    const nextReadFrame = this.writeFrame - this.targetFrames;
    this.droppedFrames += Math.max(0, Math.floor(nextReadFrame - this.readFrame));
    this.readFrame = nextReadFrame;
    this.startDelay = 0;
    this.aboveLimitSeconds = 0;
    this.overflows += 1;
  }

  resumeAfterIdle() {
    // Wait on the playback clock, not on the next UDP packet. No artificial
    // samples enter the queue, even if the entire burst is just one frame.
    if (this.configured && !this.started && !this.availableFrames()) {
      // After a brief network stall the next packets may arrive together.
      // Rebuffering on every stall compounds latency and can overflow the queue.
      const shortStall = this.idleSeconds < 0.2;
      this.startDelay = shortStall ? 0 : this.targetFrames / this.inputSampleRate;
      // A delayed UDP batch can empty the queue on every cycle when the
      // previous one was consumed too quickly. Recover while playing.
      this.recoveryFrames = shortStall ? Math.min(this.targetFrames * 0.35, this.inputSampleRate * 0.035) : 0;
    }
  }

  render(output, outputSampleRate) {
    const outputs = Array.isArray(output) ? output : [output];
    for (const plane of outputs) plane.fill(0);
    if (!outputs.length) return;
    if (!this.configured || !Number.isFinite(outputSampleRate) || outputSampleRate <= 0) return;
    let offset = 0;
    if (!this.started) {
      if (!this.availableFrames()) {
        this.idleSeconds += outputs[0].length / outputSampleRate;
        return;
      }
      offset = Math.min(outputs[0].length, Math.round(this.startDelay * outputSampleRate));
      this.startDelay = Math.max(0, this.startDelay - offset / outputSampleRate);
      if (offset === outputs[0].length) return;
      this.started = true;
    }

    if (this.availableFrames() > this.highWaterFrames) {
      this.aboveLimitSeconds += (outputs[0].length - offset) / outputSampleRate;
      if (this.aboveLimitSeconds > this.burstAllowance / this.inputSampleRate) this.trimBacklog();
    } else {
      this.aboveLimitSeconds = 0;
    }
    const target = this.targetFrames + this.recoveryFrames;
    const errorRatio = (this.availableFrames() - target) / this.targetFrames;
    this.lastCorrection = clamp(errorRatio * 0.0015, -this.maxDrift, this.maxDrift);
    const step = this.inputSampleRate / outputSampleRate * (1 + this.lastCorrection);
    for (let index = offset; index < outputs[0].length; index += 1) {
      if (this.readFrame >= this.writeFrame) {
        this.readFrame = this.writeFrame;
        this.idleSeconds = (outputs[0].length - index) / outputSampleRate;
        this.started = false;
        this.lastCorrection = 0;
        this.underruns += 1;
        break;
      }
      const baseFrame = Math.floor(this.readFrame);
      const fraction = this.readFrame - baseFrame;
      for (let channel = 0; channel < outputs.length; channel += 1) {
        const sourceChannel = this.inputChannels === 1 ? 0 : channel;
        if (sourceChannel >= this.inputChannels) continue;
        const first = this.buffer[(baseFrame % this.capacityFrames) * this.inputChannels + sourceChannel];
        const second = baseFrame + 1 < this.writeFrame
          ? this.buffer[((baseFrame + 1) % this.capacityFrames) * this.inputChannels + sourceChannel]
          : first;
        outputs[channel][index] = first + (second - first) * fraction;
      }
      this.readFrame += step;
      this.consumedFrames += step;
      this.renderedFrames += 1;
    }
  }

  availableFrames() {
    return this.configured ? Math.max(0, this.writeFrame - this.readFrame) : 0;
  }

  diagnostics() {
    return {
      inputSampleRate: this.inputSampleRate || 0,
      inputChannels: this.inputChannels || 0,
      bufferedFrames: Math.max(0, Math.floor(this.availableFrames())),
      maxBufferedFrames: this.maxBufferedFrames,
      targetFrames: this.targetFrames || 0,
      highWaterFrames: this.highWaterFrames || 0,
      underruns: this.underruns,
      overflows: this.overflows,
      droppedFrames: this.droppedFrames,
      receivedFrames: this.receivedFrames,
      consumedFrames: this.consumedFrames,
      renderedFrames: this.renderedFrames,
      underrunDroppedFrames: this.underrunDroppedFrames,
      correction: this.lastCorrection,
      started: Boolean(this.started),
    };
  }
}

function clamp(value, minimum, maximum) {
  return Math.max(minimum, Math.min(maximum, value));
}
