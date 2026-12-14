import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { readFileSync } from 'node:fs';
import { gzipSync } from 'node:zlib';

const script = name => readFileSync(new URL('../static/js/' + name, import.meta.url), 'utf8');
test('ready sticker uses MIME and keeps its emoji label', () => {
  const ctx = { telT: () => 'Sticker', telSafeText: String, telAttrQ: s => s.replaceAll('"', '&quot;'), telEsc: s => s.replaceAll('<', '&lt;') };
  vm.runInNewContext(script('telstickers.js'), ctx);
  const msg = { id: 2, media: 'sticker', mediaName: '<emoji>' };
  const entry = type => ({ blob: new Blob(['bytes'], { type }), name: 'fake.webp' });
  for (const type of ['image/webp', 'video/webm', 'application/x-tgsticker']) {
    const html = ctx.telStickerReadyHTML(entry(type), msg);
    assert.match(html, /tel-sticker/);
    assert.match(html, /&lt;emoji>/);
    assert.doesNotMatch(html, /<button/);
  }
  assert.equal(ctx.telStickerReadyHTML(entry('image/svg+xml'), msg), '');
});
test('TGS decode bounds and asset restrictions', async () => {
  const ctx = { Blob, DecompressionStream, TextDecoder, self: {} };
  vm.runInNewContext(script('telstickerworker.js'), ctx);
  const anim = { w: 512, h: 512, ip: 0, op: 90, fr: 30, layers: [] };
  const encode = obj => new Blob([gzipSync(JSON.stringify(obj))]);
  assert.equal((await ctx.readTGS(encode(anim))).op, 90);
  assert.equal((await ctx.readTGS(encode({ ...anim, fr: 60, op: 240 }))).op, 240);
  for (const data of [{ w: 90000 }, { fr: 0 }, { op: 301 }, { op: 30000 }, { assets: [{ p: 'remote.png' }] }, { layers: [{ty:2}] }, { padding: 'x'.repeat(2097152) }])
    await assert.rejects(() => ctx.readTGS(encode({ ...anim, ...data })));
  await assert.rejects(() => ctx.readTGS(new Blob(['not gzip'])));
});

test('HTML, SVG and mislabeled PDFs save without opening a browser context', async () => {
  const media = script('media.js');
  const source = media.slice(media.indexOf('async function openMediaDocument'), media.indexOf('function showMediaPlayer'));
  const saved = [];
  const ctx = { window: {}, triggerDownload: (_, name) => saved.push(name) };
  vm.runInNewContext(source, ctx);
  for (const type of ['text/html','image/svg+xml','application/pdf']) {
    await ctx.openMediaDocument({blob:new Blob(['<example>'], {type})}, type);
  }
  ctx.window.Android = {openMedia: () => false};
  ctx.blobToBase64 = () => '';
  await ctx.openMediaDocument({blob:new Blob(['data'])}, 'native-fallback');
  assert.deepEqual(saved, ['text/html','image/svg+xml','application/pdf','native-fallback']);
});

test('rejects mislabeled sticker bytes and oversized PNG dimensions', async () => {
  const ctx = {};
  vm.runInNewContext(script('telstickers.js'), ctx);
  const bytes = Buffer.alloc(40);
  bytes.write('\x89PNG\r\n\x1a\n', 'latin1');
  bytes.write('IHDR', 12);
  bytes.writeUInt32BE(32768, 16);
  bytes.writeUInt32BE(512, 20);
  assert.equal(await ctx.telStickerMediaValid(new Blob([bytes], {type:'image/png'})), false);
  for (const type of ['video/webm','image/webp','image/png'])
    assert.equal(await ctx.telStickerMediaValid(new Blob(['<svg>'], {type})), false);
});

test('legacy sticker accepts its freshly resolved media ID and rejects replacements', async () => {
  const tel = script('tel.js');
  const fn = name => {
    const start = tel.indexOf('function ' + name + '(');
    return tel.slice(start, tel.indexOf('\n}', start) + 2);
  };
  const ctx = { telPageAccount:'a', telPeerKey: () => 'user:4', telCanGetAttachment: () => true,
    telPost: () => ({headers:{}}), Blob, URL, telFetch: async () => new Response('abc', {headers:{
      'Content-Length':'3', 'X-Attachment-Mime':'image/webp', 'X-Attachment-Media-Id':'9007199254740993'}}) };
  vm.runInNewContext(script('telstickers.js'),ctx);
  vm.runInNewContext(fn('telAttachmentMatches')+'\nasync '+fn('telReadCachedAttachment'),ctx);
  const entry = { account:'a', peer:'user:4', media:'sticker', filename:'🙂', size:3 };
  await ctx.telReadCachedAttachment(entry, {msgId:4}, new AbortController().signal);
  try {
    const msg = {media:'sticker',mediaSize:3,mediaName:'🙂'};
    assert.equal(ctx.telAttachmentMatches(entry,{},msg),true);
    assert.equal(ctx.telAttachmentMatches(entry,{},{...msg,mediaId:'9007199254740993'}),true);
    assert.equal(ctx.telAttachmentMatches(entry,{},{...msg,mediaId:'9007199254740992'}),false);
    assert.equal(ctx.telAttachmentMatches(entry,{},{...msg,editDate:100}),false);
  } finally { URL.revokeObjectURL(entry.url); }
});

test('generic cached sticker recovers its format from local bytes', async () => {
  const ctx = {};
  vm.runInNewContext(script('telstickers.js'), ctx);
  const bytes = gzipSync('{"layers":[]}');
  const opaque = new Blob([bytes], {type:'application/octet-stream'});
  const sticker = await ctx.telStickerBlob(opaque);
  assert.equal(sticker.type, 'application/x-tgsticker');
  assert.deepEqual(Buffer.from(await sticker.arrayBuffer()), bytes);
  const unknown = new Blob(['<html>']);
  assert.equal(await ctx.telStickerBlob(unknown), unknown);
});
