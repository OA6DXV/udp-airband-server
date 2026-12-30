'use strict';

// Only audio sockets own listener entries. Control sockets may outlive playback.
// Reference counts keep a second tab or a reconnect alive through a late close.
function addListenerMode(stream, clientId, mode) {
  let stats = stream.listenerStats.get(clientId);
  if (!stats) {
    stats = { modes: new Map(), bytes: 0, lastBytes: 0 };
    stream.listenerStats.set(clientId, stats);
  }
  stats.modes.set(mode, (stats.modes.get(mode) || 0) + 1);
}

function removeListenerMode(stream, clientId, mode) {
  const stats = stream.listenerStats.get(clientId);
  if (!stats) return;
  const count = stats.modes.get(mode) || 0;
  if (count > 1) stats.modes.set(mode, count - 1);
  else stats.modes.delete(mode);
  if (!stats.modes.size) stream.listenerStats.delete(clientId);
}

function addListenerBytes(stream, clientId, mode, bytes) {
  const stats = stream.listenerStats.get(clientId);
  if (stats?.modes.has(mode)) stats.bytes += bytes;
}

function uniqueListenerCount(streams) {
  const listeners = new Set();
  for (const stream of streams) {
    for (const id of stream.listenerStats.keys()) listeners.add(id);
  }
  return listeners.size;
}

function removeWsClient(stream, socket) {
  const rawClientId = stream.rawClients.get(socket);
  stream.controlClients.delete(socket);
  if (stream.monitorClients) stream.monitorClients.delete(socket);
  stream.rawClients.delete(socket);
  if (rawClientId && !socket.internalAudioRelay) removeListenerMode(stream, rawClientId, 'raw');
}

function getLastHeard(stream, now) {
  if (!stream.lastUdpAt) {
    return { at: 0, label: 'never', secondsSince: null };
  }

  const secondsSince = Math.max(0, Math.floor((now - stream.lastUdpAt) / 1000));
  if (secondsSince < 3) {
    return { at: stream.lastUdpAt, label: 'Now', secondsSince };
  }
  if (secondsSince <= 20) {
    return { at: stream.lastUdpAt, label: `${secondsSince}s ago`, secondsSince };
  }

  if (secondsSince > 48 * 60 * 60) {
    return {
      at: stream.lastUdpAt,
      label: `${Math.floor(secondsSince / (24 * 60 * 60))}d ago`,
      secondsSince,
    };
  }
  if (secondsSince > 24 * 60 * 60) {
    return {
      at: stream.lastUdpAt,
      label: `${Math.floor(secondsSince / (60 * 60))}h ago`,
      secondsSince,
    };
  }

  return {
    at: stream.lastUdpAt,
    label: formatServerTime(stream.lastUdpAt),
    secondsSince,
  };
}

function formatServerTime(timestamp) {
  const date = new Date(timestamp);
  return [
    String(date.getHours()).padStart(2, '0'),
    String(date.getMinutes()).padStart(2, '0'),
    String(date.getSeconds()).padStart(2, '0'),
  ].join(':');
}

module.exports = {
  addListenerBytes,
  addListenerMode,
  uniqueListenerCount,
  getLastHeard,
  removeListenerMode,
  removeWsClient,
};
