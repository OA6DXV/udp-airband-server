'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

async function run() {
  const elements = new Map();
  function element(id) {
    if (!elements.has(id)) elements.set(id, {
      children: [], dataset: {}, addEventListener() {}, setAttribute() {}, close() {}, querySelectorAll: () => [],
    });
    return elements.get(id);
  }

  const timers = new Map();
  const requests = [];
  const context = vm.createContext({
    AbortSignal,
    document: { documentElement: {}, getElementById: element, addEventListener() {}, querySelectorAll: () => [] },
    window: { addEventListener() {} },
    localStorage: { getItem: () => 'en' },
    setTimeout(fn, delay) { timers.set(fn, delay); return fn; },
    clearTimeout(fn) { timers.delete(fn); },
    fetch(url) {
      if (url === '/api/auth/status') return Promise.resolve({ ok: true, json: async () => ({ authenticated: true }) });
      return new Promise(resolve => requests.push({ url, resolve }));
    },
  });
  const flush = () => new Promise(resolve => setImmediate(resolve));
  const respond = async (url, data, status = 200) => {
    const req = requests.shift();
    assert.equal(req.url, url);
    req.resolve({ ok: status < 400, status, json: async () => data });
    await flush();
  };
  const state = (id) => respond('/api/state', { serverInstanceId: id, runtimeMode: 'systemd', streams: [] });
  const restart = () => context.requestRestart({ preventDefault() {} });
  const message = () => element('restartMessage').dataset.i18n;
  const timer = delay => {
    const [fn] = [...timers].find(([, ms]) => ms === delay);
    timers.delete(fn);
    fn();
  };
  const source = fs.readFileSync(path.join(__dirname, '../admin/admin.js'), 'utf8');
  vm.runInContext(source + '\nfunction renderChart() {}\nfunction renderStreamsFrom() {}', context);
  await flush();
  await state('original');
  context.loadState(false);
  restart();
  await state('original'); // Poll already in flight when the button was pressed.
  await respond('/api/restart', { serverInstanceId: 'original' }, 202);
  timer(1000);
  await state('original');
  assert.equal(message(), 'restartRequested');
  assert.equal(element('restartServer').disabled, true);
  timer(1000);
  await respond('/api/state', {}, 503);
  timer(15000);
  assert.equal(message(), 'restartDelayed');
  timer(1000);
  await state('new');
  assert.equal(message(), 'restartComplete');
  assert.equal(element('restartServer').disabled, false);
  timer(15000);
  await state('new');
  assert.equal(message(), 'restartComplete');

  restart();
  await respond('/api/restart', {}, 502);
  timer(15000);
  timer(1000);
  await state('new');
  assert.equal(message(), 'restartUnconfirmed');
  assert.equal(element('restartServer').disabled, false);
  console.log('admin restart UI test passed');
}

run().catch(err => { console.error(err); process.exitCode = 1; });
