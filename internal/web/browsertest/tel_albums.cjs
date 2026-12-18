const assert = require('node:assert/strict');
const fs = require('node:fs/promises');

module.exports = async function exerciseAlbums(page, jpeg, mobile) {
  const albumIDs = [81, 82, 83, 84, 85, 86, 87, 88, 89];
  const legacyStarts = [];
  const tileDownloads = [];
  const preferences = '**/api/tel/photo-quality';
  const originalPreference = await page.evaluate(() => telPhotoPreference);
  const choices = [];
  const saveChoice = async r => {
    const body = r.request().postDataJSON();
    choices.push([body.msgId, body.mediaId, body.photoQuality, body.slideId]);
    return r.fulfill({json:{ok:true}});
  };
  const started = [];
  const slideIDs = ['9007199254740992', '9007199254740993'];
  const firstSlide = Buffer.from(jpeg);
  firstSlide[firstSlide.length - 1] = 1; // Distinguish the two padded JPEG fixtures.
  const larger = Buffer.concat([jpeg, Buffer.alloc(12500-jpeg.length)]);
  async function checkSave(message, expected) {
    await message.locator('.tel-msg-more').click();
    const save = page.locator('#telSheet').getByRole('button', {name:'Save',exact:true});
    if (!mobile) {
      const [file] = await Promise.all([page.waitForEvent('download'), save.click()]);
      assert.match(file.suggestedFilename(), /\.jpg$/i);
      assert.deepEqual(await fs.readFile(await file.path()), expected);
      return file.suggestedFilename();
    }
    await page.evaluate(() => {
      const bridge = window.Android || window.IOS;
      const original = bridge.saveMedia;
      bridge.saveMedia = (bytes, mime, name) => {
        bridge.saveMedia = original;
        window.albumSave = {bytes, mime, name};
        return true;
      };
    });
    await save.click();
    await page.waitForFunction(() => window.albumSave);
    const result = await page.evaluate(() => {
      const saved = window.albumSave;
      delete window.albumSave;
      return saved;
    });
    assert.equal(result.mime, 'image/jpeg');
    assert.match(result.name, /\.jpg$/i);
    assert.deepEqual(Buffer.from(result.bytes, 'base64'), expected);
    return result.name;
  }
  const match = '**/api/tel/attachment';
  const route = async r => {
    const body = r.request().postDataJSON();
    if (body.msgId === 87) return r.fulfill({ json:{state:'loading',received:4096,total:8192} });
    if (body.msgId === 85 || body.msgId === 86) {
      assert.equal(body.slideId, undefined);
      const key = body.msgId + ':' + (body.photoQuality || '');
      const bytes = body.photoQuality === 'm' ? larger : jpeg;
      if (body.background) tileDownloads.push(key);
      if (body.cachedOnly) {
        assert.ok(tileDownloads.includes(key));
        return r.fulfill({body:bytes, headers:{
          'Content-Length':String(bytes.length), 'X-Attachment-Mime':'image/jpeg',
          'X-Attachment-Name':'photo-' + (10000 + body.msgId) + '.jpg',
          'X-Attachment-Media-Id':String(10000+body.msgId),
        }});
      }
      return r.fulfill({json:{state:tileDownloads.includes(key) ? 'ready' : 'idle',total:bytes.length}});
    }
    if (body.msgId === 81 || body.msgId === 83) {
      assert.equal(body.slideId, undefined);
      if (body.background) legacyStarts.push(body.msgId);
      if (body.cachedOnly) return r.fulfill({body: jpeg, headers: {
        'X-Attachment-Mime':'image/jpeg', 'Content-Length':String(jpeg.length),
        'X-Attachment-Media-Id':String(10000 + body.msgId),
      }});
      return r.fulfill({json:{state:legacyStarts.includes(body.msgId) ? 'ready' : 'idle', total:jpeg.length}});
    }
    if (body.msgId !== 84) return r.fallback();
    assert.ok(slideIDs.includes(body.slideId));
    if (body.background) started.push(body.slideId);
    if (body.cachedOnly) {
      assert.ok(started.includes(body.slideId));
      return r.fulfill({ body: body.slideId === slideIDs[0] ? firstSlide : jpeg, headers: {
        'X-Attachment-Mime': 'image/jpeg', 'X-Attachment-Media-Id': body.slideId,
        'Content-Length': String(jpeg.length),
      } });
    }
    return r.fulfill({ json: { state: started.includes(body.slideId) ? 'ready' : 'idle', total: jpeg.length } });
  };
  await page.route(match, route);
  await page.route(preferences, saveChoice);
  try {
    await page.evaluate(({size, slideIDs}) => {
      const thread = telThread(telPeerKey(telState.peer));
      const base = {media:'photo', mediaSize:size, mediaWidth:144, mediaHeight:320, photoQualities:[]};
      const legacy = [{...base,id:81,mediaId:'10081',text:'Shared old caption',entities:[{type:'spoiler',offset:7,length:3}]},
        {...base,id:82,mediaId:'10082',albumId:'0'}, {...base,id:83,mediaId:'10083',mediaSpoiler:true}];
      thread.msgs.push(...legacy, {id:84, text:'Shared slideshow caption.\n\nBody paragraph', albumId:'0',
        slides:slideIDs.map(mediaId => ({...base,mediaId}))});
      telRender();
      assertLegacyRowsSplit();
      telMergeMessages(thread, [legacy[0], legacy[2]].map(m => ({...m,albumId:'-9007199254740993'})), true);
      telRender();

      function assertLegacyRowsSplit() {
        if (document.querySelector('.tel-album-group')) throw Error('A cached photo without metadata was guessed to be an album');
      }
    }, {size:jpeg.length, slideIDs});
    const group = page.locator('.tel-album-group');
    const cards = group.locator('.tel-msg');
    assert.equal(await cards.count(), 2);
    const [left, right] = await cards.evaluateAll(els => els.map(el => el.getBoundingClientRect().toJSON()));
    assert.equal(left.top, right.top, 'legacy photos should share a row');
    assert.ok(left.right <= right.left, 'tiles must not overlap');
    assert.equal(await group.locator('.tel-msg-meta').count(), 1);
    await page.evaluate(() => { telState.searchIn = 'thread'; telState.search = 'Shared old'; telRender(); });
    assert.equal(await cards.count(), 2, 'search for the caption should keep the entire album');
    await page.evaluate(() => { telState.searchIn = ''; telState.search = ''; telRender(); });
    assert.equal(await group.locator('.tel-album-caption').innerText(), 'Shared old caption');
    assert.equal(await group.locator('.tel-msg-text').count(), 1);
    assert.equal(await group.locator('[data-mid="82"]').count(), 0);
    await group.locator('.tel-album-caption .tel-spoiler').click();
    assert.equal(await group.locator('.tel-album-caption .tel-spoiler.shown').count(), 1);
    assert.deepEqual(legacyStarts, []);
    await group.locator('[data-mid="83"]').getByRole('button',{name:'Download',exact:true}).click();
    const covered = group.locator('[data-mid="83"] .tel-media-spoiler');
    await covered.waitFor();
    assert.equal(await group.locator('[data-mid="83"] img').count(), 0);
    await page.evaluate(() => telSpoilerWork);
    assert.ok(await covered.evaluate(el => el.style.getPropertyValue('--veil0').startsWith('rgb(')));
    assert.ok(await covered.evaluate(el => !el.outerHTML.includes('blob:') && getComputedStyle(el).filter === 'none'));
    await covered.click();
    await group.locator('[data-mid="83"] img.media-image-loaded').waitFor();
    assert.deepEqual(legacyStarts, [83]);
    assert.equal(await group.locator('[data-mid="81"] img').count(), 0);
    assert.deepEqual(await cards.evaluateAll(els => els.map(el => [el.clientWidth,el.clientHeight])),
      [[Math.round(left.width),Math.round(left.height)],[Math.round(right.width),Math.round(right.height)]]);
    const slide = page.locator('.tel-msg[data-mid="84"]');
    const next = slide.getByRole('button', {name:'Next photo'});
    const prev = slide.getByRole('button', {name:'Previous photo'});
    const card = () => slide.locator('.tel-attachment').getAttribute('data-tel-attachment');
    const arrows = () => slide.locator('.tel-slide-controls').evaluate(nav => {
      const [prev, next] = nav.querySelectorAll('button');
      const glyph = b => {
        const s = b.firstElementChild, css = getComputedStyle(s);
        return [s.textContent, css.direction, css.transform];
      };
      return {
        previousOnLeft: prev.getBoundingClientRect().left < next.getBoundingClientRect().left,
        previous: glyph(prev), next: glyph(next),
      };
    });
    assert.equal(await card(), '84:' + slideIDs[0]);
    await page.evaluate(() => {
      const m = telFindMsg(84);
      m.slides[1].text = 'Second slide';
      telState.searchIn = 'thread';
      telOnSearch('SECOND');
    });
    assert.equal(await card(), '84:' + slideIDs[1]);
    await prev.click();
    assert.equal(await card(), '84:' + slideIDs[0]);
    await page.evaluate(() => telOnSearch('no results here'));
    assert.equal(await slide.count(), 0);
    await page.evaluate(() => telOnSearch('second'));
    assert.equal(await card(), '84:' + slideIDs[1]);
    await page.evaluate(() => {
      delete telFindMsg(84).slides[1].text;
      telToggleSearch('thread');
    });
    assert.equal(await card(), '84:' + slideIDs[0]);
    assert.equal(await page.evaluate(() => {
      const th = {msgs:[{id:84, slides:telFindMsg(84).slides}]};
      const box = document.createElement('div');
      box.innerHTML = telReplyHTML({replyTo:84}, th);
      return box.querySelector('.tel-reply-text').textContent;
    }), 'Album');
    assert.deepEqual(await arrows(), {previousOnLeft:true,previous:['‹','ltr','none'],next:['›','ltr','none']});
    await page.evaluate(() => { lang = 'fa'; applyLang(); });
    assert.deepEqual(await arrows(), {previousOnLeft:false,previous:['›','ltr','none'],next:['‹','ltr','none']});
    await slide.getByRole('button', {name:'عکس بعدی',exact:true}).click();
    assert.equal(await card(), '84:' + slideIDs[1]);
    await slide.getByRole('button', {name:'عکس قبلی',exact:true}).click();
    assert.equal(await card(), '84:' + slideIDs[0]);
    await page.evaluate(() => { lang = 'en'; applyLang(); });
    assert.deepEqual(await arrows(), {previousOnLeft:true,previous:['‹','ltr','none'],next:['›','ltr','none']});
    assert.equal(await prev.isDisabled(), true);
    if (mobile) {
      await slide.locator('.tel-photo-box').evaluate(box => {
        const touch = x => new Touch({identifier:1, target:box, clientX:x, clientY:100});
        box.dispatchEvent(new TouchEvent('touchstart', {bubbles:true, touches:[touch(150)]}));
        box.dispatchEvent(new TouchEvent('touchend', {bubbles:true, cancelable:true, changedTouches:[touch(70)]}));
      });
    } else await next.click();
    assert.equal(await card(), '84:' + slideIDs[1]);
    assert.equal(await group.locator('.tel-album-caption .tel-spoiler.shown').count(), 1);
    assert.equal(await next.isDisabled(), true);
    assert.deepEqual(started, []);
    assert.equal(await slide.locator('.tel-caption .tel-msg-text').textContent(), 'Shared slideshow caption.\n\nBody paragraph');
    await slide.getByRole('button', {name:'Download',exact:true}).click();
    await slide.locator('img.media-image-loaded').waitFor();
    assert.deepEqual(started, [slideIDs[1]]);
    await prev.click();
    assert.equal(await slide.locator('img.media-image-loaded').count(), 0);
    await next.click();
    await slide.locator('img.media-image-loaded').waitFor();
    assert.deepEqual(started, [slideIDs[1]]);
    await prev.click();
    await slide.getByRole('button', {name:'Download',exact:true}).click();
    await slide.locator('img.media-image-loaded').waitFor();
    await checkSave(slide, firstSlide);
    await next.click();
    await slide.locator('img.media-image-loaded').waitFor();
    await checkSave(slide, jpeg);
    assert.deepEqual(started, [slideIDs[1], slideIDs[0]]);
    // The tail of one page is joined by the older photo with the caption.
    const viewport = page.viewportSize();
    await page.setViewportSize({width:320,height:680});
    await page.evaluate(() => {
      const t = telThread(telPeerKey(telState.peer));
      const base = {out:true,albumId:'9007199254740992',mediaWidth:72,mediaHeight:320,mediaSize:8192};
      telMergeMessages(t,[{...base,id:87,media:'video'}],true);
      telRender();
      if (document.querySelector('[data-mid="87"]').closest('.tel-album-group')) throw Error('singleton album');
      const photoQualities = [{id:'s',width:72,height:320,size:8192},{id:'m',width:144,height:640,size:12500}];
      telMergeMessages(t,[{...base,id:85,media:'photo',mediaId:'10085',text:'Odd group',photoQualities},
        {...base,id:86,media:'photo',mediaId:'10086',photoQualities},
        {id:88,media:'file',out:true,albumId:'9007199254740993',text:'File one',mediaName:'a.pdf'},
        {id:89,media:'file',out:true,albumId:'9007199254740993',text:'File two',mediaName:'b.pdf'}],true);
      telRender();
    });
    const mixed = page.locator('.tel-album-group:has([data-mid="85"])');
    await mixed.locator('[data-mid="86"] .tel-photo-quality').waitFor();
    await mixed.locator('[data-mid="87"] .media-file-btn-cancel').waitFor();
    assert.equal(await mixed.locator('.media-progress-bar').count(),1);
    assert.equal(await mixed.locator('.tel-album-grid > .tel-msg').count(),3);
    assert.equal(await mixed.locator('.tel-album-caption .tel-msg-text').textContent(),'Odd group');
    assert.ok(await mixed.evaluate(el => {
      const [wide,a,b] = Array.from(el.querySelectorAll('.tel-msg'),t=>t.getBoundingClientRect());
      return wide.width === el.getBoundingClientRect().width && a.top === b.top && a.top > wide.bottom &&
        Math.abs(a.width+b.width+2-wide.width)<1 && Array.from(el.querySelectorAll('.tel-attachment')).every(
          card => card.scrollWidth <= card.clientWidth+1 && card.scrollHeight <= card.clientHeight+1);
    }), 'mixed grid and controls must fit a 320px screen');
    await mixed.locator('[data-mid="86"] .tel-photo-quality').click();
    assert.equal(await page.locator('.tel-quality-choice').count(),2);
    const tile = mixed.locator('[data-mid="86"]');
    const other = mixed.locator('[data-mid="85"]');
    const download = tile.getByRole('button',{name:'Download',exact:true});
    const selectSize = async size => {
      await page.locator('.tel-quality-choice').filter({hasText:size}).click();
      await page.evaluate(() => telPhotoPreferenceWrites);
    };
    const chooseAgain = async size => {
      await tile.locator('.tel-msg-more').click();
      await page.locator('#telSheet').getByRole('button',{name:'Photo quality',exact:true}).click();
      await selectSize(size);
    };
    await selectSize('144 × 640');
    await download.waitFor();
    assert.deepEqual(tileDownloads, []);
    await download.click();
    await tile.locator('img.media-image-loaded').waitFor();
    assert.deepEqual(tileDownloads, ['86:m']);
    await chooseAgain('72 × 320');
    await download.click();
    await tile.locator('img.media-image-loaded').waitFor();
    const smallName = await checkSave(tile, jpeg);
    await chooseAgain('144 × 640');
    await tile.locator('img.media-image-loaded').waitFor();
    const largeName = await checkSave(tile, larger);
    assert.notEqual(smallName, largeName, 'saving a different quality must not overwrite the first file');
    assert.equal(await page.evaluate(() => telAttachments.get(86).blob.size),12500);
    assert.deepEqual(tileDownloads, ['86:m','86:']);
    assert.deepEqual(choices, ['m','','m'].map(q => [86,'10086',q,undefined]));
    assert.equal(await other.locator('img.media-image-loaded').count(),0);
    assert.equal(await mixed.locator('[data-mid="87"] .media-file-btn-cancel').count(),1);
    const files = page.locator('.tel-album-files');
    assert.deepEqual(await files.locator('.tel-msg-text').allTextContents(), ['File one','File two']);
    assert.equal(await files.locator('.tel-msg-more').count(),2);
    await page.evaluate(() => {
      const t = telThread(telPeerKey(telState.peer));
      telMergeMessages(t, [{...telFindMsg(86),protected:true}],false);
      telDropDeleted(t,[85]);
      telRender();
    });
    assert.equal(await page.locator('[data-mid="86"] .tel-attachment').count(),0);
    assert.equal(await page.locator('[data-mid="85"]').count(),0);
    assert.equal(await page.getByText('Odd group',{exact:true}).count(),0);
    await page.setViewportSize(viewport);
  } finally {
    await page.evaluate(({ids, preference}) => {
      const t = telThread(telPeerKey(telState.peer));
      telPhotoPreference = preference;
      if (t.photoQuality) t.photoQuality.delete(86);
      if (t.deleted) t.deleted.delete(85);
      t.msgs = t.msgs.filter(m => !ids.includes(m.id));
      telRender();
    }, {ids:albumIDs, preference:originalPreference});
    await page.unroute(preferences, saveChoice);
    await page.unroute(match, route);
  }
};
