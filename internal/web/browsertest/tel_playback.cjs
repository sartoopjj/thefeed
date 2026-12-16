const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');

module.exports = async function exercisePlayback(page, mobile) {
  const box = page.locator('#mediaLightbox');
  const actions = (id, name) => page.locator('#tel-attachment-' + id).getByRole('button', { name, exact: true });
  const session = mobile && await page.context().newCDPSession(page);
  async function swipe(x, y) {
    for (const [type, dy] of [['touchStart', 0], ['touchMove', 80], ['touchEnd', 80]]) {
      await session.send('Input.dispatchTouchEvent', {
        type, touchPoints: type === 'touchEnd' ? [] : [{ x, y: y + dy }],
      });
    }
  }

  await actions(1, 'Open').click();
  const img = box.locator('img');
  const rect = await img.boundingBox();
  const x = rect.x + rect.width / 2, y = rect.y + rect.height / 2;
  if (mobile) {
    await page.touchscreen.tap(x, y);
    await page.touchscreen.tap(x, y);
    assert.match(await img.evaluate(el => el.style.transform), /scale\(2\)/);
    await swipe(x, y);
    assert.equal(await box.count(), 1);
    await page.touchscreen.tap(x, y);
    await page.touchscreen.tap(x, y);
    await session.send('Input.dispatchTouchEvent', {type: 'touchStart', touchPoints: [{x: x-20, y}, {x: x+20, y}]});
    await session.send('Input.dispatchTouchEvent', {type: 'touchMove', touchPoints: [{x: x-40, y}, {x: x+40, y}]});
    await session.send('Input.dispatchTouchEvent', {type: 'touchEnd', touchPoints: []});
    assert.match(await img.evaluate(el => el.style.transform), /scale\(2\)/);
    await page.touchscreen.tap(x, y);
    await page.touchscreen.tap(x, y);
    await swipe(x, y);
  } else {
    await img.dblclick();
    assert.match(await img.evaluate(el => el.style.transform), /scale\(2\)/);
    await page.keyboard.press('Escape');
  }
  await box.waitFor({ state: 'detached' });

  const clip = await fs.readFile(path.join(__dirname, 'playback.webm'));
  const media = {61: 'video', 62: 'gif', 63: 'videonote', 64: 'voice', 65: 'file', 66: 'file', 67: 'gif', 68: 'sticker'};
  const route = async r => {
    const {msgId, statusOnly, cachedOnly} = r.request().postDataJSON();
    if (!media[msgId]) return r.fallback();
    if (statusOnly) return r.fulfill({ json: { state: 'ready', received: 0, total: 0 } });
    assert.ok(cachedOnly);
    const mime = msgId === 64 ? 'audio/wav' : msgId === 65 ? 'text/html' : [66, 67].includes(msgId) ? 'image/gif' : 'video/webm';
    let body = clip;
    if ([66, 67].includes(msgId)) body = Buffer.from('R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==', 'base64');
    if (msgId === 64) {
      body = Buffer.alloc(8044, 128);
      Buffer.from('52494646641f000057415645666d74201000000001000100401f0000401f00000100080064617461401f0000', 'hex').copy(body);
    }
    await r.fulfill({body, headers: {'Content-Length': String(body.length), 'X-Attachment-Mime': mime}});
  };
  await page.route('**/api/tel/attachment', route);
  try {
    await page.evaluate(media => {
      const thread = telThread(telPeerKey(telState.peer));
      for (const [key, kind] of Object.entries(media)) {
        const id = Number(key);
        thread.msgs.push({ id, media: kind, mediaWidth: id === 67 ? 1 : 9, mediaHeight: id === 67 ? 1 : 16,
          text: [62, 63, 65, 67].includes(id) ? 'Caption' : '' });
      }
      telRender();
    }, media);
    await page.waitForFunction(() => document.querySelector('#tel-attachment-66 img')?.naturalWidth === 1);
    await page.locator('#tel-attachment-68 tel-sticker').waitFor({state:'attached'});
    for (const id of [61, 62, 63, 67, 68]) {
      const {downloaded, downloading, textInset} = await page.locator('#tel-attachment-' + id).evaluate((card, id) => {
        const bubble = card.closest('.tel-msg');
        const layout = () => {
          const box = bubble.querySelector('.tel-attachment').firstElementChild;
          return [box.offsetWidth, box.offsetHeight, bubble.querySelector('.tel-caption')?.offsetWidth ?? box.offsetWidth];
        };
        const downloaded = layout();
        const entry = telAttachments.get(id);
        entry.phase = 'loading';
        telPaintAttachment(entry);
        const downloading = layout();
        const placeholder = bubble.querySelector('.tel-video-placeholder');
        const bounds = placeholder?.getBoundingClientRect();
        const progress = placeholder?.querySelector('.media-progress-text').getBoundingClientRect();
        const textInset = bounds && Math.min(progress.left - bounds.left, bounds.right - progress.right);
        entry.phase = 'ready';
        telPaintAttachment(entry);
        return {downloaded, downloading, textInset};
      }, id);
      assert.equal(downloaded[0], downloaded[2], 'preview and caption match for attachment ' + id);
      assert.deepEqual(downloading, downloaded, `attachment ${id} changes from ${downloading} to ${downloaded}`);
      if (textInset !== undefined) assert.ok(textInset >= 10, 'progress text stays inside the preview');
    }
    await page.locator('.tel-msg[data-mid="65"] .tel-msg-more').click();
    await page.locator('#telSheet').getByRole('button', {name:'Save',exact:true}).waitFor();
    await page.locator('#telSheet').getByRole('button', {name:'Cancel',exact:true}).click();
    assert.equal(await actions(65, 'Open').count(), 0);
    const video = page.locator('#tel-attachment-61 video');
    assert.ok(await video.evaluate(el => {
      const bubble = el.closest('.tel-msg'), rect = bubble.getBoundingClientRect();
      const bounds = el.getBoundingClientRect();
      return getComputedStyle(el).objectFit === 'contain' && Math.abs(rect.width / rect.height - 9/16) < 0.01 && Math.abs(bounds.width - rect.width) < 1 && Math.abs(bounds.height - rect.height) < 1 &&
        getComputedStyle(bubble).backgroundColor === 'rgba(0, 0, 0, 0)';
    }), 'video is flush with all four edges');
    for (const id of [62,65]) assert.equal(await page.locator('.tel-msg[data-mid="' + id + '"] .tel-caption .tel-msg-text').textContent(), 'Caption');
    assert.ok(await video.evaluate(el => !el.controls && el.paused));
    if (mobile) await actions(61, 'Play').tap();
    else await actions(61, 'Play').click();
    const expanded = box.locator('video');
    await page.waitForFunction(() => document.querySelector('#mediaLightbox video')?.currentTime > 0.1);
    assert.ok(await video.evaluate(el => el.paused));
    if (mobile) await swipe(10, 160);
    else await box.getByRole('button', {name: 'Close'}).click();
    await box.waitFor({state: 'detached'});
    assert.ok(await video.evaluate(el => el.currentTime > 0));
    assert.ok(await page.locator('#tel-attachment-62 video').evaluate(el => el.loop && el.muted && el.autoplay && el.playsInline));
    const note = page.locator('#tel-attachment-63 video');
    assert.ok(await note.evaluate(el => {
      const rect = el.getBoundingClientRect();
      const style = getComputedStyle(el);
      const wrapper = getComputedStyle(el.parentElement);
      return rect.width > 0 && Math.abs(rect.width - rect.height) < 1 &&
        wrapper.borderRadius === '50%' && style.objectFit === 'cover' && !el.controls && el.playsInline;
    }), 'video note plays in a circle');
    await page.evaluate(() => {
      const list = document.getElementById('telMsgs');
      const card = document.getElementById('tel-attachment-61');
      card.closest('.tel-msg').parentNode.append(card.closest('.tel-msg'));
      list.scrollTop = list.scrollHeight;
      const entry = telAttachments.get(61);
      entry.phase = 'loading';
      telPaintAttachment(entry);
      window.placeholderHeight = document.querySelector('#tel-attachment-61 .tel-video-preview').offsetHeight;
      entry.phase = 'ready';
      telPaintAttachment(entry);
    });
    await page.waitForFunction(() => document.querySelector('#tel-attachment-61 video')?.readyState >= 1);
    assert.ok(await page.locator('#telMsgs').evaluate(el =>
      el.scrollHeight - el.scrollTop - el.clientHeight < 2));
    assert.equal(await video.evaluate(el => el.parentElement.offsetHeight), await page.evaluate(() => window.placeholderHeight));
    await actions(64, 'Play').click();
    await page.waitForFunction(() => document.querySelector('#mediaLightbox audio')?.currentTime > 0);
    await box.getByRole('button', {name: 'Playback speed'}).click();
    assert.equal(await box.locator('audio').evaluate(el => el.playbackRate), 1.25);
  } finally {
    await page.evaluate(() => {
      const thread = telThread(telPeerKey(telState.peer));
      thread.msgs = thread.msgs.filter(m => m.id < 61 || m.id > 68);
      telRender();
    });
    await page.unroute('**/api/tel/attachment', route);
    if (session) await session.detach();
  }
  assert.equal(await box.count(), 0);
};
