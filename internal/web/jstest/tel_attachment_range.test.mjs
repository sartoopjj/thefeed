// The server owns the transfer queue. Browser retries only read the local cache.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const source = readFileSync(new URL('../static/js/tel.js', import.meta.url), 'utf8');
const start = source.indexOf('async function telReadCachedAttachment(');
const realm = vm.createContext({ Blob, URL, telPost: body => ({body, headers: {}}), telCanOpenDocument: () => false });
vm.runInContext(source.slice(start, source.indexOf('\n}', start) + 2), realm);

for (const [etag, range, valid] of [
  ['"same"', 'bytes 2-3/4', true],
  ['"other"', 'bytes 2-3/4', false],
  ['W/"same"', 'bytes 2-3/4', false],
  ['"same"', 'bytes 1-2/4', false],
  ['"same"', 'bytes 2-3/5', false],
]) {
  const entry = { media: 'file', prefix: { etag: '"same"', length: 2, total: 4, parts: ['ab'], mime: 'text/plain' } };
  realm.telFetch = async (_, opts) => {
    assert.equal(opts.body.cachedOnly, true);
    assert.equal(opts.headers.Range, 'bytes=2-');
    assert.equal(opts.headers['If-Range'], '"same"');
    return new Response('cd', {status: 206, headers: { ETag: etag, 'Content-Length': '2', 'Content-Range': range }});
  };
  const read = realm.telReadCachedAttachment(entry, {msgId: 1}, new AbortController().signal);
  if (valid) {
    await read;
    assert.equal(await entry.blob.text(), 'abcd');
  } else {
    await assert.rejects(read, /invalid range/);
    assert.equal(entry.blob, undefined);
  }
}

for (const body of [null, {}]) {
  for (const [data, valid] of [['cd',true],['c',false],['cde',false]]) {
    const entry = {media:'file', prefix:{etag:'"v"',length:2,total:4,parts:['ab'],mime:'text/plain'}};
    realm.telFetch = async () => ({body, status:206, ok:true, headers:new Headers({
      'Content-Length':'2', 'Content-Range':'bytes 2-3/4', ETag:'"v"'
    }), blob: async () => new Blob([data])});
    const read = realm.telReadCachedAttachment(entry, {}, new AbortController().signal);
    if (!valid) {
      await assert.rejects(read, data.length > 2 ? /^Error: invalid length$/ : /^TypeError: incomplete file$/);
      assert.equal(entry.blob,undefined);
    } else {
      await read;
      assert.equal(await entry.blob.text(),'abcd');
      URL.revokeObjectURL(entry.url);
    }
  }
}

for (const mode of ['blob', 'stream']) {
  const entry = {media:'photo'};
  const data = new Uint8Array([255,216,255,217]);
  let sent = false;
  realm.telFetch = async () => ({status:200, ok:true, headers:new Headers({
    'Content-Length':'4', 'X-Attachment-Mime':'image/jpeg'
  }), blob: async () => new Blob([data]), body: mode === 'blob' ? null : {
    getReader: () => ({read: async () => {
      assert.equal(sent,false,'waited for stream closure after all bytes arrived');
      sent = true;
      return {value:data,done:false};
    }, cancel: async () => {}})
  }});
  await realm.telReadCachedAttachment(entry, {}, new AbortController().signal);
  assert.deepEqual(new Uint8Array(await entry.blob.arrayBuffer()),data);
  URL.revokeObjectURL(entry.url);
}
