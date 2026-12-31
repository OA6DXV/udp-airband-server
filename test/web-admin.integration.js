'use strict';

const assert = require('assert');
const childProcess = require('child_process');
const dgram = require('dgram');
const fs = require('fs');
const http = require('http');
const net = require('net');
const os = require('os');
const path = require('path');
const { DatabaseSync } = require('node:sqlite');
const binary = process.env.AIRBAND_BINARY || path.resolve(__dirname, '../bin/udp-airband-server');

const projectDir = path.resolve(__dirname, '..');
const TEST_AUTH_ENV = {
  ADMIN_AUTH_SECRET: 'integration-auth-secret-that-is-at-least-thirty-two-bytes',
  ADMIN_ALTCHA_SECRET: 'integration-altcha-secret-that-is-at-least-thirty-two-bytes',
  ADMIN_TRUSTED_PROXIES: '127.0.0.1,::1',
};
const adminSessions = new Map();

run().catch((err) => {
  console.error(err);
  process.exitCode = 1;
});

async function run() {
  const temporaryDir = fs.mkdtempSync(path.join(os.tmpdir(), 'udp-airband-admin-test-'));
  const publicPort = await reserveTcpPort();
  const adminPort = await reserveTcpPort();
  const configuredAdminPort = await reserveTcpPort();
  const initialUdpPort = await reserveUdpPort();
  const updatedUdpPort = await reserveUdpPort();
  const occupiedUdpPort = await reserveUdpPort();
  const configPath = path.join(temporaryDir, 'streams.json');
  const serverConfigPath = path.join(temporaryDir, 'server.conf');
  const dataDir = path.join(temporaryDir, 'data');
  fs.mkdirSync(dataDir, { recursive: true });
  const runtimeDatabasePath = path.join(dataDir, 'localdb.sqlite');
  await createTestAdministrator(runtimeDatabasePath);
  seedGeoRecords(runtimeDatabasePath, [
    geoRecord('8.8.8.0', 'PE', 'Peru', 'Cusco'),
    geoRecord('203.0.114.0', 'PE', 'Peru', 'Cusco'),
    geoRecord('203.0.115.0', 'PE', 'Peru', 'Lima'),
    geoRecord('198.51.100.0', 'US', 'United States', 'Miami'),
    geoRecord('127.0.0.1', '', 'Local IP', 'Local IP', 'local'),
  ]);
  fs.writeFileSync(serverConfigPath, [
    '[web]',
    'host = 127.0.0.1',
    `port = ${publicPort}`,
    '',
    '[admin]',
    'host = 127.0.0.1',
    `port = ${configuredAdminPort}`,
    'enabled = false',
    '',
  ].join('\n'));
  childProcess.execFileSync(binary, ['--server-config', serverConfigPath, '--data-dir', dataDir], { cwd: temporaryDir });
  fs.writeFileSync(configPath, JSON.stringify({
    streams: [{
      name: 'test',
      label: 'Initial test',
      udpHost: '127.0.0.1',
      udpPort: initialUdpPort,
      sampleRate: 8000,
      channels: 1,
    }],
  }));


  const child = childProcess.spawn(binary, [
    '--server-config', serverConfigPath,
    '--config', configPath,
    '--data-dir', dataDir,
    '--http-host', '127.0.0.1',
    '--http-port', String(publicPort),
    '--webserver', String(adminPort),
  ], {
    cwd: projectDir,
    env: { ...process.env, ...TEST_AUTH_ENV },
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  let output = '';
  child.stdout.on('data', (chunk) => { output += chunk; });
  child.stderr.on('data', (chunk) => { output += chunk; });

  const occupiedSocket = dgram.createSocket('udp4');
  try {
    const loginPage = await waitFor(() => request(adminPort, '/'));
    assert.match(loginPage.body, /id="loginForm"/);
    assert.match(loginPage.body, /<form[^>]+novalidate/);
    assert.strictEqual((await request(adminPort, '/api/state')).statusCode, 401);
    assert.strictEqual((await request(adminPort, '/api/users/geo?mode=live')).statusCode, 401);
    const altchaWorker = await request(adminPort, '/altcha-pbkdf2.js');
    assert.strictEqual(altchaWorker.statusCode, 200);
    assert.match(altchaWorker.body, /onmessage/);
    await loginTestAdmin(adminPort, true);
    const initialState = await waitFor(() => requestJson(adminPort, '/api/state'));
    assert.ok(initialState.serverInstanceId);
    await waitFor(() => output.includes('webadmin_config_override') && output.includes('priority=command-line'));
    assert.doesNotMatch(output, /Legacy JSON runtime data was detected/);
    assert.match(output, /webadmin_config_override source=--webserver/);
    assert.match(output, /overridden="admin\.enabled,admin\.port"/);

    const adminPage = await request(adminPort, '/');
    assert.strictEqual(adminPage.statusCode, 200);
    assert.match(adminPage.body, /Web Admin/);
    assert.match(adminPage.body, /last 12 hours/);
    assert.match(adminPage.body, /id="languageSelect"/);
    assert.match(adminPage.body, /id="revertStreams"/);
    assert.match(adminPage.headers['content-security-policy'], /frame-ancestors 'none'/);

    const usersPage = await request(adminPort, '/users');
    assert.strictEqual(usersPage.statusCode, 200);
    assert.match(usersPage.body, /Web Admin/);
    assert.match(usersPage.body, /id="geoChart"/);
    assert.match(usersPage.body, /id="liveGeoButton"/);
    assert.match(usersPage.body, /\/users\.js/);
    assert.match(usersPage.headers['content-security-policy'], /https:\/\/www\.gstatic\.com/);

    const geoResponse = await request(adminPort, '/api/users/geo');
    assert.strictEqual(geoResponse.statusCode, 200);
    assert.doesNotMatch(geoResponse.body, /203\.0\.113\.0|127\.0\.0\.1/);
    const geoPayload = JSON.parse(geoResponse.body);
    assert.strictEqual(geoPayload.totalListeners, 4);
    assert.deepStrictEqual(geoPayload.countries[0], {
      code: 'PE',
      country: 'Peru',
      listeners: 3,
      topCities: [
        { city: 'Cusco', listeners: 2 },
        { city: 'Lima', listeners: 1 },
      ],
    });

    assert.deepStrictEqual(await requestJson(adminPort, '/api/users/geo?mode=live'), {
      countries: [], totalListeners: 0, totalActiveListeners: 0, unlocatedListeners: 0,
    });
    const liveSockets = [];
    try {
      liveSockets.push(await openControlWebSocket(publicPort, '/test/control?clientId=live-client-first', { 'X-Forwarded-For': '8.8.8.42' }));
      liveSockets.push(await openControlWebSocket(publicPort, '/test/audio?clientId=live-client-first', { 'X-Forwarded-For': '8.8.8.42' }));
      liveSockets.push(await openControlWebSocket(publicPort, '/test/control?clientId=live-client-second', { 'X-Forwarded-For': '8.8.8.99' }));
      liveSockets.push(await openControlWebSocket(publicPort, '/test/control?clientId=live-client-monitor&monitor=1', { 'X-Forwarded-For': '8.8.8.99' }));
      liveSockets.push(await openControlWebSocket(publicPort, '/test/control?clientId=live-client-local'));
      const live = await requestJson(adminPort, '/api/users/geo?mode=live');
      assert.strictEqual(live.totalActiveListeners, 3, 'exclude monitors and count multiple sockets per visitor once');
      assert.strictEqual(live.totalListeners, 2, 'different clients in the same anonymized subnet must each count');
      assert.equal((await requestJson(adminPort, '/api/state')).activeListeners, 1, 'only one visitor has open audio');
      assert.strictEqual(live.unlocatedListeners, 1);
      assert.strictEqual(live.countries[0].listeners, 2);
      assert.deepStrictEqual(live.countries[0].topCities, [{ city: 'Cusco', listeners: 2 }]);
      assert.doesNotMatch(JSON.stringify(live), /8\.8\.8|127\.0\.0|live-client|anonymizedIp|connectedAt/);
      liveSockets[0].close();
      await waitFor(() => output.includes('client_connected'));
      assert.strictEqual((await requestJson(adminPort, '/api/users/geo?mode=live')).totalActiveListeners, 3);
      liveSockets[1].close();
      await waitFor(async () => {
        const current = await requestJson(adminPort, '/api/users/geo?mode=live');
        return current.totalListeners === 1 && current.totalActiveListeners === 2;
      });
    } finally {
      liveSockets.forEach((connection) => connection.close());
    }
    await waitFor(async () => (await requestJson(adminPort, '/api/users/geo?mode=live')).totalActiveListeners === 0);
    assert.strictEqual((await requestJson(adminPort, '/api/users/geo')).totalListeners, 4, 'live disconnects must leave historical cache intact');

    const publicPage = await request(publicPort, '/');
    assert.strictEqual(publicPage.statusCode, 200);
    assert.match(publicPage.body, /Initial test/);

    const activePlayer = await openControlWebSocket(publicPort, '/test/control?clientId=integration-player');
    const hubMonitor = await openControlWebSocket(publicPort, '/test/control?monitor=1&clientId=integration-hub');
    await activePlayer.waitForMessage('config');
    await hubMonitor.waitForMessage('config');

    const updated = {
      streams: [{
        name: 'test',
        label: 'Updated live',
        udpHost: '127.0.0.1',
        udpPort: updatedUdpPort,
        sampleRate: 8000,
        channels: 1,
      }],
    };
    const csrfRejected = await request(adminPort, '/api/streams/reload', {
      method: 'POST',
      skipCsrf: true,
    });
    assert.strictEqual(csrfRejected.statusCode, 403);

    const updateResponse = await requestJson(adminPort, '/api/streams', {
      method: 'PUT',
      headers: { 'content-type': 'application/json', 'x-admin-request': '1' },
      body: JSON.stringify(updated),
    });
    assert.strictEqual(updateResponse.ok, true);
    assert.strictEqual(updateResponse.audit.changeCount, 1);
    assert.strictEqual(JSON.parse(fs.readFileSync(configPath, 'utf8')).streams[0].label, 'Updated live');
    const unavailableMessage = await activePlayer.waitForMessage('streamUnavailable');
    assert.strictEqual(unavailableMessage.reason, 'configuration_changed');
    assert.strictEqual(unavailableMessage.redirectTo, '/');
    const catalogMessage = await hubMonitor.waitForMessage('streamCatalogChanged');
    assert.strictEqual(catalogMessage.streams[0].label, 'Updated live');

    await sendUdpFloat(updatedUdpPort);
    const activeState = await waitFor(async () => {
      const state = await requestJson(adminPort, '/api/state');
      return state.streams[0].hasUdp ? state : null;
    });
    assert.strictEqual(activeState.streams[0].udpPort, updatedUdpPort);
    assert.ok(['systemd', 'console', 'unknown'].includes(activeState.runtimeMode));

    fs.writeFileSync(configPath, JSON.stringify({
      streams: [{
        ...updated.streams[0],
        label: 'Reloaded from disk',
      }],
    }));
    const updatedPlayer = await openControlWebSocket(publicPort, '/test/control?clientId=integration-updated-player');
    await updatedPlayer.waitForMessage('config');
    const reloadResponse = await requestJson(adminPort, '/api/streams/reload', {
      method: 'POST',
      headers: { 'x-admin-request': '1' },
    });
    assert.match(reloadResponse.message, /reloaded from disk/);
    assert.strictEqual(reloadResponse.streams[0].label, 'Reloaded from disk');
    const liveUpdateMessage = await updatedPlayer.waitForMessage('streamUpdated');
    assert.strictEqual(liveUpdateMessage.stream.label, 'Reloaded from disk');
    assert.strictEqual(updatedPlayer.socket.destroyed, false);

    const section = { id: 'receiver', name: 'Receiver' };
    const layoutOnly = {
      sections: [section],
      streams: [{ ...updated.streams[0], label: 'Reloaded from disk', sectionId: section.id }],
    };
    const layoutResponse = await requestJson(adminPort, '/api/streams', {
      method: 'PUT',
      body: JSON.stringify(layoutOnly),
    });
    assert.strictEqual(layoutResponse.changeScope, 'none');
    assert.deepStrictEqual(JSON.parse(fs.readFileSync(configPath, 'utf8')), layoutOnly);
    assert.strictEqual(updatedPlayer.socket.destroyed, false);
    assert.match((await request(publicPort, '/')).body, /Receiver/);
    const invalidLayout = await request(adminPort, '/api/streams', {
      method: 'PUT',
      body: JSON.stringify({ ...layoutOnly, sections: [] }),
    });
    assert.strictEqual(invalidLayout.statusCode, 400);
    assert.deepStrictEqual(JSON.parse(fs.readFileSync(configPath, 'utf8')), layoutOnly);

    const existingAudio = new WebSocket(`ws://127.0.0.1:${publicPort}/test/audio?clientId=integration-updated-player`);
    await new Promise((resolve, reject) => { existingAudio.onopen = resolve; existingAudio.onerror = reject; });
    const secondStream = { ...updated.streams[0], name: 'second', sectionId: section.id, udpPort: await reserveUdpPort() };
    await requestJson(adminPort, '/api/streams', {
      method: 'PUT',
      body: JSON.stringify({ sections: [section], streams: [...layoutOnly.streams, secondStream] }),
    });
    let received = 0;
    existingAudio.onmessage = () => { received++; };
    await sendUdpFloat(updatedUdpPort);
    await waitFor(() => received === 1);
    assert.equal(updatedPlayer.socket.destroyed, false);
    const list = await openControlWebSocket(publicPort, '/status');
    assert.equal((await list.waitForMessage('listStatus')).streams.length, 2);
    const otherAudio = await openControlWebSocket(publicPort, '/second/audio?clientId=second-listener');
    const sameBrowser = await openControlWebSocket(publicPort, '/second/audio?clientId=integration-updated-player');
    const duplicate = await openControlWebSocket(publicPort, '/second/audio?clientId=second-listener');
    duplicate.close();
    const abandoned = await openControlWebSocket(publicPort, '/second/adpcm?clientId=abandoned-audio');
    abandoned.socket.end();
    await waitFor(async () => (await requestJson(adminPort, '/api/state')).activeListeners === 2);
    assert(abandoned.socket.destroyed || abandoned.socket.readableEnded);
    const reopened = await openControlWebSocket(publicPort, '/status');
    const snapshot = await reopened.waitForMessage('listStatus');
    assert.equal(snapshot.activeUsers, 2);
    assert.deepEqual(snapshot.streams.map(s => s.activeListeners), [1, 2]);
    reopened.close();
    sameBrowser.close();
    otherAudio.close();
    const reorderPlayer = await openControlWebSocket(publicPort, '/test/control?clientId=reorder-player');
    await reorderPlayer.waitForMessage('config');
    const reordered = { sections: [section], streams: [secondStream, ...layoutOnly.streams] };
    const reorderResponse = await requestJson(adminPort, '/api/streams', {
      method: 'PUT', body: JSON.stringify(reordered),
    });
    assert.strictEqual(reorderResponse.changeScope, 'none');
    const changed = await list.waitForMessage('streamCatalogChanged');
    assert.equal(changed.streams[0].name, 'second');
    assert.equal(changed.streams[0].sectionId, section.id);
    list.close();
    assert.deepStrictEqual(JSON.parse(fs.readFileSync(configPath, 'utf8')), reordered);
    assert.deepStrictEqual(reorderResponse.streams.map((stream) => stream.name), ['second', 'test']);
    assert.strictEqual(reorderPlayer.socket.destroyed, false);
    fs.writeFileSync(configPath, JSON.stringify({ sections: [{ ...section, name: 'Manual receiver' }], streams: [...layoutOnly.streams, secondStream] }));
    const manualLayout = await requestJson(adminPort, '/api/streams/reload', { method: 'POST' });
    assert.deepStrictEqual(manualLayout.streams.map((stream) => stream.name), ['test', 'second']);
    assert.strictEqual(manualLayout.sections[0].name, 'Manual receiver');
    assert.match((await request(publicPort, '/')).body, /Manual receiver/);
    assert.strictEqual(reorderPlayer.socket.destroyed, false);
    reorderPlayer.close();
    await requestJson(adminPort, '/api/streams', { method: 'PUT', body: JSON.stringify(layoutOnly) });
    const layoutDatabase = new DatabaseSync(runtimeDatabasePath);
    assert.equal(layoutDatabase.prepare("SELECT COUNT(*) AS n FROM sqlite_master WHERE name IN ('stream_sections','stream_layout')").get().n, 0);
    layoutDatabase.close();
    updatedPlayer.close();

    await bindUdp(occupiedSocket, occupiedUdpPort);
    const failedUpdate = await request(adminPort, '/api/streams', {
      method: 'PUT',
      headers: { 'content-type': 'application/json', 'x-admin-request': '1' },
      body: JSON.stringify({
        streams: [{
          ...updated.streams[0],
          udpPort: occupiedUdpPort,
        }],
      }),
    });
    assert.strictEqual(failedUpdate.statusCode, 409);
    assert.equal(existingAudio.readyState, WebSocket.OPEN);

    await sendUdpFloat(updatedUdpPort);
    const rolledBackState = await requestJson(adminPort, '/api/state');
    await waitFor(() => received === 2);
    existingAudio.close();
    assert.strictEqual(rolledBackState.streams[0].udpPort, updatedUdpPort);
    assert.strictEqual(JSON.parse(fs.readFileSync(configPath, 'utf8')).streams[0].udpPort, updatedUdpPort);

    assert.equal(rolledBackState.serverInstanceId, initialState.serverInstanceId);
    const restart = await request(adminPort, '/api/restart', { method: 'POST' });
    assert.equal(restart.statusCode, 202);
    assert.equal(JSON.parse(restart.body).serverInstanceId, initialState.serverInstanceId);
    await waitFor(() => child.exitCode === 0);
    console.log('web admin integration test passed');
  } catch (err) {
    err.message = `${err.message}\nServer output:\n${output}`;
    throw err;
  } finally {
    occupiedSocket.close();
    child.kill('SIGTERM');
    if (child.exitCode === null) await Promise.race([
      new Promise((resolve) => child.once('exit', resolve)),
      new Promise((resolve) => setTimeout(resolve, 2000)),
    ]);
    fs.rmSync(temporaryDir, { recursive: true, force: true });
  }

  await testConfigEnabledStartup();
}

function geoRecord(anonymizedIp, countryCode, country, city, source = 'ipwhois') {
  return {
    anonymizedIp,
    countryCode,
    country,
    city,
    lookedUpAt: Date.now(),
    source,
  };
}

function seedGeoRecords(sqliteFile, records) {
  const database = new DatabaseSync(sqliteFile);
  const insert = database.prepare(`
    INSERT INTO geo_cache (anonymized_ip, country_code, country, city, looked_up_at, source)
    VALUES (?, ?, ?, ?, ?, ?)
  `);
  for (const record of records) {
    insert.run(record.anonymizedIp, record.countryCode, record.country, record.city, record.lookedUpAt, record.source);
  }
  database.close();
}

async function testConfigEnabledStartup() {
  const temporaryDir = fs.mkdtempSync(path.join(os.tmpdir(), 'udp-airband-admin-config-test-'));
  const publicPort = await reserveTcpPort();
  const adminPort = await reserveTcpPort();
  const udpPort = await reserveUdpPort();
  const configPath = path.join(temporaryDir, 'streams.json');
  const serverConfigPath = path.join(temporaryDir, 'server.conf');
  const dataDir = path.join(temporaryDir, 'data');
  fs.writeFileSync(configPath, JSON.stringify({
    sections: [{ id: 'file-section', name: 'Section from file' }],
    streams: [{
      name: 'config-test',
      sectionId: 'file-section',
      label: 'Config enabled',
      udpHost: '127.0.0.1',
      udpPort,
      sampleRate: 8000,
      channels: 1,
    }],
  }));
  fs.writeFileSync(serverConfigPath, [
    '[web]',
    'host = 127.0.0.1',
    `port = ${publicPort}`,
    '',
    '[admin]',
    'host = 127.0.0.1',
    `port = ${adminPort}`,
    'enabled = true',
    '',
    '[storage]',
    'sqlite_file = runtime.sqlite',
    '',
  ].join('\n'));
  childProcess.execFileSync(binary, ['--server-config', serverConfigPath, '--data-dir', dataDir], { cwd: temporaryDir });

  fs.mkdirSync(dataDir, { recursive: true });
  await createTestAdministrator(path.join(dataDir, 'runtime.sqlite'));
  const staleLayoutDatabase = new DatabaseSync(path.join(dataDir, 'runtime.sqlite'));
  createLegacyLayout(staleLayoutDatabase);
  staleLayoutDatabase.prepare('INSERT INTO stream_sections (id, name, sort_order) VALUES (?, ?, ?)').run('stale', 'Stale DB section', 0);
  staleLayoutDatabase.prepare('INSERT INTO stream_layout (stream_name, sort_order, section_id) VALUES (?, ?, ?)').run('config-test', 0, 'stale');
  staleLayoutDatabase.close();

  const child = childProcess.spawn(binary, [
    '--server-config', serverConfigPath,
    '--config', configPath,
    '--data-dir', dataDir,
  ], {
    cwd: projectDir,
    env: { ...process.env, ...TEST_AUTH_ENV },
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let output = '';
  child.stdout.on('data', (chunk) => { output += chunk; });
  child.stderr.on('data', (chunk) => { output += chunk; });

  try {
    await waitFor(() => request(adminPort, '/api/auth/status'));
    await loginTestAdmin(adminPort);
    const state = await waitFor(() => requestJson(adminPort, '/api/state'));
    assert.strictEqual(state.streams[0].name, 'config-test');
    assert.deepStrictEqual(state.sections, [{ id: 'file-section', name: 'Section from file' }]);
    assert.strictEqual(state.streams[0].sectionId, 'file-section');
    const publicPage = await request(publicPort, '/');
    assert.match(publicPage.body, /Section from file/);
    assert.doesNotMatch(publicPage.body, /Stale DB section/);
    await waitFor(() => output.includes('webAdminEnabled=true') && output.includes('storageBackend=sqlite'));
    assert.doesNotMatch(output, /webadmin_config_override/);
  } catch (err) {
    err.message = `${err.message}\nConfig startup server output:\n${output}`;
    throw err;
  } finally {
    child.kill('SIGTERM');
    await Promise.race([
      new Promise((resolve) => child.once('exit', resolve)),
      new Promise((resolve) => setTimeout(resolve, 2000)),
    ]);
    assert.strictEqual(fs.existsSync(path.join(dataDir, 'runtime.sqlite')), true);
    fs.rmSync(temporaryDir, { recursive: true, force: true });
  }
}

async function createTestAdministrator(sqliteFile) {
  const cwd = path.dirname(sqliteFile);
  childProcess.execFileSync(binary, ['--sqlite-file', sqliteFile, '--createuser', 'admin',
    '--password', 'integration password is sufficiently long'], { cwd });
}

async function loginTestAdmin(port, forwardedHttps = false) {
  const proxyHeaders = forwardedHttps ? {
    'x-forwarded-for': '198.51.100.25',
    'x-forwarded-host': 'admin.example.test',
    'x-forwarded-proto': 'https',
  } : {};
  const statusResponse = await request(port, "/api/auth/status", { headers: proxyHeaders });
  const status = JSON.parse(statusResponse.body);
  const loginCookie = firstSetCookie(statusResponse.headers["set-cookie"]);
  const loginResponse = await request(port, "/api/auth/login", {
    method: "POST",
    headers: {
      "content-type": "application/json",
      cookie: loginCookie,
      "x-csrf-token": status.loginCsrfToken,
      ...proxyHeaders,
    },
    body: JSON.stringify({
      username: "admin",
      password: "integration password is sufficiently long",
    }),
  });
  assert.strictEqual(loginResponse.statusCode, 200, loginResponse.body);
  if (forwardedHttps) {
    assert.match(String(loginResponse.headers["set-cookie"]), /Secure/);
  }
  const body = JSON.parse(loginResponse.body);
  adminSessions.set(port, {
    cookie: firstSetCookie(loginResponse.headers["set-cookie"]),
    csrfToken: body.csrfToken,
  });
}

function firstSetCookie(value) {
  const header = Array.isArray(value) ? value[0] : value;
  return String(header || "").split(";")[0];
}

function request(port, pathname, options = {}) {
  return new Promise((resolve, reject) => {
    const method = options.method || 'GET';
    const auth = adminSessions.get(port);
    const headers = {
      ...(auth ? { cookie: auth.cookie } : {}),
      ...(options.headers || {}),
    };
    if (auth && !options.skipCsrf && !['GET', 'HEAD'].includes(method.toUpperCase())) {
      headers['x-csrf-token'] = auth.csrfToken;
    }
    const req = http.request({
      host: '127.0.0.1',
      port,
      path: pathname,
      method,
      headers,
    }, (res) => {
      const chunks = [];
      res.on('data', (chunk) => chunks.push(chunk));
      res.on('end', () => resolve({
        body: Buffer.concat(chunks).toString('utf8'),
        headers: res.headers,
        statusCode: res.statusCode,
      }));
    });
    req.on('error', reject);
    if (options.body) req.write(options.body);
    req.end();
  });
}

function createLegacyLayout(db) {
  db.exec(`CREATE TABLE stream_sections(id TEXT PRIMARY KEY, name TEXT, sort_order INTEGER);
    CREATE TABLE stream_layout(stream_name TEXT PRIMARY KEY, section_id TEXT, sort_order INTEGER);`);
}

function openControlWebSocket(port, pathname, headers = {}) {
  return new Promise((resolve, reject) => {
    const socket = net.createConnection({ host: '127.0.0.1', port });
    const messages = [];
    const waiters = [];
    let buffer = Buffer.alloc(0);
    let handshakeComplete = false;

    function dispatch(message) {
      messages.push(message);
      for (let index = waiters.length - 1; index >= 0; index -= 1) {
        if (waiters[index].type !== message.type) continue;
        const waiter = waiters.splice(index, 1)[0];
        clearTimeout(waiter.timer);
        waiter.resolve(message);
      }
    }

    function parseFrames() {
      while (buffer.length >= 2) {
        let payloadLength = buffer[1] & 0x7f;
        let headerLength = 2;
        if (payloadLength === 126) {
          if (buffer.length < 4) return;
          payloadLength = buffer.readUInt16BE(2);
          headerLength = 4;
        } else if (payloadLength === 127) {
          if (buffer.length < 10) return;
          payloadLength = Number(buffer.readBigUInt64BE(2));
          headerLength = 10;
        }
        if (buffer.length < headerLength + payloadLength) return;
        const opcode = buffer[0] & 0x0f;
        const payload = buffer.subarray(headerLength, headerLength + payloadLength);
        buffer = buffer.subarray(headerLength + payloadLength);
        if (opcode === 0x1) dispatch(JSON.parse(payload.toString('utf8')));
      }
    }

    socket.once('error', reject);
    socket.on('data', (chunk) => {
      buffer = Buffer.concat([buffer, chunk]);
      if (!handshakeComplete) {
        const headerEnd = buffer.indexOf('\r\n\r\n');
        if (headerEnd < 0) return;
        const responseHeaders = buffer.subarray(0, headerEnd).toString('utf8');
        if (!responseHeaders.startsWith('HTTP/1.1 101')) {
          reject(new Error(`WebSocket handshake failed: ${responseHeaders.split('\r\n')[0]}`));
          socket.destroy();
          return;
        }
        buffer = buffer.subarray(headerEnd + 4);
        handshakeComplete = true;
        socket.removeListener('error', reject);
        socket.on('error', () => {});
        resolve({
          socket,
          close: () => socket.destroy(),
          waitForMessage(type, timeoutMs = 3000) {
            const existing = messages.find((message) => message.type === type);
            if (existing) return Promise.resolve(existing);
            return new Promise((resolveMessage, rejectMessage) => {
              const waiter = {
                type,
                resolve: resolveMessage,
                timer: setTimeout(() => {
                  const index = waiters.indexOf(waiter);
                  if (index >= 0) waiters.splice(index, 1);
                  rejectMessage(new Error(`Timed out waiting for WebSocket message "${type}"`));
                }, timeoutMs),
              };
              waiters.push(waiter);
            });
          },
        });
      }
      parseFrames();
    });
    socket.once('connect', () => {
      const key = require('node:crypto').randomBytes(16).toString('base64');
      socket.write([
        `GET ${pathname} HTTP/1.1`,
        `Host: 127.0.0.1:${port}`,
        'Connection: Upgrade',
        'Upgrade: websocket',
        'Sec-WebSocket-Version: 13',
        `Sec-WebSocket-Key: ${key}`,
        ...Object.entries(headers).map(([name, value]) => `${name}: ${value}`),
        '',
        '',
      ].join('\r\n'));
    });
  });
}

async function requestJson(port, pathname, options) {
  const response = await request(port, pathname, options);
  const value = JSON.parse(response.body);
  if (response.statusCode < 200 || response.statusCode >= 300) {
    const err = new Error(value.error || `HTTP ${response.statusCode}`);
    err.statusCode = response.statusCode;
    throw err;
  }
  return value;
}

async function waitFor(callback, timeoutMs = 5000) {
  const deadline = Date.now() + timeoutMs;
  let lastError;
  while (Date.now() < deadline) {
    try {
      const value = await callback();
      if (value) return value;
    } catch (err) {
      lastError = err;
    }
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  throw lastError || new Error('Timed out waiting for condition.');
}

function reserveTcpPort() {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const port = server.address().port;
      server.close(() => resolve(port));
    });
  });
}

async function reserveUdpPort() {
  const socket = dgram.createSocket('udp4');
  await bindUdp(socket, 0);
  const port = socket.address().port;
  socket.close();
  return port;
}

function bindUdp(socket, port) {
  return new Promise((resolve, reject) => {
    socket.once('error', reject);
    socket.bind(port, '127.0.0.1', () => {
      socket.removeListener('error', reject);
      resolve();
    });
  });
}

function sendUdpFloat(port) {
  return new Promise((resolve, reject) => {
    const socket = dgram.createSocket('udp4');
    const packet = Buffer.alloc(4);
    packet.writeFloatLE(0.25, 0);
    socket.send(packet, port, '127.0.0.1', (err) => {
      socket.close();
      if (err) reject(err);
      else setTimeout(resolve, 30);
    });
  });
}
