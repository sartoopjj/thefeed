const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const http = require('node:http');
const path = require('node:path');
const { gzipSync } = require('node:zlib');
const root = path.join(__dirname, '../static');

module.exports = async function exerciseStickers(browser, mobile = false) {
  const page = await browser.newPage({serviceWorkers:'block', isMobile:mobile, hasTouch:mobile, viewport:mobile ? {width:390,height:844} : {width:1280,height:800}});
  const errors = [];
  page.on('pageerror', err => errors.push(err.message));
  let failFirstDecode = true;
  const server = http.createServer(async (req, res) => {
    if (req.url === '/') return res.end('<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><main id="telPane"></main>');
    if (!/^\/static\/(js\/\w+\.js|vendor\/rlottie\/rlottie-wasm\.(js|wasm))$/.test(req.url)) {
      res.writeHead(404); return res.end();
    }
    res.setHeader('content-type', req.url.endsWith('.wasm') ? 'application/wasm' : 'application/javascript');
    if (failFirstDecode && req.url === '/static/js/telstickerworker.js') {
      failFirstDecode = false;
      res.setHeader('Cache-Control', 'no-store');
      return res.end('self.onmessage = () => self.postMessage(null)');
    }
    res.end(await fs.readFile(path.join(root, req.url.slice(8))));
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  try {
    const origin = 'http://127.0.0.1:' + server.address().port;
    await page.context().route('**/*', route =>
      new URL(route.request().url()).origin === origin ? route.continue() : route.abort());
    await page.goto(origin);
    for (const script of ['ui', 'media', 'telstickers', 'tel']) await page.addScriptTag({ url: '/static/js/' + script + '.js' });
    // The second layer keyframe translates a red square across the canvas.
    const fixed = k => ({ a: 0, k });
    const data = { v: '5.5.2', w: 128, h: 128, ip: 0, op: 120, fr: 30, assets: [], layers: [{
      ty: 4, ind: 1, ip: 0, op: 120, st: 0, sr: 1,
      ks: { o: fixed(100), r: fixed(0), a: fixed([0,0]), s: fixed([100,100]),
        p: { a: 1, k: [{ t: 0, s: [20,64], h: 1 }, { t: 15, s: [100,64], h: 1 }] } },
      shapes: [{ ty: 'rc', p: fixed([0,0]), s: fixed([16,16]), r: fixed(0), d: 1 },
        { ty: 'fl', c: fixed([1,0,0,1]), o: fixed(100), r: 1 }]
    }] };
    await page.evaluate(async ({compressed, video}) => {
      const peer = {kind:'user', id:'42'};
      Object.assign(telState, {open:true, authorized:true, peer});
      Object.assign(window, { icon: String, hydrateIcons() {},
        t: String, telSafeText: String, telT: String, telAttrQ: String, telEsc: String });
      const thread = telThread(telPeerKey(peer));
      window.telRenderPane = () => thread.msgs.map(m => telAttachmentHTML(m, peer)).join('');
      function attach(id, blob) {
        const m = {id, media:'sticker', mediaName:'🙂', mediaSize:blob.size};
        thread.msgs.push(m);
        const entry = { id, blob, size:blob.size, filename:m.mediaName, media:m.media,
          account:telPageAccount, peer:telPeerKey(peer), phase:'ready', resolvedMediaId:String(9000 + id) };
        telAttachments.set(id, entry);
        document.querySelector('main').insertAdjacentHTML('beforeend', telAttachmentHTML(m, peer));
      }
      const c = document.createElement('canvas');
      c.width = c.height = 32;
      c.getContext('2d').fillRect(0, 0, 32, 32);
      attach(1, await new Promise(resolve => c.toBlob(resolve, 'image/webp')));
      attach(2, new Blob([Uint8Array.from(compressed)], {type:'application/x-tgsticker'}));
      attach(3, new Blob([Uint8Array.from(video)], {type:'video/webm'}));
    }, { compressed: [...gzipSync(JSON.stringify(data))],
      video: [...await fs.readFile(path.join(__dirname, 'fixtures/sticker.webm'))] });
    const img = page.locator('tel-sticker[data-id="2"] img');
    const fallback = page.locator('#tel-attachment-2').getByRole('button', {name:'tel_sticker_retry'});
    await fallback.waitFor({timeout:8000});
    assert.equal(await fallback.textContent(), '🙂');
    await fallback.click();
    await img.waitFor({timeout:8000});
    assert.ok(await img.evaluate(async el => {
      await el.decode();
      const c = document.createElement('canvas');
      c.width = el.naturalWidth; c.height = el.naturalHeight;
      const ctx = c.getContext('2d');
      ctx.drawImage(el, 0, 0);
      const alpha = x => ctx.getImageData(x, 64, 1, 1).data[3];
      return alpha(20) === 255 && !alpha(100) && alpha(128 * 10 + 100) === 255;
    }));
    await page.waitForFunction(() => document.querySelector('tel-sticker[data-id="1"] img')?.naturalWidth === 32 &&
      document.querySelector('tel-sticker video')?.readyState >= 2);
    assert.equal(await page.locator('#tel-attachment-2 button').count(), 0);
    const activate = locator => mobile ? locator.tap() : locator.click();
    await activate(page.locator('#tel-attachment-1 button img'));
    assert.deepEqual(errors, []);
    await page.waitForFunction(() => document.querySelector('#mediaLightbox img')?.naturalWidth === 32, null, {timeout: 5000});
    await activate(page.locator('#mediaLightbox button'));
    await page.locator('#mediaLightbox').waitFor({state:'detached'});
    await page.evaluate(() => {
      window.stickerBubbles = 0;
      document.querySelector('main').addEventListener('click', () => window.stickerBubbles++);
    });
    await activate(page.locator('#tel-attachment-2 tel-sticker'));
    await activate(page.locator('#tel-attachment-3 video'));
    assert.equal(await page.evaluate(() => window.stickerBubbles), 0);
    assert.equal(await img.evaluate(el => el.getAnimations()[0].playState), 'running');
    assert.ok(await page.locator('#tel-attachment-3 video').evaluate(el => el.paused));
    await activate(page.locator('#tel-attachment-3 video'));
    assert.ok(await page.locator('#tel-attachment-3 video').evaluate(el => !el.paused));
    // Model a native decoder pausing while the chat moves the preview node.
    await page.locator('#tel-attachment-3 video').evaluate(el => {
      el.pause();
      telRender();
    });
    await page.waitForFunction(() => !document.querySelector('#tel-attachment-3 video')?.paused);

    // A history refresh supplies the previously missing sticker ID and
    // rebuilds the pane. The already decoded preview must stay on screen.
    assert.equal(await img.evaluate(async el => {
      const row = telFindMsg(2);
      telMergeMessages(telThread(telPeerKey(telState.peer)), [{...row, mediaId:'9002'}], true);
      telRender();
      await Promise.resolve();
      return el.isConnected && el.closest('tel-sticker').firstElementChild.hidden;
    }), true);
    const url = await img.getAttribute('src');
    await page.locator('main').evaluate(el => { el.style.marginTop = '300vh'; });
    await img.waitFor({state:'detached'});
    assert.equal(await page.evaluate(async u => { try { await fetch(u); return true; } catch { return false; } }, url), false);
    await page.locator('main').scrollIntoViewIfNeeded();
    await img.waitFor();
    console.log(mobile ? 'Mobile' : 'Desktop', 'sticker open and playback fixtures passed');
  } finally { await page.close(); server.closeAllConnections(); await new Promise(r => server.close(r)); }
};
