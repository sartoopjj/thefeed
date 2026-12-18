// Run directly with Node. Exercise production rendering without a DOM or session.
const assert = require('node:assert/strict');
const vm = require('node:vm');
const source = require('node:fs').readFileSync(require.resolve('../static/js/tel.js'), 'utf8');
const th = {msgs: []};
const opened = [];
const ctx = vm.createContext({
  telAttachments: new Map(), telPageAccount: 'test', telState: {authorized: true, peer: 'p'},
  telPeerKey: x => x, telDialogFor: () => null, telFindMsg: id => th.msgs.find(m => m.id === id),
  telAttrQ: String, telEsc: String, telT: String, telSafeText: String, telFmtBytes: String,
  telIsFa: () => false, telPaintAttachment() {}, telCurrentPhotoQuality: () => null,
  telOpenAttachmentImage: e => opened.push(e.id), showMediaPlayer: e => opened.push(e.id),
  document: {querySelector: () => ({pause() {}})}, icon: String
});
for (const name of ['MergeMessages','NeedsAlbumMetadata','CanGetAttachment','AttachmentMatches',
  'AttachmentKey','AttachmentDOMID','AttachmentArg','AttachmentActive','FindAttachment',
  'AttachmentPreviewKind','MediaCovered','AttachmentHTML','AttachmentAction']) {
  const start = source.indexOf('function tel' + name + '(');
  assert.ok(start >= 0, name);
  vm.runInContext(source.slice(start, source.indexOf('\n}', start) + 2), ctx);
}

const album = ['photo','video','photo','gif'].map((media, i) => ({
  id: i+1, mediaId: String(i+10), albumId: '44', media, mediaSpoiler: i !== 2, editDate: 3
}));
delete album[3].mediaSpoiler;
ctx.telMergeMessages(th, album, false);
assert.ok(ctx.telNeedsAlbumMetadata(album[3]));
const html = m => ctx.telAttachmentHTML(m, 'p');
for (const m of album) {
  const entry = {...m, phase:'ready', account:'test', peer:'p', url:'blob:private',
    blob:{size:100, type:m.media === 'photo' ? 'image/jpeg' : 'video/mp4'}};
  ctx.telAttachments.set(m.id, entry);
  if (m.id === 3) {
    assert.match(html(m), /tel-photo-open/);
    continue;
  }
  assert.match(html(m), /tel-media-spoiler/);
  assert.doesNotMatch(html(m), /blob:|<img|<video|autoplay/);
  for (const action of ['open','save','share']) ctx.telAttachmentAction(m.id, action);
}
assert.deepEqual(opened, []);
for (const m of album.slice(0,2)) {
  ctx.telAttachmentAction(m.id, 'reveal');
  assert.equal(opened.length, m.id-1);
  assert.match(html(m), /blob:private/);
  assert.match(html(album[3]), /tel-media-spoiler/);
  ctx.telAttachmentAction(m.id, 'open');
}
assert.deepEqual(opened, [1,2]);
const photo = album[0];
ctx.telMergeMessages(th, [{...photo, mediaSpoiler:false, editDate:2}], true);
ctx.telMergeMessages(th, [{...photo, mediaSpoiler:false}], false);
assert.equal(photo.mediaSpoiler,true);
ctx.telMergeMessages(th, [{...photo, mediaSpoiler:false}], true);
assert.equal(photo.mediaSpoiler,false);
assert.equal(ctx.telAttachmentActive(ctx.telAttachments.get(1)),false);
assert.doesNotMatch(html({...album[1], mediaId:'replacement'}), /blob:/);
