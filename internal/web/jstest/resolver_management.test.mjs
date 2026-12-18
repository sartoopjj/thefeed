import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { readFileSync } from 'node:fs';

function setup() {
  const elements = {};
  const requests = [];
  const noop = () => {};
  const document = {
    addEventListener: noop,
    getElementById: id => elements[id] ||= { style: {}, dataset: {}, classList: { add: noop } },
    querySelectorAll: () => []
  };
  const ctx = vm.createContext({
    document, window: { addEventListener: noop }, Blob, URL, requests,
    showToast: noop, t: key => key, loadResolverLists: noop, loadProfiles: noop,
    fetch: async (url, opts) => {
      requests.push([url, JSON.parse(opts.body)]);
      return { ok: true, json: async () => ({ added: 1 }) };
    }
  });
  for (const file of ['bank', 'scanner']) {
    vm.runInContext(readFileSync(new URL('../static/js/' + file + '.js', import.meta.url), 'utf8'), ctx);
  }
  Object.assign(ctx, { refreshResolversBadge: noop, renderResolverSidebar: noop, updateScanIndicators: noop });
  return ctx;
}

test('manual and TXT addresses deduplicate and post to the intended destination', async () => {
  const c = setup();
  const addresses = c.parseResolverText('\ufeff192.0.2.1, 192.0.2.1;\r\n192.0.2.2:53');
  const resolvers = ['192.0.2.1', '192.0.2.2:53'];
  await c.submitResolvers(null, addresses);
  await c.submitResolvers('Office', addresses);
  assert.deepEqual(c.requests, [
    ['/api/resolvers/bank', { resolvers }],
    ['/api/resolvers/lists/add', { name: 'Office', resolvers }]
  ]);
});

test('select all and clear apply to search matches only', () => {
  const c = setup();
  c.renderBankRows = () => {};
  c.bankRows = [{ addr: '192.0.2.1' }, { addr: '192.0.2.2' }];
  const search = c.document.getElementById('bankSearch');
  search.value = '.1';
  c.selectBankMatches(true);
  search.value = '.2.2';
  c.selectBankMatches(true);
  c.selectBankMatches(false);
  assert.deepEqual([...c.bankSelection], ['192.0.2.1']);
});

test('scan cancellation does nothing and both destinations are explicit', async () => {
  const c = setup();
  c.document.getElementById('scanProfile').value = 'test';
  c.getSelectedScanIPs = () => ['192.0.2.1'];
  for (const name of [null, '', 'Office']) {
    c.chooseResolverDestination = async () => name;
    await c.applyScanResults();
  }
  const base = { resolvers: ['192.0.2.1'], mode: 'append', profileId: 'test' };
  assert.deepEqual(c.requests, [
    ['/api/scanner/apply', { ...base, destination: 'bank' }],
    ['/api/scanner/apply', { ...base, destination: 'list', listName: 'Office' }]
  ]);
});

test('paused scans expose actions without enabling new scans or posting', () => {
  const c = setup();
  c.renderScanProgress({ state: 'paused', scanned: 1, total: 2, results: [] });
  assert.equal(c.document.getElementById('scannerApplySection').style.display, '');
  assert.equal(c.document.getElementById('scanNewBtn').hidden, true);
  assert.equal(c.requests.length, 0);
});

test('all TXT sources use shared native/web download with one address per line', async () => {
  const c = setup();
  for (const source of ['discovery', 'bank', 'list', 'active']) {
    let saved;
    c.triggerDownload = async (blob, name) => {
      saved = [await blob.text(), blob.type, name];
      return true;
    };
    await c.exportResolvers(['192.0.2.1', '192.0.2.2'], source);
    assert.deepEqual(saved.slice(0, 2), ['192.0.2.1\n192.0.2.2\n', 'text/plain']);
    assert.ok(saved[2].startsWith('resolvers-' + source + '_'));
    assert.match(saved[2], /_\d{4}-\d{2}-\d{2}_\d{2}-\d{2}-\d{2}_2\.txt$/);
  }
});

test('warning starts above 300', () => {
  const c = setup();
  c.esc = x => x;
  assert.equal(c.resolverSizeWarning(300), '');
  assert.match(c.resolverSizeWarning(301), /resolver_large/);
});

test('choice dialog dismisses on Escape, backdrop, cancel and navigation and cleans up listeners', async () => {
  const source = readFileSync(new URL('../static/js/core.js', import.meta.url), 'utf8');
  for (const action of ['keydown', 'backdrop', 'cancel', 'popstate']) {
    const listeners = new Map();
    const events = {
      addEventListener: (key, fn) => listeners.set(key, fn),
      removeEventListener: (key, fn) => { if (listeners.get(key) === fn) listeners.delete(key); }
    };
    const cancel = {};
    const dialog = {
      style: {}, closest: () => null, querySelector: () => cancel,
      showModal() { this.open = true; }, close() { this.open = false; },
      remove() { this.removed = true; }
    };
    const c = vm.createContext({
      window: events, document: { ...events, body: { appendChild() {} }, createElement: () => dialog },
      t: x => x, esc: x => x
    });
    vm.runInContext(source.slice(source.indexOf('function showChoiceDialog'), source.indexOf('// showInputDialog')), c);
    const result = c.showChoiceDialog({ items: [] });
    assert.equal(dialog.open, true);
    if (action === 'backdrop') dialog.onclick({ target: dialog });
    else if (action === 'cancel') cancel.onclick();
    else listeners.get(action)({ key: 'Escape', preventDefault() {}, stopPropagation() {} });
    assert.equal(await result, null);
    assert.equal(dialog.removed, true);
    assert.equal(listeners.size, 0);
  }
});

test('reopening a named list keeps its panel without pushing mobile history', () => {
  const c = setup();
  const tabs = [];
  let pushed = 0;
  Object.assign(c, {
    rlState: { lists: [{ name: 'Work' }] }, resolverViewedList: 'Work',
    resolverUpdateTitle() {}, resolverRenderListBoard() {},
    resolverEnterPane() { pushed++; }, switchResolverTab(tab) { tabs.push(tab); }
  });
  c.resolverShowView('list', false);
  assert.equal(c.resolverViewedList, 'Work');
  assert.equal(c.document.getElementById('resolverPanelList').style.display, '');
  assert.equal(pushed, 0);
  c.rlState.lists = [];
  c.resolverShowView('list', false);
  assert.deepEqual(tabs, ['active']);
  assert.equal(c.resolverViewedList, '');
});

test('scanner TXT accepts exported addresses and deduplicates default ports', () => {
  const c = setup();
  const parse = text => Array.from(c.scanFileTargets(text));
  assert.deepEqual(parse('\ufeff192.0.2.1:53\r\n192.0.2.1, 192.0.2.8/30 # note\n[2001:db8::53]:53\nresolver.invalid:53'),
    ['192.0.2.1', '192.0.2.8/30', '2001:db8::53', 'resolver.invalid']);
  for (const bad of ['192.0.2.300', '192.0.2.1/8', '<svg>', '192.0.2.1:9999', '::/0']) {
    assert.deepEqual(parse('192.0.2.1\n' + bad), []);
  }
});

test('bank export prefers explicit selection across filters, then visible matches', async () => {
  const c = setup();
  c.resolverView = 'bank';
  c.bankRows = ['192.0.2.1', '192.0.2.2', '192.0.2.3'].map(addr => ({addr}));
  const search = c.document.getElementById('bankSearch');
  const files = [];
  c.triggerDownload = async blob => { files.push(await blob.text()); return true; };
  search.value = '.3';
  c.bankSelection.add('192.0.2.1');
  await c.exportResolverView();
  c.bankSelection.clear();
  await c.exportResolverView();
  search.value = 'missing';
  await c.exportResolverView();
  search.value = '';
  await c.exportResolverView();
  assert.deepEqual(files, ['192.0.2.1\n', '192.0.2.3\n', '192.0.2.1\n192.0.2.2\n192.0.2.3\n']);
});

test('late scanner status cannot replace a newer completed scan', async () => {
  const c = setup();
  const states = [];
  let release;
  c.fetch = async () => ({ok:true, json: () => new Promise(resolve => { release = resolve; })});
  c.renderScanProgress = p => states.push(p.state);
  c.startScanPolling = () => states.push('polling');
  const late = c.pollScannerOnce();
  await Promise.resolve();
  c.fetch = async () => ({ok:true, json: async () => ({state:'done'})});
  await c.pollScannerOnce();
  release({state:'running'});
  await late;
  assert.deepEqual(states,['done']);
});
