// Every cache the backend reports has to be presentable.
//
// The storage screen looks each cache up in three tables: a translation key, an
// icon and a colour. A cache id missing from them is not a blank space — the
// label falls back to the server's English string (so a Persian user reads
// English), the tile shows an empty coloured square, and the bar turns grey.
// "telegram" was added to the backend and to none of the three.
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';

const here = dirname(fileURLToPath(import.meta.url));
const js = readFileSync(join(here, '..', 'static', 'js', 'settings.js'), 'utf8');
const go = readFileSync(join(here, '..', 'cache.go'), 'utf8');
const i18n = readFileSync(join(here, '..', 'static', 'js', 'i18n.js'), 'utf8');

let pass = 0, fail = 0;
const ok = (name, cond) => { if (cond) pass++; else { fail++; console.error('FAIL ' + name); } };

const ids = [...go.matchAll(/cacheEntry\{ID:\s*"([^"]+)"/g)].map(m => m[1]);
ok('the backend reports at least one cache', ids.length > 0);

const table = name => {
  const body = js.match(new RegExp(`var ${name} = \\{([\\s\\S]*?)\\n\\};`))[1];
  return Object.fromEntries([...body.matchAll(/'([a-z-]+)':\s*('[^']*'|"[^"]*"|[^,\n]+)/g)]
    .map(m => [m[1], m[2]]));
};
const labels = table('_storageLabelMap');
const icons = table('_storageIconMap');
const colours = table('_storageColorMap');

for (const id of ids) {
  ok(`"${id}" has a translated label`, !!labels[id]);
  ok(`"${id}" has an icon`, !!icons[id] && icons[id].includes('<svg'));
  ok(`"${id}" has a colour`, !!colours[id]);
  // The label must be a real i18n key, in both languages, or it renders as
  // the key itself.
  if (labels[id]) {
    const key = labels[id].replace(/['"]/g, '');
    const uses = (i18n.match(new RegExp('\\b' + key + ':', 'g')) || []).length;
    ok(`"${id}" label key ${key} is defined in both languages`, uses === 2);
  }
}

const budgetField = { value: '' };
const rows = { textContent: '' };
const total = { textContent: '' };
const requests = [];
const toasts = [];
let responseOK = true;
const settings = new Function('document', 'fetch', 'showToast', 't', 'fmtBytes',
  js.slice(js.indexOf('function loadCacheStats('), js.indexOf('function toggleResolverBankInfo(')) +
    'return {loadCacheStats, clearOneCache, saveCacheBudget};')(
  { getElementById: id => ({storageBudgetInput: budgetField, storageCacheList: rows, storageTotalEl: total})[id] },
  async (path, opts) => {
    requests.push({path, body: opts && JSON.parse(opts.body)});
    return {ok: responseOK, json: async () => ({budgetMB: 334, caches: []})};
  }, key => toasts.push(key), key => key, value => String(value));

for (const [digits, expected] of [[' ۳۳۴ ', 334], ['٣٣٥', 335], ['336', 336]]) {
  budgetField.value = digits;
  const before = requests.length;
  await settings.saveCacheBudget();
  ok('accept whole-number budget ' + digits, requests[before]?.body?.mb === expected);
}
const before = requests.length;
budgetField.value = '334.5';
await settings.saveCacheBudget();
ok('reject fractional budget without sending it', requests.length === before && toasts.at(-1) === 'storage_budget_invalid');

responseOK = false;
await settings.loadCacheStats();
ok('show stats failure in the storage panel', rows.textContent === 'storage_stats_failed' && total.textContent === '—');
await settings.clearOneCache('telegram');
ok('show clear failure', toasts.at(-1) === 'storage_clear_failed');
budgetField.value = '۳۳۴';
await settings.saveCacheBudget();
ok('show save failure', toasts.at(-1) === 'storage_budget_save_failed');

console.log(`${pass} passed, ${fail} failed  (${ids.length} caches: ${ids.join(', ')})`);
process.exit(fail ? 1 : 0);
