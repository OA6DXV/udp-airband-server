#!/usr/bin/env node
'use strict';

const crypto = require('crypto');
const dgram = require('dgram');
const fs = require('fs');
const http = require('http');
const https = require('https');
const path = require('path');
const { spawnSync } = require('child_process');

const { ensureAdminSecrets } = require('./lib/admin-secrets');
const { createProxyTrust, resolveRequestContext } = require('./lib/proxy-trust');
const { normalizeClientId, isInternalAudioRelay } = require('./lib/clients');
const {
  ensureServerConfigFromTemplateWithTemp,
  getSetting,
  loadServerConfig,
  parseArgs,
  parseBoolean,
  setServerConfigSetting,
} = require('./lib/config');
const {
  addListenerBytes,
  addListenerMode,
  uniqueListenerCount,
  getLastHeard,
  removeWsClient,
  removeListenerMode,
} = require('./lib/listeners');
const { createLogger } = require('./lib/logger');
const { DEFAULT_STREAMS, loadStreamConfig, loadStreamsFromConfig, renderMultiStreamPage, renderStreamList, validateStreams } = require('./lib/streams');
const { normalizeSections } = require('./lib/stream-layout-store');
const { acceptWebSocket, attachWebSocketLifecycle, sendWsBinary, sendWsJson } = require('./lib/websocket');
const { createCompressedManager } = require('./lib/compressed');
const { ADPCM_FRAME_MS, OPUS_FRAME_MS, OPUS_BITRATE_8K, OPUS_BITRATE_16K, WORKLET_TARGET_LATENCY_MS } = require('./lib/audio-profiles');
const { createGeoService } = require('./lib/geo-service');
const { aggregateGeoStats, aggregateLiveGeoStats } = require('./lib/geo-stats');
const { detectRuntimeMode } = require('./lib/runtime');
const { createStorage } = require('./lib/storage');
const { archiveLegacyJsonFiles, inspectLegacyJsonRuntimeStorage, migrateStorage, verifySqliteIntegrity } = require('./lib/storage-migration');
const { createWebAdmin } = require('./lib/web-admin-secure');

const MAX_SOCKET_BUFFER_BYTES = 1024 * 1024;
const SOFTWARE_VERSION = require('./package.json').version;
const serverInstanceId = typeof crypto.randomUUID === 'function' ? crypto.randomUUID() : crypto.randomBytes(16).toString('hex');

const args = parseArgs(process.argv.slice(2));
if (args.help) {
  printHelp();
  process.exit(0);
}
if (hasAdministratorCommand(args)) {
  const result = spawnSync(process.execPath, [path.join(__dirname, 'tools', 'manage-admin.js'), ...process.argv.slice(2)], { stdio: 'inherit' });
  process.exit(result.status === null ? 1 : result.status);
}
const serverConfigPath = args.serverConfig || args.serverConf || 'server.conf';
const serverConfigResolvedPath = path.resolve(serverConfigPath);
const serverConfigExists = fs.existsSync(serverConfigResolvedPath);
const serverConfigTemporaryPath = path.resolve(path.dirname(serverConfigResolvedPath), 'server.conf.tmp');
const serverConfigUpdate = ensureServerConfigFromTemplateWithTemp(
  serverConfigPath,
  serverConfigTemporaryPath,
  fs,
  path,
);
const serverConfig = loadServerConfig(serverConfigPath, fs, path);
const defaultUdpHost = args.udpHost || getSetting(serverConfig, 'udp.host', '0.0.0.0');
const httpHost = args.httpHost || getSetting(serverConfig, 'web.host', '0.0.0.0');
const httpPort = Number(args.httpPort || args.http || getSetting(serverConfig, 'web.port', 8585));
const appBasePath = normalizeAppBasePath(getSetting(serverConfig, 'web.basePath', '/'));
const adminConfigEnabled = parseBoolean(getSetting(serverConfig, 'admin.enabled', false));
const adminConfigHost = String(getSetting(serverConfig, 'admin.host', '127.0.0.1'));
const adminConfigPort = Number(getSetting(serverConfig, 'admin.port', 8584));
const webAdminCliFlag = args.webserver !== undefined
  ? '--webserver'
  : (args.webadmin !== undefined ? '--webadmin' : '');
const webAdminCliPort = webAdminCliFlag === '--webserver' ? args.webserver : args.webadmin;
const webAdminEnabled = webAdminCliFlag ? true : adminConfigEnabled;
const webAdminPort = Number(webAdminCliFlag
  ? (webAdminCliPort !== true ? webAdminCliPort : Number.NaN)
  : adminConfigPort);
const webAdminHost = String(args.webadminHost || adminConfigHost);
const webAdminConfigOverridden = Boolean(webAdminCliFlag || args.webadminHost !== undefined);
const adminSessionTtlSeconds = getSetting(serverConfig, 'admin.sessionTtlSeconds', 8 * 60 * 60);
const adminSessionIdleSeconds = getSetting(serverConfig, 'admin.sessionIdleSeconds', 30 * 60);
const adminSecure = parseBoolean(args.webadminSecure !== undefined ? args.webadminSecure : getSetting(serverConfig, 'admin.secure', false));
const adminTlsKeyPath = args.webadminKey || getSetting(serverConfig, 'admin.key', '');
const adminTlsCertPath = args.webadminCert || getSetting(serverConfig, 'admin.cert', '');
const configPath = args.config || getSetting(serverConfig, 'streams.file', 'streams.json');
const dataDir = path.resolve(args.dataDir || path.join(__dirname, 'data'));
const sqliteFileSetting = String(
  args.sqliteFile || getSetting(serverConfig, 'storage.sqliteFile', '') || 'localdb.sqlite',
).trim();
const sqliteFile = path.isAbsolute(sqliteFileSetting)
  ? path.normalize(sqliteFileSetting)
  : path.resolve(dataDir, sqliteFileSetting);
const geoEnabled = parseBoolean(getSetting(serverConfig, 'geo.enabled', true));
const geoProvider = String(getSetting(serverConfig, 'geo.provider', 'ipwhois')).trim().toLowerCase();
const geoKey = String(args.geoKey || getSetting(serverConfig, 'geo.key', '')).trim();
const geoCacheTtlDays = Number(getSetting(serverConfig, 'geo.cacheTtlDays', 30));
const geoTimeoutMs = Number(getSetting(serverConfig, 'geo.timeoutMs', 1500));
const geoIpv4Anonymize = String(getSetting(serverConfig, 'geo.ipv4Anonymize', '/24')).trim();
const geoIpv6Anonymize = String(getSetting(serverConfig, 'geo.ipv6Anonymize', '/48')).trim();
const logLevel = args.logLevel || getSetting(serverConfig, 'logging.level', 'info');
const tlsKeyPath = args.tlsKey || args.httpsKey || getSetting(serverConfig, 'ssl.key', '');
const tlsCertPath = args.tlsCert || args.httpsCert || getSetting(serverConfig, 'ssl.cert', '');
const sslEnabledSetting = args.sslEnabled !== undefined ? args.sslEnabled : (args.tlsEnabled !== undefined ? args.tlsEnabled : getSetting(serverConfig, 'ssl.enabled', false));
const sslRequested = parseBoolean(sslEnabledSetting);
const debugEnabled = Boolean(args.debug);
const logTimestamps = parseBoolean(args.logTimestamps !== undefined ? args.logTimestamps : (debugEnabled ? true : getSetting(serverConfig, 'logging.timestamps', false)));
const logColors = parseBoolean(args.logColors !== undefined ? args.logColors : (debugEnabled ? true : getSetting(serverConfig, 'logging.colors', false)));
const logger = createLogger({ debug: debugEnabled, level: logLevel, timestamps: logTimestamps, colors: logColors });
const backend = process.env.UDP_AIRBAND_BACKEND || 'node';
if (!['node', 'go'].includes(backend)) fatal('UDP_AIRBAND_BACKEND must be node or go');
const runtimeMode = detectRuntimeMode();
if (args.generateCert) {
  try {
    generateSelfSignedCertificate({
      adminTlsCertPath,
      adminTlsKeyPath,
      serverConfigPath,
      tlsCertPath,
      tlsKeyPath,
    });
    process.exit(0);
  } catch (err) {
    fatal(`Certificate generation failed: ${err.message}`);
  }
}
if (args.storageBackend !== undefined) {
  fatal('--storage-backend was removed in 1.8 because runtime persistence now uses SQLite exclusively.');
}
if (args.migrate !== undefined) {
  try {
    if (args.migrate !== true && String(args.migrate).trim().toLowerCase() !== 'sqlite') {
      throw new Error('--migrate only supports JSON to SQLite. Use --migrate or --migrate sqlite.');
    }
    confirmStorageMigration({ serverConfigPath, sqliteFile });
    const result = migrateStorage({
      dataDir,
      fs,
      logger,
      path,
      sqliteFile,
    });
    logger.info('storage_migration_summary', {
      from: 'json',
      to: 'sqlite',
      userHistory: result.userHistory,
      lastHeard: result.lastHeard,
      geoCache: result.geoCache,
      jsonBackup: result.backupDir,
    });
    process.exit(0);
  } catch (err) {
    fatal(`Storage migration failed: ${err.message}`);
  }
}
const legacyStorageInspection = inspectLegacyJsonRuntimeStorage({ dataDir, fs, path, sqliteFile });
let storage;
try {
  storage = createStorage({
    dataDir,
    fs,
    logger,
    path,
    sqliteFile,
  });
  verifySqliteIntegrity(storage.database);
} catch (err) {
  fatal(err.message);
}
handleLegacyJsonRuntimeStorage(legacyStorageInspection);
const adminDatabase = webAdminEnabled ? storage.database : null;
let createAdminAuth = null;
let loadAdminAuthConfig = null;
let adminAuthConfig = null;
let adminProxyTrust = null;
if (webAdminEnabled) {
  try {
    ({ createAdminAuth, loadAdminAuthConfig } = require('./lib/admin-auth'));
    const adminSecrets = ensureAdminSecrets({ crypto, dataDir, env: process.env, fs, path });
    if (adminSecrets.generated) {
      logGeneratedAdminSecrets(adminSecrets.filePath);
    }
    adminAuthConfig = loadAdminAuthConfig({
      ...adminSecrets.env,
      ADMIN_SESSION_TTL_SECONDS: process.env.ADMIN_SESSION_TTL_SECONDS || String(adminSessionTtlSeconds),
      ADMIN_SESSION_IDLE_SECONDS: process.env.ADMIN_SESSION_IDLE_SECONDS || String(adminSessionIdleSeconds),
      ADMIN_ALTCHA_ENABLED: adminSecure ? 'true' : 'false',
    });
    adminProxyTrust = createProxyTrust(adminSecrets.env.ADMIN_TRUSTED_PROXIES || '127.0.0.1,::1');
  } catch (err) {
    if (err && err.code === 'MODULE_NOT_FOUND' && String(err.message || '').includes('altcha-lib')) {
      fatal('Web Admin requires dependencies that are not installed. Run npm install in the project directory, then start the server again.');
    }
    fatal(`Web Admin authentication configuration is unsafe: ${err.message}`);
  }
}
const userHistory = storage.createUserHistory();
const geoCache = storage.createGeoCache();
let streamSections = [];
const geoService = createGeoService({
  cache: geoCache,
  enabled: geoEnabled,
  logger,
  timeoutMs: geoTimeoutMs,
  ttlMs: geoCacheTtlDays * 24 * 60 * 60 * 1000,
});
const clientLifecycleLog = createClientLifecycleLog(
  logger,
  (count) => userHistory.record(count),
  (remote) => geoService.observe(remote),
  (remote) => geoService.safeAddress(remote),
);
userHistory.record(0);

if (!Number.isInteger(httpPort) || httpPort < 1 || httpPort > 65535) {
  fatal('--http-port must be a valid port');
}
if (geoProvider !== 'ipwhois') {
  fatal('[geo].provider must be ipwhois');
}
if (!Number.isFinite(geoCacheTtlDays) || geoCacheTtlDays < 1) {
  fatal('[geo].cache_ttl_days must be at least 1');
}
if (!Number.isInteger(geoTimeoutMs) || geoTimeoutMs < 100 || geoTimeoutMs > 30000) {
  fatal('[geo].timeout_ms must be between 100 and 30000');
}
if (geoIpv4Anonymize !== '/24' || geoIpv6Anonymize !== '/48') {
  fatal('[geo] currently supports ipv4_anonymize = /24 and ipv6_anonymize = /48');
}
if (webAdminEnabled && (!Number.isInteger(webAdminPort) || webAdminPort < 1 || webAdminPort > 65535)) {
  fatal(webAdminCliFlag
    ? `${webAdminCliFlag} requires a valid port, for example: ${webAdminCliFlag} 8584`
    : '[admin].port must be a valid port when [admin].enabled is true');
}
if (webAdminEnabled && webAdminPort === httpPort && isOverlappingHost(webAdminHost, httpHost)) {
  fatal('Web Admin must use a different port from the public web player');
}
const publicDir = __dirname;
const indexHtml = fs.readFileSync(path.join(publicDir, 'index.html'));
const appJs = fs.readFileSync(path.join(publicDir, 'assets', 'app.js'));
const opusWebCodecsJs = fs.readFileSync(path.join(publicDir, 'assets', 'opus-webcodecs.mjs'));
const adpcmDecoderJs = fs.readFileSync(path.join(publicDir, 'assets', 'adpcm-decoder.mjs'));
const opusAudioRingBufferJs = fs.readFileSync(path.join(publicDir, 'assets', 'audio-ring-buffer.mjs'));
const opusAudioWorkletJs = fs.readFileSync(path.join(publicDir, 'assets', 'audio-worklet.mjs'));
const styleCss = fs.readFileSync(path.join(publicDir, 'assets', 'style.css'));
const multiJs = fs.readFileSync(path.join(publicDir, 'assets', 'multi.js'));
const faviconIco = fs.readFileSync(path.join(publicDir, 'assets', 'favicon.ico'));
const adminAssets = webAdminEnabled ? {
  html: fs.readFileSync(path.join(publicDir, 'admin', 'index.html')),
  loginHtml: fs.readFileSync(path.join(publicDir, 'admin', 'login.html')),
  loginJs: fs.readFileSync(path.join(publicDir, 'admin', 'login.js')),
  loginCss: fs.readFileSync(path.join(publicDir, 'admin', 'login.css')),
  altchaJs: fs.readFileSync(path.join(publicDir, 'node_modules', 'altcha', 'dist', 'external', 'altcha.js')),
  altchaCss: fs.readFileSync(path.join(publicDir, 'node_modules', 'altcha', 'dist', 'external', 'altcha.css')),
  altchaPbkdf2Worker: fs.readFileSync(path.join(publicDir, 'node_modules', 'altcha', 'dist', 'workers', 'pbkdf2.js')),
  usersHtml: fs.readFileSync(path.join(publicDir, 'admin', 'users.html'), 'utf8')
    .replace('__SOFTWARE_VERSION__', SOFTWARE_VERSION),
  usersJs: fs.readFileSync(path.join(publicDir, 'admin', 'users.js')),
  css: fs.readFileSync(path.join(publicDir, 'admin', 'admin.css')),
  js: fs.readFileSync(path.join(publicDir, 'admin', 'admin.js')),
  favicon: faviconIco,
} : null;
const tlsOptions = sslRequested ? loadTlsOptions() : null;
const tlsEnabled = Boolean(tlsOptions);
const adminTlsOptions = webAdminEnabled && adminSecure ? loadAdminTlsOptions() : null;
const compressed = createCompressedManager({
  addListenerBytes,
  addListenerMode,
  maxSocketBufferBytes: MAX_SOCKET_BUFFER_BYTES,
  removeListenerMode,
  sendWsBinary,
  logger,
  debugEnabled,
});
if (serverConfigUpdate.created) {
  logGeneratedServerConfig(serverConfigPath);
} else if (!serverConfigExists) {
  logger.warn('server_config_missing', { path: serverConfigPath, fallback: 'built-in defaults' });
}
if (serverConfigUpdate.updated) {
  logUpdatedServerConfig(serverConfigPath, serverConfigUpdate.added);
}
if (serverConfigUpdate.created || serverConfigUpdate.updated) {
  process.exit(0);
}

const streamsConfigExists = fs.existsSync(path.resolve(configPath));
if (!streamsConfigExists) {
  logger.warn('streams_config_missing', {
    path: configPath,
    fallback: `/${DEFAULT_STREAMS[0].name} on UDP ${defaultUdpHost}:${DEFAULT_STREAMS[0].udpPort}`,
  });
}

let streams;
try {
  const configuration = loadStreamConfig({ configPath, defaultUdpHost, fs, path });
  streams = configuration.streams;
  streamSections = configuration.sections;
  validateStreams(streams);
} catch (err) {
  fatal(err.message);
}
const streamsByName = new Map(streams.map((stream) => [stream.name, stream]));
const statusClients = new Set();
const lastHeardStore = storage.createLastHeardStore();
lastHeardStore.apply(streams);

const webProtocol = tlsEnabled ? 'https' : 'http';
const webServer = tlsEnabled
  ? https.createServer(tlsOptions, handleHttpRequest)
  : http.createServer(handleHttpRequest);
const goMedia = backend === 'go' ? require('./lib/go-media').createGoMedia(fatal) : null;
if (goMedia) logger.info('media_backend', { backend });
let webAdmin = null;
let adminAuth = null;

attachUpgradeHandler(webServer);
attachShutdownHandlers();
startUdpServers().then(startWebServers).catch((err) => fatal(err.message));

function startUdpServers() {
  return bindUdpServers(streams, true);
}

function bindUdpServers(items, logStartup = false) {
  return Promise.all(items.map((stream) => (
    bindUdpServer(stream, logStartup)
      .then(() => ({ ok: true }))
      .catch((error) => ({ error, ok: false }))
  ))).then((results) => {
    const failed = results.find((result) => !result.ok);
    if (failed) throw failed.error;
  });
}

function bindUdpServer(stream, logStartup) {
  return new Promise((resolve, reject) => {
    const udpServer = goMedia ? goMedia.createSocket(stream) : dgram.createSocket('udp4');
    stream.udpServer = udpServer;

    udpServer.on('message', (msg, info) => {
      if (stream.udpServer === udpServer && streamsByName.get(stream.name) === stream) handleUdpMessage(stream, msg, goMedia ? info : null);
    });
    const onBindError = (err) => {
      udpServer.removeListener('error', onBindError);
      reject(new Error(`UDP error on ${stream.name}: ${err.message}`));
    };
    udpServer.once('error', onBindError);
    udpServer.bind(stream.udpPort, stream.udpHost, () => {
      udpServer.removeListener('error', onBindError);
      udpServer.on('error', (err) => logger.error('udp_socket_error', { stream: stream.name, error: err.message }));
      if (logStartup) logger.plain('info', formatStreamStartupLine(stream));
      resolve();
    });
  });
}

function handleUdpMessage(stream, msg, media) {
  if (msg.length === 0 || msg.length % (Float32Array.BYTES_PER_ELEMENT * stream.channels) !== 0) {
    return;
  }

  stream.packetCount += 1;
  stream.byteCount += msg.length;
  stream.lastUdpAt = Date.now();
  lastHeardStore.record(stream.name, stream.lastUdpAt);
  stream.levelPeak = Math.max(stream.levelPeak * 0.75, media?.peak ?? peakOfFloatPcm(msg));
  stream.levelPeakAt = stream.lastUdpAt;

  for (const [client, clientId] of stream.rawClients) {
    if (client.destroyed || client.writableLength > MAX_SOCKET_BUFFER_BYTES) {
      logger.warn('raw_client_backpressure', { stream: stream.name, client: clientId, writableLength: client.writableLength });
      client.destroy();
      removeWsClient(stream, client);
      continue;
    }
    sendWsBinary(client, msg);
    if (!client.internalAudioRelay) addListenerBytes(stream, clientId, 'raw', msg.length);
  }

  compressed.writeStreamInput(stream, msg, media?.frames);
}

function handleHttpRequest(req, res) {
  const requestUrl = new URL(req.url, `${isTlsRequest(req) ? 'https' : 'http'}://${req.headers.host || 'localhost'}`);
  const pathname = normalizePath(requestUrl.pathname);
  if (pathname === null) {
    sendBadRequest(res);
    return;
  }

  if (pathname === '/') {
    const layout = { sections: streamSections, streams };
    const now = Date.now();
    const initialLastHeardLabels = new Map(layout.streams.map((stream) => [
      stream.name,
      getLastHeard(stream, now).label,
    ]));
    sendHtml(res, renderStreamList(layout.streams, {
      basePath: appBasePath,
      sections: layout.sections,
      initialLastHeardLabels,
      softwareVersion: SOFTWARE_VERSION,
    }));
    return;
  }
  if (pathname === '/multi') {
    const layout = { sections: streamSections, streams };
    sendHtml(res, renderMultiStreamPage(layout.streams, { softwareVersion: SOFTWARE_VERSION, basePath: appBasePath }));
    return;
  }
  if (pathname === '/favicon.ico') {
    sendAsset(res, faviconIco, 'image/x-icon', 'public, max-age=86400');
    return;
  }
  if (pathname === '/assets/favicon.ico') {
    sendAsset(res, faviconIco, 'image/x-icon', 'public, max-age=86400');
    return;
  }
  if (pathname === '/assets/style.css') {
    sendAsset(res, styleCss, 'text/css; charset=utf-8');
    return;
  }
  if (pathname === '/assets/app.js') {
    sendAsset(res, appJs, 'application/javascript; charset=utf-8');
    return;
  }
  if (pathname === '/assets/opus-webcodecs.mjs') {
    sendAsset(res, opusWebCodecsJs, 'application/javascript; charset=utf-8');
    return;
  }
  if (pathname === '/assets/adpcm-decoder.mjs') {
    sendAsset(res, adpcmDecoderJs, 'application/javascript; charset=utf-8');
    return;
  }
  if (pathname === '/assets/audio-ring-buffer.mjs') {
    sendAsset(res, opusAudioRingBufferJs, 'application/javascript; charset=utf-8');
    return;
  }
  if (pathname === '/assets/audio-worklet.mjs') {
    sendAsset(res, opusAudioWorkletJs, 'application/javascript; charset=utf-8');
    return;
  }
  if (pathname === '/assets/multi.js') {
    sendAsset(res, multiJs, 'application/javascript; charset=utf-8');
    return;
  }

  const streamName = pathname.slice(1);
  if (streamsByName.has(streamName)) {
    sendHtml(res, renderPlayerPage(indexHtml, SOFTWARE_VERSION, appBasePath));
    return;
  }

  sendNotFound(res);
}

function attachUpgradeHandler(server) {
  server.on('upgrade', (req, socket, head) => {
    const remoteAddress = getRemoteAddress(req, socket);
    if (typeof socket.setNoDelay === 'function') socket.setNoDelay(true);
    const requestUrl = new URL(req.url, `${socket.encrypted ? 'https' : 'http'}://${req.headers.host || 'localhost'}`);
    const pathname = normalizePath(requestUrl.pathname);
    if (pathname === null) {
      socket.destroy();
      return;
    }
    if (pathname === '/status') {
      if (!acceptWebSocket(req, socket, crypto)) {
        logger.warn('websocket_rejected', {
          path: requestUrl.pathname,
          reason: 'invalid_handshake',
          remote: geoService.safeAddress(remoteAddress),
        });
        socket.destroy();
        return;
      }
      statusClients.add(socket);
      socket.on('error', (err) => {
        logger.debug('status_client_socket_error', { error: err.message });
        statusClients.delete(socket);
      });
      attachWebSocketLifecycle(socket, {
        head,
        onDisconnect: () => statusClients.delete(socket),
      });
      sendWsJson(socket, buildListStatus());
      return;
    }
    const match = pathname.match(/^\/([^/]+)\/(audio|control|adpcm|opus-live)$/);
    if (!match) {
      logger.warn('websocket_rejected', {
        path: requestUrl.pathname,
        reason: 'invalid_route',
        remote: geoService.safeAddress(remoteAddress),
      });
      socket.destroy();
      return;
    }

    const stream = streamsByName.get(match[1]);
    const socketType = match[2];
    if (!stream || !acceptWebSocket(req, socket, crypto)) {
      logger.warn('websocket_rejected', {
        path: requestUrl.pathname,
        reason: stream ? 'invalid_handshake' : 'unknown_stream',
        remote: geoService.safeAddress(remoteAddress),
      });
      socket.destroy();
      return;
    }

    const clientId = normalizeClientId(requestUrl.searchParams.get('clientId'), crypto);
    socket.internalAudioRelay = socketType === 'audio' && isInternalAudioRelay(req, socket, clientId, requestUrl);
    let connectionLogMode = socketType === 'audio' ? 'raw' : socketType;
    if (socketType === 'control') {
      const monitorOnly = requestUrl.searchParams.get('monitor') === '1';
      connectionLogMode = monitorOnly ? 'control-monitor' : 'control';
      stream.controlClients.set(socket, clientId);
      if (monitorOnly) stream.monitorClients.add(socket);
      sendWsJson(socket, streamConfig(stream));
      if (!monitorOnly) recordClientActivity('connected', stream.name, connectionLogMode, clientId, remoteAddress);
    } else if (socketType === 'adpcm' || socketType === 'opus-live') {
      compressed.serveWebSocket(stream, clientId, socket, socketType);
      recordClientActivity('connected', stream.name, socketType, clientId, remoteAddress);
    } else {
      stream.rawClients.set(socket, clientId);
      if (!socket.internalAudioRelay) {
        addListenerMode(stream, clientId, 'raw');
        recordClientActivity('connected', stream.name, 'raw', clientId, remoteAddress);
      }
    }

    socket.on('error', (err) => {
      const fields = { stream: stream.name, mode: connectionLogMode, client: clientId, error: err.message };
      if (isExpectedClientSocketError(err)) {
        logger.debug('client_socket_closed', fields);
      } else {
        logger.warn('client_socket_error', fields);
      }
      removeWsClient(stream, socket);
    });
    attachWebSocketLifecycle(socket, {
      head,
      onDisconnect: () => {
        if (!socket.internalAudioRelay && connectionLogMode !== 'control-monitor') recordClientActivity('disconnected', stream.name, connectionLogMode, clientId, remoteAddress);
        removeWsClient(stream, socket);
      },
    });
  });
}

function attachShutdownHandlers() {
  let shuttingDown = false;
  function shutdown(signal) {
    if (shuttingDown) return;
    shuttingDown = true;
    logger.info('shutdown', { signal });
    lastHeardStore.flush();
    userHistory.record(clientLifecycleLog.activeCount());
    userHistory.flush();
    geoCache.flush();
    if (adminAuth) adminAuth.close();
    storage.close();
    process.exit(signal === 'SIGINT' ? 130 : 143);
  }
  process.once('SIGINT', () => shutdown('SIGINT'));
  process.once('SIGTERM', () => shutdown('SIGTERM'));
}

function recordClientActivity(action, streamName, mode, clientId, remote) {
  logger.debug(`client_${action}`, {
    stream: streamName,
    mode,
    client: clientId,
    remote: geoService.safeAddress(remote),
  });
  clientLifecycleLog.record(action, clientId, remote);
}

function createClientLifecycleLog(activityLogger, onCountChanged, onClientConnected, sanitizeRemote) {
  const disconnectGraceMs = 2000;
  const clients = new Map();

  function record(action, clientId, remote) {
    if (!clientId) return;
    if (action === 'connected') {
      recordConnect(clientId, remote);
      return;
    }
    if (action === 'disconnected') {
      recordDisconnect(clientId);
    }
  }

  function recordConnect(clientId, remote) {
    const safeRemote = sanitizeRemote ? sanitizeRemote(remote) : remote;
    let entry = clients.get(clientId);
    if (!entry) {
      entry = { socketCount: 0, remote: safeRemote, connectedAt: Date.now(), disconnectTimer: null };
      clients.set(clientId, entry);
      activityLogger.info('client_connected', { client: clientId, remote: safeRemote, activeClients: clients.size });
      if (onCountChanged) onCountChanged(clients.size);
      if (onClientConnected) {
        try {
          Promise.resolve(onClientConnected(remote)).catch((err) => {
            activityLogger.debug('geo_observation_failed', {
              remote: safeRemote,
              reason: err && err.code ? String(err.code) : 'observation_failed',
            });
          });
        } catch (err) {
          activityLogger.debug('geo_observation_failed', {
            remote: safeRemote,
            reason: err && err.code ? String(err.code) : 'observation_failed',
          });
        }
      }
    }
    if (entry.disconnectTimer) {
      clearTimeout(entry.disconnectTimer);
      entry.disconnectTimer = null;
    }
    entry.socketCount += 1;
    if (safeRemote) entry.remote = safeRemote;
  }

  function recordDisconnect(clientId) {
    const entry = clients.get(clientId);
    if (!entry) return;
    entry.socketCount = Math.max(0, entry.socketCount - 1);
    if (entry.socketCount > 0 || entry.disconnectTimer) return;
    entry.disconnectTimer = setTimeout(() => {
      const latest = clients.get(clientId);
      if (!latest || latest.socketCount > 0) return;
      clients.delete(clientId);
      activityLogger.info('client_disconnected', {
        client: clientId,
        remote: latest.remote,
        durationSec: Math.max(0, Math.round((Date.now() - latest.connectedAt) / 1000)),
        activeClients: clients.size,
      });
      if (onCountChanged) onCountChanged(clients.size);
    }, disconnectGraceMs);
    if (typeof entry.disconnectTimer.unref === 'function') entry.disconnectTimer.unref();
  }

  return {
    activeCount: () => clients.size,
    activeRemotes: () => Array.from(clients.values())
      .filter((entry) => entry.socketCount > 0)
      .map((entry) => entry.remote),
    record,
  };
}

async function startWebServers() {
  if (webAdminEnabled) {
    adminAuth = await createAdminAuth({
      config: adminAuthConfig,
      database: adminDatabase,
      logger,
    });
    warnIfWebAdminNeedsSetup();
    webAdmin = createWebAdmin({
      assets: adminAssets,
      auth: adminAuth,
      getAdminSetupRequired: () => !hasWebAdminUser(),
      getGeoStats: (mode) => mode === 'live'
        ? aggregateLiveGeoStats(clientLifecycleLog.activeRemotes(), geoCache)
        : aggregateGeoStats(geoCache.entries()),
      getState: getWebAdminState,
      getStreamConfigSnapshot: () => ({
        sections: streamSections,
        streams: getAdminStreams().map((stream) => ({ ...streamFileEntry(stream), sectionId: stream.sectionId })),
      }),
      host: webAdminHost,
      serverModule: adminTlsOptions ? https : http,
      tlsOptions: adminTlsOptions,
      logger,
      onReloadStreams: reloadStreamsFromDisk,
      onReplaceStreams: replaceStreamsFromAdmin,
      onRestart: () => process.kill(process.pid, 'SIGTERM'),
      port: webAdminPort,
      resolveRequest: (req) => resolveRequestContext(req, adminProxyTrust),
      softwareVersion: SOFTWARE_VERSION,
    });
  }
  if (debugEnabled) {
    logger.debug('debug_enabled', { flag: '-D' });
  }
  const publicStart = new Promise((resolve, reject) => {
    webServer.once('error', reject);
    webServer.listen(httpPort, httpHost, () => {
      webServer.removeListener('error', reject);
      resolve();
    });
  });
  const adminStart = webAdmin ? webAdmin.start() : Promise.resolve();

  Promise.all([publicStart, adminStart]).then(() => {
    logger.plain('info', 'Audio profiles: RAW / Normal (ADPCM) / Low Data (Opus), via AudioWorklet');
    if (webAdmin) {
      if (webAdminConfigOverridden) {
        logger.info('webadmin_config_override', {
          source: webAdminCliFlag || '--webadmin-host',
          priority: 'command-line',
          serverConfig: serverConfigPath,
          overridden: [
            webAdminCliFlag ? 'admin.enabled,admin.port' : '',
            args.webadminHost !== undefined ? 'admin.host' : '',
          ].filter(Boolean).join(','),
          host: webAdminHost,
          port: webAdminPort,
        });
      }
      logger.plain('info', `Web admin: ${formatUrl(adminTlsOptions ? 'https' : 'http', webAdminHost, webAdminPort)}/`);
      if (!adminSecure) {
        warnWebAdminInsecure();
      }
      if (!isLoopbackHost(webAdminHost)) {
        logger.warn('webadmin_exposed', { host: webAdminHost, port: webAdminPort, recommendation: 'bind to 127.0.0.1 and use an authenticated proxy or SSH tunnel' });
      }
    }
    logger.plain('info', `Web player: ${formatUrl(webProtocol, httpHost, httpPort)}/`);
    logger.info('startup', {
      version: SOFTWARE_VERSION,
      serverConfig: serverConfigPath,
      serverConfigLoaded: serverConfigExists,
      streamsConfig: configPath,
      streamsConfigLoaded: streamsConfigExists,
      webAdminEnabled,
      webAdminHost: webAdminEnabled ? webAdminHost : undefined,
      webAdminPort: webAdminEnabled ? webAdminPort : undefined,
      runtimeMode,
      storageBackend: 'sqlite',
      storagePath: sqliteFile,
      geoEnabled,
      geoProvider: geoEnabled ? geoProvider : undefined,
      geoKeyConfigured: Boolean(geoKey),
      logLevel: logger.level,
    });
  }).catch((err) => fatal(err.message));

  setInterval(() => userHistory.record(clientLifecycleLog.activeCount()), 60 * 1000);
  setInterval(broadcastStreamStats, 250);
  const listStatusInterval = setInterval(broadcastListStatus, 1000);
  if (typeof listStatusInterval.unref === 'function') listStatusInterval.unref();
  const opusDiagnosticsInterval = setInterval(() => compressed.reportOpusDiagnostics(streams), 10000);
  if (typeof opusDiagnosticsInterval.unref === 'function') opusDiagnosticsInterval.unref();
}

let streamUpdateQueue = Promise.resolve();

function replaceStreamsFromAdmin(payload) {
  const operation = streamUpdateQueue.then(() => applyStreamReplacement(payload));
  streamUpdateQueue = operation.catch(() => {});
  return operation;
}

function reloadStreamsFromDisk() {
  const operation = streamUpdateQueue.then(() => {
    let payload;
    try {
      payload = JSON.parse(fs.readFileSync(path.resolve(configPath), 'utf8'));
    } catch (err) {
      const reloadError = new Error(`Could not read ${configPath}: ${err.message}`);
      reloadError.statusCode = err.code === 'ENOENT' ? 404 : 400;
      throw reloadError;
    }
    return applyStreamReplacement(payload);
  });
  streamUpdateQueue = operation.catch(() => {});
  return operation;
}

async function applyStreamReplacement(payload) {
  let candidateStreams;
  let candidateSections;
  try {
    candidateSections = normalizeSections(payload.sections === undefined ? [] : payload.sections);
    candidateStreams = loadStreamsFromConfig(payload, {
      configPath,
      defaultUdpHost,
    });
    validateStreams(candidateStreams);
  } catch (err) {
    const validationError = new Error(err.message);
    validationError.statusCode = 400;
    throw validationError;
  }

  return applyValidatedStreamReplacement(candidateStreams, candidateSections);
}

async function applyValidatedStreamReplacement(candidateStreams, candidateSections) {
  const changeScope = classifyStreamChanges(streams, candidateStreams);

  const resolvedConfigPath = path.resolve(configPath);
  const temporaryConfigPath = `${resolvedConfigPath}.${process.pid}.tmp`;
  const serializedConfig = `${JSON.stringify({ sections: candidateSections, streams: candidateStreams.map(streamFileEntry) }, null, 2)}\n`;
  try {
    fs.mkdirSync(path.dirname(resolvedConfigPath), { recursive: true });
    fs.writeFileSync(temporaryConfigPath, serializedConfig, { mode: 0o600 });
  } catch (err) {
    const saveError = new Error(`Could not stage ${configPath}: ${err.message}`);
    saveError.statusCode = 500;
    throw saveError;
  }

  const previousStreams = streams;
  const retained = new Set();
  const replacements = [];
  const nextStreams = candidateStreams.map(candidate => {
    const current = streamsByName.get(candidate.name);
    if (current && hasSameStreamTransport(current, candidate)) {
      retained.add(current);
      return current;
    }
    replacements.push(candidate);
    return candidate;
  });
  const removed = previousStreams.filter(stream => !retained.has(stream));
  const layoutChanged = JSON.stringify(streamSections) !== JSON.stringify(candidateSections)
    || candidateStreams.some((candidate, i) => candidate.name !== previousStreams[i]?.name
      || candidate.sectionId !== previousStreams[i]?.sectionId);

  // Stage new ports before retiring the old ones. Only a reused port needs
  // a temporary release, including address changes and port swaps.
  const reusedPorts = new Set(replacements.map(stream => stream.udpPort));
  const released = removed.filter(stream => reusedPorts.has(stream.udpPort));
  let saving = false;
  try {
    await closeUdpServers(released);
    await bindUdpServers(replacements);
    saving = true;
    fs.renameSync(temporaryConfigPath, resolvedConfigPath);
  } catch (err) {
    await closeUdpServers(replacements);
    safeUnlink(temporaryConfigPath);
    try {
      await bindUdpServers(released);
    } catch (rollbackError) {
      logger.error('stream_reload_rollback_failed', { error: rollbackError.message });
      const failure = new Error(`${err.message}. Could not restore UDP inputs: ${rollbackError.message}`);
      failure.statusCode = 500;
      throw failure;
    }
    const failure = new Error(`${err.message}. Previous runtime configuration retained. Check ${configPath} before restarting.`);
    failure.statusCode = saving ? 500 : 409;
    throw failure;
  }

  if (changeScope === 'structural' || layoutChanged) {
    notifyCatalogChange(candidateStreams, candidateSections);
  }
  for (const stream of removed) {
    broadcastControlEvent(stream, {
      type: 'streamUnavailable',
      reason: candidateStreams.some(candidate => candidate.name === stream.name) ? 'configuration_changed' : 'removed',
      stream: publicStreamState(stream),
      redirectTo: appBasePath,
    });
  }
  for (const [index, stream] of nextStreams.entries()) {
    if (!retained.has(stream)) continue;
    const { label, sectionId } = candidateStreams[index];
    if (stream.label === label && stream.sectionId === sectionId) continue;
    stream.label = label;
    stream.sectionId = sectionId;
    broadcastControlEvent(stream, { type: 'streamUpdated', stream: publicStreamState(stream) });
  }
  if (replacements.length) lastHeardStore.apply(replacements);
  streams = nextStreams;
  streamSections = candidateSections;
  streamsByName.clear();
  for (const stream of streams) streamsByName.set(stream.name, stream);
  for (const stream of removed) closeStreamClients(stream);
  await closeUdpServers(removed);
  logger.info('streams_reloaded', { count: streams.length, retained: retained.size, replaced: replacements.length });
  return {
    ok: true,
    changeScope,
    message: `${streams.length} stream(s) applied. ${retained.size} unchanged inputs kept online.`,
    streams: getAdminStreams(),
    sections: streamSections,
  };
}

function classifyStreamChanges(currentStreams, candidateStreams) {
  if (currentStreams.length !== candidateStreams.length) return 'structural';
  const currentByName = new Map(currentStreams.map((stream) => [stream.name, stream]));
  let labelsChanged = false;
  for (const candidate of candidateStreams) {
    const current = currentByName.get(candidate.name);
    if (!current || !hasSameStreamTransport(current, candidate)) return 'structural';
    if (current.label !== candidate.label) labelsChanged = true;
  }
  return labelsChanged ? 'label' : 'none';
}

function closeUdpServers(items) {
  return Promise.all(items.map((stream) => new Promise((resolve) => {
    const udpServer = stream.udpServer;
    stream.udpServer = null;
    if (!udpServer) {
      resolve();
      return;
    }
    try {
      udpServer.close(resolve);
    } catch {
      resolve();
    }
  })));
}

function closeStreamClients(stream) {
  for (const socket of Array.from(stream.controlClients.keys())) {
    socket.end();
    const destroyTimer = setTimeout(() => socket.destroy(), 250);
    if (typeof destroyTimer.unref === 'function') destroyTimer.unref();
  }
  for (const socket of Array.from(stream.rawClients.keys())) socket.destroy();
  for (const client of Array.from(stream.opusClients)) compressed.cleanupClient(stream, client);
  compressed.closeStream(stream, 'stream_reconfigured');
  stream.controlClients.clear();
  stream.monitorClients.clear();
  stream.rawClients.clear();
  stream.listenerStats.clear();
}

function notifyCatalogChange(candidateStreams, sections) {
  const event = { type: 'streamCatalogChanged', streams: candidateStreams.map(publicStreamState), sections };
  for (const socket of statusClients) {
    if (!socket.destroyed) sendWsJson(socket, event);
  }
  for (const stream of streams) {
    for (const socket of stream.monitorClients) {
      if (!socket.destroyed) sendWsJson(socket, event);
    }
  }
}

function broadcastControlEvent(stream, event) {
  for (const socket of stream.controlClients.keys()) {
    if (!socket.destroyed) sendWsJson(socket, event);
  }
}

function publicStreamState(stream) {
  return {
    sectionId: stream.sectionId,
    name: stream.name,
    label: stream.label,
    sampleRate: stream.sampleRate,
    channels: stream.channels,
  };
}

function hasSameStreamTransport(stream, candidate) {
  return stream.name === candidate.name
    && stream.udpHost === candidate.udpHost
    && stream.udpPort === candidate.udpPort
    && stream.sampleRate === candidate.sampleRate
    && stream.channels === candidate.channels;
}

function streamFileEntry(stream) {
  return {
    name: stream.name,
    label: stream.label,
    udpHost: stream.udpHost,
    ...(stream.sectionId ? { sectionId: stream.sectionId } : {}),
    udpPort: stream.udpPort,
    sampleRate: stream.sampleRate,
    channels: stream.channels,
  };
}

function adminStreamState(stream) {
  return {
    ...streamFileEntry(stream),
    sectionId: stream.sectionId || '',
    activeListeners: stream.listenerStats.size,
    hasUdp: stream.packetCount > 0 && Date.now() - stream.lastUdpAt < 3000,
    lastUdpAt: stream.lastUdpAt,
  };
}

function getAdminStreams() {
  return streams.map(adminStreamState);
}

function getWebAdminState() {
  const layout = { sections: streamSections, streams };
  return {
    version: SOFTWARE_VERSION,
    uptimeSeconds: Math.floor(process.uptime()),
    activeUsers: clientLifecycleLog.activeCount(),
    activeListeners: uniqueListenerCount(streams),
    configPath,
    runtimeMode,
    streams: layout.streams.map(adminStreamState),
    sections: layout.sections,
    userHistory: userHistory.snapshot(),
  };
}

function safeUnlink(filePath) {
  try {
    if (fs.existsSync(filePath)) fs.unlinkSync(filePath);
  } catch (err) {
    logger.warn('temporary_file_cleanup_failed', { path: filePath, error: err.message });
  }
}

function streamConfig(stream) {
  return {
    type: 'config',
    name: stream.name,
    label: stream.label,
    sampleRate: stream.sampleRate,
    channels: stream.channels,
    format: 'f32le',
    adpcmAvailable: true,
    adpcmFrameMs: ADPCM_FRAME_MS,
    opusRealtimeAvailable: compressed.isRealtimeStreamSupported(stream),
    opusRealtimeInputSampleRate: stream.sampleRate <= 8000 ? 8000 : 16000,
    opusRealtimeBitrate: `${parseInt(stream.sampleRate <= 8000 ? OPUS_BITRATE_8K : OPUS_BITRATE_16K, 10) * stream.channels}k`,
    opusRealtimeFrameMs: OPUS_FRAME_MS,
    opusWorkletTargetLatencyMs: WORKLET_TARGET_LATENCY_MS,
    tlsEnabled,
    softwareVersion: SOFTWARE_VERSION,
    serverInstanceId,
  };
}

function broadcastStreamStats() {
  const now = Date.now();
  const totalListeners = uniqueListenerCount(streams);
  for (const stream of streams) {
    const lastHeard = getLastHeard(stream, now);
    const elapsedSeconds = Math.max(0.001, (now - stream.lastStatsAt) / 1000);
    stream.lastStatsByteCount = stream.byteCount;
    stream.lastStatsAt = now;

    for (const stats of stream.listenerStats.values()) {
      stats.bitsPerSecond = Math.max(0, (stats.bytes - stats.lastBytes) * 8 / elapsedSeconds);
      stats.lastBytes = stats.bytes;
    }
    for (const [client, clientId] of stream.controlClients) {
      if (client.destroyed || client.writableLength > MAX_SOCKET_BUFFER_BYTES) {
        logger.warn('control_client_backpressure', { stream: stream.name, client: clientId, writableLength: client.writableLength });
        client.destroy();
        removeWsClient(stream, client);
        continue;
      }
      const listenerBitsPerSecond = stream.listenerStats.get(clientId)?.bitsPerSecond || 0;
      sendWsJson(client, {
        type: 'stats',
        totalListeners,
        listenerBitsPerSecond,
        lastHeardAt: lastHeard.at,
        lastHeardLabel: lastHeard.label,
        secondsSinceLastHeard: lastHeard.secondsSince,
        levelPeak: now - stream.levelPeakAt > 400 ? 0 : stream.levelPeak,
        hasUdp: stream.packetCount > 0 && Date.now() - stream.lastUdpAt < 3000,
        activeListeners: stream.listenerStats.size,
        softwareVersion: SOFTWARE_VERSION,
        serverInstanceId,
      });
    }
  }
}

function buildListStatus(now = Date.now()) {
  const streamStates = streams.map((stream) => {
    const lastHeard = getLastHeard(stream, now);
    return {
      ...publicStreamState(stream),
      lastHeardAt: lastHeard.at,
      lastHeardLabel: lastHeard.label,
      secondsSinceLastHeard: lastHeard.secondsSince,
      hasUdp: stream.packetCount > 0 && Date.now() - stream.lastUdpAt < 3000,
      activeListeners: stream.listenerStats.size,
    };
  });
  return {
    type: 'listStatus',
    streams: streamStates,
    activeUsers: uniqueListenerCount(streams),
  };
}

function broadcastListStatus() {
  if (!statusClients.size) return;
  const status = buildListStatus();
  for (const socket of statusClients) {
    if (socket.destroyed || socket.writableLength > MAX_SOCKET_BUFFER_BYTES) {
      socket.destroy();
      statusClients.delete(socket);
      continue;
    }
    sendWsJson(socket, status);
  }
}

function peakOfFloatPcm(buffer) {
  let peak = 0;
  for (let offset = 0; offset + 4 <= buffer.length; offset += 4) {
    const value = Math.abs(buffer.readFloatLE(offset));
    if (Number.isFinite(value) && value > peak) peak = value;
  }
  return Math.min(1, peak);
}

function sendHtml(res, body) {
  res.writeHead(200, {
    'content-type': 'text/html; charset=utf-8',
    'cache-control': 'no-store',
    ...securityHeaders(),
  });
  res.end(body);
}

function renderPlayerPage(template, softwareVersion, basePath = '/') {
  return String(template)
    .replace(/__SOFTWARE_VERSION__/g, softwareVersion)
    .replace(/__APP_BASE_PATH__/g, basePath);
}

function normalizeAppBasePath(value) {
  const raw = String(value || '/').trim();
  if (raw === '/' || raw === '') return '/';
  if (!/^\/[a-zA-Z0-9_-]+(?:\/[a-zA-Z0-9_-]+)*\/?$/.test(raw)) {
    throw new Error('web.base_path must be / or a URL path such as /opus/');
  }
  return `${raw.replace(/\/+$/, '')}/`;
}

function sendAsset(res, body, contentType, cacheControl = 'no-store') {
  res.writeHead(200, {
    'content-type': contentType,
    'cache-control': cacheControl,
    ...securityHeaders(),
  });
  res.end(body);
}

function sendJsonResponse(res, value) {
  res.writeHead(200, {
    'content-type': 'application/json',
    'cache-control': 'no-store',
    ...securityHeaders(),
  });
  res.end(JSON.stringify(value));
}

function sendNotFound(res) {
  res.writeHead(404, { 'content-type': 'text/plain; charset=utf-8', ...securityHeaders() });
  res.end('not found\n');
}

function sendBadRequest(res) {
  res.writeHead(400, { 'content-type': 'text/plain; charset=utf-8', ...securityHeaders() });
  res.end('bad request\n');
}

function loadAdminTlsOptions() {
  if (!adminTlsKeyPath || !adminTlsCertPath) {
    warnWebAdminSecureWithoutTls('certificate paths are not configured', {
      key: adminTlsKeyPath || 'missing',
      cert: adminTlsCertPath || 'missing',
    });
    return null;
  }

  const resolvedKey = path.resolve(adminTlsKeyPath);
  const resolvedCert = path.resolve(adminTlsCertPath);
  if (!fs.existsSync(resolvedKey) || !fs.existsSync(resolvedCert)) {
    warnWebAdminSecureWithoutTls('certificate files were not found', {
      key: resolvedKey,
      cert: resolvedCert,
    });
    return null;
  }

  try {
    return {
      key: fs.readFileSync(resolvedKey),
      cert: fs.readFileSync(resolvedCert),
    };
  } catch (err) {
    warnWebAdminSecureWithoutTls(`certificate files could not be read: ${err.message}`, {
      key: resolvedKey,
      cert: resolvedCert,
    });
    return null;
  }
}

function generateSelfSignedCertificate({ adminTlsCertPath, adminTlsKeyPath, serverConfigPath, tlsCertPath, tlsKeyPath }) {
  const openssl = spawnSync('openssl', ['version'], { encoding: 'utf8' });
  if (openssl.error || openssl.status !== 0) {
    throw new Error('openssl is required. Install it first, for example: sudo apt install openssl');
  }

  const certDir = path.resolve('certs');
  const keyPath = path.resolve(certDir, 'admin.key');
  const certPath = path.resolve(certDir, 'admin.crt');
  fs.mkdirSync(certDir, { recursive: true });

  if (!fs.existsSync(keyPath) || !fs.existsSync(certPath)) {
    const result = spawnSync('openssl', [
      'req',
      '-x509',
      '-newkey',
      'rsa:4096',
      '-nodes',
      '-keyout',
      keyPath,
      '-out',
      certPath,
      '-days',
      '365',
      '-subj',
      '/CN=udp-airband-admin',
    ], { encoding: 'utf8' });
    if (result.error || result.status !== 0) {
      throw new Error((result.stderr || result.error && result.error.message || 'openssl failed').trim());
    }
  }

  if (!String(adminTlsKeyPath || '').trim()) {
    setServerConfigSetting(serverConfigPath, 'admin', 'key', path.relative(process.cwd(), keyPath), fs, path);
  }
  if (!String(adminTlsCertPath || '').trim()) {
    setServerConfigSetting(serverConfigPath, 'admin', 'cert', path.relative(process.cwd(), certPath), fs, path);
  }
  setServerConfigSetting(serverConfigPath, 'admin', 'secure', 'true', fs, path);

  logger.plain('info', [
    'Generated Web Admin self-signed certificate:',
    `  Key:  ${keyPath}`,
    `  Cert: ${certPath}`,
    '  Updated [admin].secure, [admin].key, and [admin].cert in server.conf when needed.',
  ].join('\n'));

  if (shouldAskInteractiveQuestion()) {
    const answer = askYesNo('Do you also want to enable SSL for the public stream server with this certificate? This is optional and usually unnecessary behind a reverse proxy. [y/N] ');
    if (answer === null) {
      logger.plain('info', 'Public stream SSL was left unchanged because no terminal answer could be read.');
    } else if (answer) {
      setServerConfigSetting(serverConfigPath, 'ssl', 'enabled', 'true', fs, path);
      if (!String(tlsKeyPath || '').trim()) setServerConfigSetting(serverConfigPath, 'ssl', 'key', path.relative(process.cwd(), keyPath), fs, path);
      if (!String(tlsCertPath || '').trim()) setServerConfigSetting(serverConfigPath, 'ssl', 'cert', path.relative(process.cwd(), certPath), fs, path);
      logger.plain('info', 'Public stream SSL was enabled in [ssl].');
    } else {
      logger.plain('info', 'Public stream SSL was left unchanged. This is fine when the stream server is behind a reverse proxy.');
    }
  } else {
    logger.plain('info', 'Public stream SSL was left unchanged because this terminal is not interactive.');
  }
}

function shouldAskInteractiveQuestion() {
  return Boolean(process.stdin && process.stdin.isTTY && process.stdout && process.stdout.isTTY);
}

function askYesNo(question) {
  const device = process.platform === 'win32' ? 'CON' : '/dev/tty';
  let fd;
  try {
    fd = fs.openSync(device, 'r+');
    fs.writeSync(fd, question);
    const buffer = Buffer.alloc(64);
    const bytes = fs.readSync(fd, buffer, 0, buffer.length, null);
    return /^y(es)?$/i.test(buffer.toString('utf8', 0, bytes).trim());
  } catch (err) {
    if (err && ['EAGAIN', 'EWOULDBLOCK', 'EINTR', 'ENXIO', 'ENOENT'].includes(err.code)) {
      return null;
    }
    throw err;
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
  }
}

function loadTlsOptions() {
  if (!tlsKeyPath || !tlsCertPath) {
    logger.warn('ssl_fallback_http', { reason: 'missing certificate path', key: tlsKeyPath || 'missing', cert: tlsCertPath || 'missing' });
    return null;
  }

  const resolvedKey = path.resolve(tlsKeyPath);
  const resolvedCert = path.resolve(tlsCertPath);
  if (!fs.existsSync(resolvedKey) || !fs.existsSync(resolvedCert)) {
    logger.warn('ssl_fallback_http', { reason: 'certificate file not found', key: resolvedKey, cert: resolvedCert });
    return null;
  }

  try {
    return {
      key: fs.readFileSync(resolvedKey),
      cert: fs.readFileSync(resolvedCert),
    };
  } catch (err) {
    logger.warn('ssl_fallback_http', { reason: 'certificate read failed', error: err.message });
    return null;
  }
}

function isTlsRequest(req) {
  return Boolean(req.socket && req.socket.encrypted);
}

function formatUrl(protocol, host, port) {
  const defaultPort = protocol === 'https' ? 443 : 80;
  return `${protocol}://${host}${port === defaultPort ? '' : `:${port}`}`;
}

function isLoopbackHost(host) {
  const normalized = String(host).trim().toLowerCase();
  return normalized === '127.0.0.1' || normalized === '::1' || normalized === 'localhost';
}

function isOverlappingHost(first, second) {
  const normalizedFirst = String(first).trim().toLowerCase();
  const normalizedSecond = String(second).trim().toLowerCase();
  return normalizedFirst === normalizedSecond
    || (isLoopbackHost(normalizedFirst) && isLoopbackHost(normalizedSecond))
    || normalizedFirst === '0.0.0.0'
    || normalizedSecond === '0.0.0.0'
    || normalizedFirst === '::'
    || normalizedSecond === '::';
}

function formatStreamStartupLine(stream) {
  const channelLabel = stream.channels === 1 ? 'mono' : 'stereo';
  return `Stream: ${stream.name} ( ${stream.udpHost}:${stream.udpPort} ) -> /${stream.name} (${stream.label}) ${channelLabel} @ ${stream.sampleRate} Hz`;
}

function getRemoteAddress(req, socket) {
  const headers = req && req.headers ? req.headers : {};
  const forwarded = firstHeaderValue(headers['cf-connecting-ip'])
    || firstHeaderValue(headers['x-real-ip'])
    || firstForwardedFor(headers['x-forwarded-for']);
  return forwarded || (socket && socket.remoteAddress) || '';
}

function firstHeaderValue(value) {
  if (Array.isArray(value)) return firstHeaderValue(value[0]);
  return String(value || '').split(',')[0].trim();
}

function firstForwardedFor(value) {
  return firstHeaderValue(value);
}

function isExpectedClientSocketError(err) {
  return ['EPIPE', 'ECONNRESET', 'ECONNABORTED', 'ERR_STREAM_DESTROYED'].includes(err && err.code);
}

function normalizePath(value) {
  let pathOnly;
  try {
    pathOnly = decodeURIComponent(value.split('?')[0]);
  } catch {
    return null;
  }
  if (pathOnly.length > 1 && pathOnly.endsWith('/')) {
    return pathOnly.slice(0, -1);
  }
  return pathOnly;
}

function securityHeaders() {
  return {
    'x-content-type-options': 'nosniff',
    'x-frame-options': 'DENY',
    'referrer-policy': 'no-referrer',
    'content-security-policy': "default-src 'self'; script-src 'self' 'unsafe-inline' https://static.cloudflareinsights.com; style-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss:; media-src 'self' blob:; worker-src 'none'; frame-ancestors 'none'; base-uri 'self'",
  };
}

function logGeneratedServerConfig(filePath) {
  const separator = '############################################################';
  logger.plain('warn', [
    separator,
    'server.conf was missing and has been generated automatically.',
    '  File: ' + filePath,
    '  Source: built-in default configuration template.',
    '  Review this file before exposing the service publicly.',
    separator,
  ].join('\n'));
}

function logUpdatedServerConfig(filePath, added) {
  const separator = '############################################################';
  logger.plain('warn', [
    separator,
    'server.conf was updated with missing default settings.',
    '  File: ' + filePath,
    '  Temporary file: server.conf.tmp was generated and removed automatically.',
    '  Added settings: ' + (added && added.length ? added.join(', ') : 'none'),
    '  Existing local values were preserved.',
    '  Startup stopped because server.conf changed; review the updated configuration before starting the server again.',
    separator,
  ].join('\n'));
}

function fatal(message) {
  logger.error('fatal', { message });
  process.exit(1);
}

function hasWebAdminUser() {
  if (!adminDatabase) return false;
  try {
    const row = adminDatabase.db.prepare('SELECT COUNT(*) AS count FROM admin_users WHERE enabled = 1 AND deleted_at IS NULL').get();
    return Number(row && row.count) > 0;
  } catch {
    return false;
  }
}

function warnWebAdminInsecure() {
  const separator = '############################################################';
  logger.plain('warn', [
    separator,
    'Web Admin secure mode is disabled.',
    '  [admin].secure = false keeps Web Admin on HTTP and disables ALTCHA challenges.',
    '  Login rate limits remain active, but brute-force protection is reduced.',
    '  Set [admin].secure = true to enable captcha protection.',
    '  If [admin].key and [admin].cert are empty, Web Admin will still run on HTTP and must be placed behind an HTTPS reverse proxy for captcha to work in browsers.',
    '  Or run node server.js --generate-cert to create self-signed certificates for direct HTTPS access.',
    separator,
  ].join('\n'));
}

function warnWebAdminSecureWithoutTls(reason, details = {}) {
  const separator = '############################################################';
  const lines = [
    separator,
    'Web Admin secure mode is enabled, but no usable TLS certificate was loaded.',
    `  Reason: ${reason}.`,
  ];
  if (details.key) lines.push(`  Key: ${details.key}`);
  if (details.cert) lines.push(`  Cert: ${details.cert}`);
  lines.push(
    '  The Web Admin server will continue on HTTP with ALTCHA captcha enabled.',
    '  A reverse proxy must provide HTTPS to browsers for captcha verification to work.',
    '  Or run node server.js --generate-cert and restart to use self-signed HTTPS directly.',
    separator,
  );
  logger.plain('warn', lines.join('\n'));
}

function warnIfWebAdminNeedsSetup() {
  if (hasWebAdminUser()) return;
  const separator = '############################################################';
  logger.plain('warn', [
    separator,
    'Web Admin is enabled but no administrator account exists yet.',
    '  Login will not work until you create the admin user.',
    '  Run: node server.js --createuser USER',
    '  The interactive compatibility command npm run admin:setup is also available.',
    '  If custom secrets are desired, configure them before creating the admin user.',
    separator,
  ].join('\n'));
}
function logGeneratedAdminSecrets(filePath) {
  const separator = '############################################################';
  logger.plain('warn', [
    separator,
    'Web Admin secrets were generated automatically on first startup.',
    '  File: ' + filePath,
    '  Keep this file private and include it in backups.',
    '  These secrets protect admin sessions, CSRF tokens, and ALTCHA challenges.',
    '  You can replace them with custom ADMIN_AUTH_SECRET and ADMIN_ALTCHA_SECRET values.',
    '  If you want custom secrets, configure them before creating admin users or accepting real admin sessions.',
    '  Changing secrets later invalidates existing Web Admin sessions and login challenges.',
    separator,
  ].join('\n'));
}
function handleLegacyJsonRuntimeStorage(inspection) {
  if (!inspection || inspection.action === 'none') return;
  const separator = '############################################################';
  if (inspection.action === 'archive') {
    const backupDir = archiveLegacyJsonFiles({
      dataDir,
      files: inspection.legacyFiles,
      fs,
      path,
    });
    logger.plain('warn', [
      separator,
      'Legacy JSON runtime data was detected, but SQLite is newer and passed integrity checks.',
      '  The JSON files look like leftovers from an older migration and were archived automatically.',
      `  Files: ${inspection.legacyFiles.join(', ')}`,
      `  Newest SQLite file: ${inspection.newestSqliteFile || sqliteFile}`,
      `  JSON backup: ${backupDir}`,
      separator,
    ].join('\n'));
    return;
  }

  logger.plain('warn', [
    separator,
    'Legacy JSON runtime data was detected.',
    '  Version 1.8 uses SQLite exclusively and will not read these JSON files during normal startup.',
    `  Files: ${inspection.legacyFiles.join(', ')}`,
    `  SQLite destination: ${sqliteFile}`,
    inspection.reason === 'json_newer_than_sqlite'
      ? `  The JSON files are newer than SQLite. Newest JSON: ${inspection.newestJsonFile}`
      : '  No existing SQLite runtime database was found.',
    '  Stop the server and migrate the data with: node server.js --migrate',
    '  Migration merges the data into SQLite and preserves the JSON files in a backup directory.',
    separator,
  ].join('\n'));
}

function confirmStorageMigration({ serverConfigPath, sqliteFile }) {
  logger.plain('warn', [
    'Storage migration requested.',
    '  From: legacy JSON runtime files',
    '  To: SQLite',
    `  Server config: ${serverConfigPath}`,
    `  SQLite file: ${sqliteFile}`,
    '  Existing SQLite data will be merged. The JSON files will be moved to a backup directory.',
  ].join('\n'));

  const answer = readTerminalConfirmation('Continue migration JSON -> SQLite? Type Y to continue or N to cancel: ');
  if (!['y', 'yes'].includes(answer.toLowerCase())) {
    throw new Error('Storage migration cancelled by user.');
  }
}

function readTerminalConfirmation(question) {
  const device = process.platform === 'win32' ? 'CON' : '/dev/tty';
  let fd;
  try {
    fd = fs.openSync(device, 'r+');
    fs.writeSync(fd, question);
    const buffer = Buffer.alloc(32);
    const bytes = fs.readSync(fd, buffer, 0, buffer.length, null);
    return buffer.subarray(0, bytes).toString('utf8').trim();
  } catch (err) {
    throw new Error(`Storage migration requires an interactive terminal confirmation. ${err.message}`);
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
  }
}

function printHelp() {
  process.stdout.write(`UDP Airband Server ${SOFTWARE_VERSION}

Usage:
  node server.js [options]
  npm start -- [options]

Core options:
  --help, -h                    Show this help and exit.
  -D                            Enable debug logging, timestamps, colors, and encoder output.
  --server-config PATH          Server configuration file. Default: server.conf.
  --server-conf PATH            Alias for --server-config.
  --config PATH                 Streams configuration file. Overrides [streams].file.
  --data-dir PATH               Directory for runtime data. Default: ./data.

Storage:
  --sqlite-file PATH            SQLite database path. Relative paths use --data-dir.
  --migrate [sqlite]            Import legacy JSON runtime data into SQLite and exit.
                                Requires Y/N confirmation and preserves JSON files as backups.

Public web player:
  --http-host HOST              Web player bind host. Overrides [web].host.
  --http-port PORT              Web player port. Overrides [web].port.
  --http PORT                   Alias for --http-port.

Web Admin:
  --webserver PORT              Enable Web Admin on PORT. Overrides [admin].enabled and [admin].port.
  --webadmin PORT               Alias for --webserver.
  --webadmin-host HOST          Web Admin bind host. Overrides [admin].host.
  --webadmin-secure true|false  Enable Web Admin secure mode/captcha. Uses HTTPS only when key/cert exist.
  --webadmin-key PATH           Web Admin TLS private key path. Overrides [admin].key.
  --webadmin-cert PATH          Web Admin TLS certificate path. Overrides [admin].cert.
  --generate-cert               Generate certs/admin.key and certs/admin.crt with openssl, update [admin],
                                and optionally enable [ssl] for the public stream server.

Administrator accounts:
  --createuser USER [--password PASSWORD]
                                Create an administrator account. Without --password, prompts hidden input.
  --modifyuser USER --password [PASSWORD]
                                Change its password and close its active sessions. Without a value, prompts hidden input.
  --modifyuser USER enable|disable
                                Enable or disable an account. Disabling closes active sessions.
  --deleteuser USER             Delete an account after Y/N confirmation and close its sessions.
  --listusers                   List accounts and their lifecycle timestamps.

UDP and streams:
  --udp-host HOST               Default UDP bind host for streams without udpHost.

Geolocation:
  --geo-key VALUE               Reserved geolocation API key setting. ipwhois does not require it.

TLS / HTTPS:
  --ssl-enabled true|false      Enable HTTPS when valid key and cert are configured.
  --tls-enabled true|false      Alias for --ssl-enabled.
  --tls-key PATH                TLS private key path. Overrides [ssl].key.
  --https-key PATH              Alias for --tls-key.
  --tls-cert PATH               TLS certificate path. Overrides [ssl].cert.
  --https-cert PATH             Alias for --tls-cert.

Audio profiles:
  RAW                          Original float32 PCM.
  Normal                       IMA ADPCM (default), 40 ms frames.
  Low Data                     Native Opus, 20 ms frames, 20/32 kb/s at 8/16 kHz.
  All profiles use AudioWorklet. Audio settings are fixed; no configuration is required.

Logging:
  --log-level LEVEL             off, error, warn, info, or debug.
  --log-timestamps true|false   Add timestamps to logs.
  --log-colors true|false       Color console log levels.

Examples:
  node server.js
  node server.js -D
  node server.js --webserver 8584
  node server.js --createuser admin
  node server.js --modifyuser admin disable
  node server.js --listusers
  node server.js --migrate
  node server.js --config streams.json --http-host 0.0.0.0 --http-port 8585
`);
}

function hasAdministratorCommand(parsedArgs) {
  return ['createuser', 'modifyuser', 'deleteuser', 'listusers'].some((name) => parsedArgs[name] !== undefined);
}
