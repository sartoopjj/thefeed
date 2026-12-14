import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const src = readFileSync(new URL('../static/js/tel.js', import.meta.url), 'utf8');
const start = src.indexOf('function telQuerySizeMode(');
assert.ok(start >= 0);
const state = { info: {} };
let html, calls = [], fail = false;
const ui = new Function('telState', 'telT', 'telEsc', 'telSheet', 'icon', 'telCall', 'telCloseSheet', 'showToast',
  src.slice(start, src.indexOf('window.telQuerySizeSheet', start)) +
  'return { sheet: telQuerySizeSheet, set: telSetQuerySize };')(
    state, k => k, s => s, s => { html = s; }, () => '',
    async (url, body) => { calls.push([url,body]); return fail ? null : {ok:true,mode:body.mode}; },
    () => {}, () => {});
ui.sheet();
assert.match(html, /data-size="auto" aria-pressed="true"/);
for (const mode of ['wide','standard','compact','auto']) {
  await ui.set(mode);
  assert.deepEqual(calls.at(-1), ['/api/tel/query-size', {mode}]);
  ui.sheet();
  assert.ok(html.includes('data-size="'+mode+'" aria-pressed="true"'));
  assert.equal(html.match(/aria-pressed="true"/g).length, 1);
}
fail = true;
await ui.set('wide');
assert.equal(state.info.querySize, 'auto');
await ui.set('unknown');
assert.equal(calls.length, 5);
