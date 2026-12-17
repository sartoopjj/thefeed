// NODE_PATH=<playwright node_modules> CHROME_PATH=<optional Chrome> node <this file>
const { chromium } = require('playwright');
const assert = require('node:assert/strict');
const http = require('node:http');
const fs = require('node:fs/promises');
const path = require('node:path');
const root = path.join(__dirname, '../static');
const account = '0123456789abcdef';
const file = Buffer.alloc(102401, 75);
const scripts = ['icons', 'i18n', 'core', 'media', 'ui', 'telstickers', 'tel'];
const styles = ['base', 'components', 'messages', 'media', 'chat', 'tel'];
const html = '<meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">' +
  styles.map(s => '<link rel="stylesheet" href="/css/' + s + '.css">').join('') +
  '<div id="toast"></div><main id="telPane" style="position:relative;height:100dvh"></main><div id="telModal" class="tel-modal-layer"></div>' +
  scripts.map(s => '<script src="/js/' + s + '.js"></script>').join('');

async function exercise(browser, platform, theme) {
  const mobile = platform !== 'web';
  const [photoWidth, photoHeight] = theme === 'light' ? [144, 320] : [300, 150];
  const page = await browser.newPage({
    serviceWorkers: 'block',
    viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 800 },
    isMobile: mobile, hasTouch: mobile, colorScheme: theme,
  });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  const requests = [];
  const cached = new Set();
  let photo;
  const active = new Map();
  let cancellations = 0;
  let interrupted = false;
  let loseStartAck = true;
  const ranges = [];
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://localhost');
    if (url.pathname === '/') { res.setHeader('Content-Type', 'text/html'); return res.end(html); }
    if (/^\/(css|js)\/[a-z0-9]+\.(js|css)$/.test(url.pathname)) {
      res.setHeader('Content-Type', url.pathname.endsWith('.js') ? 'text/javascript' : 'text/css');
      return res.end(await fs.readFile(path.join(root, url.pathname)));
    }
    if (url.pathname === '/api/settings') return res.end('{"lang":"en"}');
    if (url.pathname !== '/api/tel/attachment') { res.writeHead(404); return res.end(); }
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = JSON.parse(Buffer.concat(chunks));
    const { peer, msgId, cachedOnly, statusOnly, cancel, background } = body;
    const key = [req.headers['x-tel-account'], peer.id, msgId].join('/');
    requests.push({ key, cachedOnly, statusOnly, cancel, background });
    if ([cachedOnly, statusOnly, cancel, background].filter(Boolean).length !== 1) {
      res.writeHead(400); return res.end();
    }
    const total = msgId === 1 ? 8192 : msgId === 7 ? 0 : file.length;
    if (!cachedOnly) {
      if (background && msgId === 6) { res.writeHead(403); return res.end(); }
      if (cancel) {
        active.set(key, 'paused');
        cancellations++;
        await new Promise(resolve => setTimeout(resolve, 300));
      }
      if (background && msgId === 1) active.set(key, 'loading');
      else if (background) cached.add(key);
      if (msgId === 1 && background && loseStartAck) {
        loseStartAck = false;
        res.writeHead(200, {'Content-Type': 'application/json', 'Content-Length': 80});
        res.write('{"state":');
        setTimeout(() => res.destroy(), 100);
        return;
      }
      const state = cached.has(key) ? 'ready' : active.get(key) || 'idle';
      res.setHeader('Content-Type', 'application/json');
      return res.end(JSON.stringify({ state, total, received: state === 'ready' ? total : active.has(key) ? 4096 : 0 }));
    }
    if (!cached.has(key)) { res.writeHead(404); return res.end(); }
    if (msgId === 8) {
      res.writeHead(200, { 'Transfer-Encoding': 'chunked' });
      return res.end('missing length');
    }
    const bytes = msgId === 7 ? Buffer.alloc(0) : msgId === 1 ? photo : file;
    let offset = 0;
    let etag = '"cached-v1"';
    if (msgId === 2 && req.headers.range) {
      ranges.push([req.headers.range, req.headers['if-range']]);
      if (theme === 'light') {
        offset = 4096;
        res.setHeader('Content-Range', 'bytes 4096-' + (bytes.length-1) + '/' + bytes.length);
      } else etag = '"cached-v2"';
    }
    res.writeHead(offset ? 206 : 200, {
      ETag: etag,
      'Content-Length': bytes.length - offset,
      'Content-Type': 'application/octet-stream',
      'X-Attachment-Name': msgId === 1 ? 'photo.jpg' : 'notes.pdf',
      'X-Attachment-Mime': msgId === 1 ? 'image/jpeg' : 'application/pdf',
    });
    if (msgId === 2 && !interrupted) {
      interrupted = true;
      res.write(theme === 'dark' ? Buffer.alloc(4096, 90) : bytes.subarray(0, 4096));
      setTimeout(() => res.destroy(), 150);
    } else res.end(bytes.subarray(offset));
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const url = 'http://127.0.0.1:' + server.address().port + '/?telAccount=';
  await page.context().route('**/*', route =>
    new URL(route.request().url()).origin === new URL(url).origin ? route.continue() : route.abort());
  async function mount(peerId = '17') {
    await page.evaluate(({ peerId, theme, platform, photoWidth, photoHeight }) => {
      lang = 'en';
      document.documentElement.dataset.theme = theme;
      document.documentElement.classList.add('tel-section', 'tel-thread');
      telState.open = true;
      telState.authorized = true;
      const peer = { kind: 'channel', id: peerId, title: 'Fixture', readOnly: true };
      telThread(telPeerKey(peer)).msgs = [
        { id: 1, media: 'photo', mediaId: '9007199254740992', mediaSize: 8192, mediaWidth: photoWidth, mediaHeight: photoHeight, text: 'Photo from the chat' },
        { id: 2, media: 'file', mediaName: 'notes.pdf', mediaSize: 102401 },
        { id: 3, media: 'photo', timed: true }, { id: 4, media: 'file', protected: true },
        { id: 5, media: 'file', expires: 123456 }, { id: 6, media: 'file', mediaName: 'stale.pdf' },
        { id: 7, media: 'file', mediaName: 'empty.pdf' }, { id: 8, media: 'file', mediaName: 'missing-length.pdf' },
      ];
      telState.dialogs = [{ peer }];
      telEnterThread(telPeerKey(peer), peer);
      telRender();
      window.calls = [];
      if (platform !== 'web') {
        window[platform] = Object.fromEntries(['saveMedia', 'shareMedia'].map(method =>
          [method, (bytes, mime, name) => { calls.push([method, atob(bytes).length, mime, name]); return true; }]));
      } else {
        navigator.canShare = () => true;
        navigator.share = async ({ files: [f] }) => calls.push(['share', f.size, f.type, f.name]);
      }
    }, { peerId, theme, platform, photoWidth, photoHeight });
  }
  const card = id => page.locator('#tel-attachment-' + id);
  const button = (id, name) => card(id).getByRole('button', { name, exact: true });
  const sheet = page.locator('#telSheet');
  const menuButton = (id) => page.locator('.tel-msg[data-mid="' + id + '"] .tel-msg-more');
  const menuAction = (name) => sheet.getByRole('button', {name, exact:true});
  async function checkMenu(id, ready) {
    await menuButton(id).click();
    await sheet.waitFor();
    for (const action of ['Share','Save']) {
      assert.equal(await menuAction(action).count(), ready ? 1 : 0);
      assert.equal(await button(id,action).count(), 0);
    }
    await menuAction('Cancel').click();
  }
  const image = '.tel-msg .media-image-loaded';
  try {
    await page.goto(url + account);
    photo = Buffer.alloc(8192);
    const jpeg = await page.evaluate(([width, height]) => {
      const canvas = document.createElement('canvas');
      canvas.width = width;
      canvas.height = height;
      const ctx = canvas.getContext('2d');
      ctx.fillStyle = '#247083'; ctx.fillRect(0, 0, width, height);
      ctx.fillStyle = '#ffcb75'; ctx.beginPath(); ctx.arc(width / 2, height / 2, 28, 0, Math.PI * 2); ctx.fill();
      return canvas.toDataURL('image/jpeg').split(',')[1];
    }, [photoWidth, photoHeight]);
    Buffer.from(jpeg, 'base64').copy(photo);
    await mount();
    if (mobile) {
      await require('./tel_progress.cjs')(page);
      await mount();
    }
    await button(1, 'Download').waitFor();
    const photoBox = card(1).locator('.tel-photo-box');
    const photoSize = await photoBox.evaluate(box => [box.offsetWidth, box.offsetHeight]);
    assert.ok(Math.abs(photoSize[0] / photoSize[1] - photoWidth / photoHeight) < 0.02, 'placeholder preserves the photo aspect ratio');
    assert.notEqual(await photoBox.evaluate(box => getComputedStyle(box).backgroundColor), 'rgba(0, 0, 0, 0)');
    assert.equal(await page.locator('.tel-msg .media-card').count(), 5);
    assert.ok(await card(1).evaluate(el => {
      const caption = el.nextElementSibling;
      return caption.classList.contains('tel-caption') && caption.offsetWidth === el.querySelector('.tel-photo-box').offsetWidth &&
        getComputedStyle(caption).backgroundColor !== 'rgba(0, 0, 0, 0)';
    }), 'photo and caption are the same width');
    assert.ok(await card(2).evaluate(el => getComputedStyle(el.parentElement).padding === '0px' &&
      el.querySelector('.media-file-icon svg').getBoundingClientRect().width >= 22), 'unframed file and large icon');
    // The local status endpoint can hang even though Telegram is still downloading.
    if (theme === 'light') {
      let polls = 0, starts = 0;
      const stall = async r => {
        const body = r.request().postDataJSON();
        if (body.msgId !== 2) return r.fallback();
        if (body.background) starts++;
        if (body.cancel) return r.fulfill({json:{state:'paused'}});
        if (body.statusOnly && ++polls === 2) return;
        return r.fulfill({json:{state:'loading',stage:['queued','preparing','receiving'][Math.min(polls,2)],received:0,total:323166}});
      };
      await button(2, 'Download').waitFor();
      await page.route('**/api/tel/attachment',stall);
      await page.evaluate(() => {
        const original = window.telCallQuiet, wanted = window.telStatsWanted;
        window.statCalls = [];
        window.telStatsWanted = () => [1];
        window.telCallQuiet = (url, body, signal) => {
          if (url !== '/api/tel/stats') return original(url, body, signal);
          statCalls.push(body.what);
          if (body.what === 'views') return Promise.resolve({stats:[]});
          return new Promise(resolve => signal.addEventListener('abort', () => resolve(null)));
        };
        const peer = telState.peer;
        window.statsDone = telRefreshStats(telPeerKey(peer), peer).then(() => {
          window.telCallQuiet = original;
          window.telStatsWanted = wanted;
        });
      });
      await page.waitForFunction(() => window.statCalls.includes('reactions'));
      await button(2, 'Download').click();
      await card(2).getByText(/Queued for download/).waitFor();
      await card(2).getByText(/Checking file/).waitFor();
      await card(2).getByText(/Retrying/).waitFor({timeout:8000});
      await card(2).getByText(/Waiting for first chunk/).waitFor();
      assert.equal(starts,1);
      assert.equal(await page.evaluate(() => telState.bg), false);
      await page.evaluate(() => window.statsDone);
      await button(2, 'Cancel').click();
      await button(2, 'Download').waitFor();
      await page.unroute('**/api/tel/attachment',stall);
    }
    await page.evaluate(() => {
      const t = telThread(telPeerKey(telState.peer));
      t.msgs.push({id: 79, media:'sticker', mediaSize:8192, mediaName:'🙂'});
      telRender();
    });
    await button(79, 'Download').waitFor();
    assert.ok(await card(79).evaluate(el => el.offsetWidth < 160 &&
      el.querySelector('.tel-sticker-pending').innerText.includes('🙂') && !el.querySelector('.media-file-icon')));
    await page.evaluate(() => {
      telThread(telPeerKey(telState.peer)).msgs.pop();
      telRender();
    });
    await checkMenu(1, false);
    await page.context().setOffline(true);
    await button(1, 'Download').click();
    await card(1).getByText(/Retrying/).waitFor();
    await page.context().setOffline(false);
    await button(1, 'Download').waitFor();
    assert.equal(requests.filter(r => r.background).length, 0);
    await button(1, 'Download').click();
    await card(1).getByText(/50% · 4.0 KB received · 4.0 KB remaining/).waitFor();
    await button(1, 'Cancel').click();
    await card(1).getByRole('status').waitFor();
    assert.equal(await card(1).locator('.media-progress-overlay, .media-progress-bar').count(), 0);
    await button(1, 'Download').waitFor();
    assert.equal(await card(1).locator('.media-progress-overlay, .media-progress-bar').count(), 0);
    const pausedRequests = requests.filter(r => r.key === account + '/17/1').length;
    await page.waitForTimeout(1400);
    assert.equal(requests.filter(r => r.key === account + '/17/1').length, pausedRequests);
    await button(1, 'Download').click();
    await card(1).getByText(/50% · 4.0 KB received · 4.0 KB remaining/).waitFor();
    assert.equal(cancellations, 1);
    const key = account + '/17/1';
    await page.reload();
    await mount();
    const progress = card(1).getByText(/50% · 4.0 KB/);
    await progress.waitFor();
    await mount('18');
    await button(1, 'Download').waitFor();
    await mount();
    await progress.waitFor();
    active.set(key, 'retrying');
    await card(1).getByText(/Retrying.*50%/).waitFor();
    await page.context().setOffline(true);
    active.set(key, 'loading');
    await page.waitForTimeout(1400);
    await progress.waitFor();
    await page.context().setOffline(false);
    await card(1).getByText(/^50%/).waitFor();
    cached.add(key);
    active.delete(key);
    await page.waitForFunction(sel => document.querySelector(sel)?.naturalWidth > 0, image);
    assert.deepEqual(await photoBox.evaluate(box => [box.offsetWidth, box.offsetHeight]), photoSize);
    assert.deepEqual(await card(1).locator('img').evaluate(img => [img.naturalWidth, img.naturalHeight]), [photoWidth, photoHeight]);
    assert.ok(await card(1).evaluate(card => [card, card.closest('.tel-msg')].every(el => {
      const style = getComputedStyle(el);
      return style.borderTopWidth === '0px' && style.backgroundColor === 'rgba(0, 0, 0, 0)';
    })));
    await require('./tel_playback.cjs')(page, mobile);
    await require('./tel_albums.cjs')(page, photo, mobile);
    await button(2, 'Download').click();
    await button(2,'Open').waitFor();
    // Tapping the filename itself dispatches the same open action as its icon.
    await page.evaluate(() => {
      window.documentOpener = openMediaDocument;
      openMediaDocument = (entry, name) => { window.openedFile = [name, entry.blob.size]; };
    });
    const filename = card(2).locator('.media-file-name');
    if (mobile) await filename.tap(); else await filename.click();
    assert.deepEqual(await page.evaluate(() => window.openedFile), ['notes.pdf', file.length]);
    await page.evaluate(() => { openMediaDocument = window.documentOpener; });
    await checkMenu(2,true);
    await menuButton(2).click();
    if (mobile) {
      await menuAction('Save').click();
    } else {
      const [download] = await Promise.all([page.waitForEvent('download'), menuAction('Save').click()]);
      assert.equal(download.suggestedFilename(), 'notes.pdf');
      assert.deepEqual(await fs.readFile(await download.path()), file);
    }
    assert.deepEqual(ranges, [['bytes=4096-', '"cached-v1"']]);
    await menuButton(2).click();
    await menuAction('Share').click();
    await page.waitForFunction(n => calls.length === n, mobile ? 2 : 1);
    assert.deepEqual(await page.evaluate(() => calls), (mobile ? ['saveMedia', 'shareMedia'] : ['share'])
      .map(method => [method, file.length, 'application/pdf', 'notes.pdf']));
    if (process.env.SCREENSHOT_DIR) {
      await fs.mkdir(process.env.SCREENSHOT_DIR, { recursive: true });
      await page.screenshot({path: path.join(process.env.SCREENSHOT_DIR, platform + '-' + theme + '.png')});
    }
    await button(7, 'Download').click();
    await button(7, 'Open').waitFor();
    assert.match(await card(7).innerText(), /0 B/);
    await button(8, 'Download').click();
    await page.waitForFunction(() => document.getElementById('toast').textContent.includes('Download failed'));
    await button(8, 'Download').waitFor();
    await button(6, 'Download').click();
    await page.waitForFunction(() => document.getElementById('toast').textContent.includes('restricted'));
    assert.deepEqual(requests.filter(r => r.background).map(r => r.key),
      [1,1,2,7,8,6].map(id => account+'/17/'+id));
    const count = requests.length;
    await mount('18');
    await button(1, 'Download').waitFor();
    assert.equal(await page.locator(image).count(), 0);
    await mount();
    await button(2, 'Open').waitFor();
    await page.reload();
    await mount();
    await button(2, 'Open').waitFor();
    await page.waitForFunction(sel => document.querySelector(sel)?.naturalWidth > 0, image);
    const photoURL = await page.locator(image).getAttribute('src');
    cached.delete(account + '/17/2');
    await page.evaluate(() => { telFindMsg(2).editDate = 100; telRender(); });
    await button(2, 'Download').waitFor();
    cached.delete(account + '/17/1');
    await page.evaluate(() => {
      telMergeMessages(telThread(telPeerKey(telState.peer)), [{ ...telFindMsg(1), mediaId: '9007199254740993' }], true);
      telRender();
    });
    await button(1, 'Download').waitFor();
    assert.equal(await page.locator(image).count(), 0);
    assert.equal(await page.evaluate(async url => {
      try { await fetch(url); return true; } catch { return false; }
    }, photoURL), false);
    await page.evaluate(() => {
      telState.dialogs[0].peer = { ...telState.peer, protected: true };
      telRender();
    });
    assert.equal(await page.locator('.tel-msg .media-card').count(), 0);
    await page.goto(url + '1111111111111111');
    await mount();
    await button(1, 'Download').waitFor();
    assert.equal(await page.locator(image).count(), 0);
    assert.ok(requests.slice(count).every(r => r.cachedOnly || r.statusOnly));
    await button(1, 'Download').click();
    await card(1).getByText(/50% · 4.0 KB received · 4.0 KB remaining/).waitFor();
    await page.evaluate(() => {
      const thread = telThread(telPeerKey(telState.peer));
      telMergeMessages(thread, [{ ...thread.msgs[0], timed: true }], true);
      telRender();
    });
    assert.equal(await card(1).count(), 0);
    await button(2, 'Download').click();
    await button(2, 'Open').waitFor();
    await page.evaluate(() => { telResetData(); telRender(); });
    assert.equal(await page.locator('.media-card').count(), 0);
    assert.equal(cancellations, 1);
    assert.ok(requests.every(r => !/\/[345]$/.test(r.key)));
    await page.evaluate(() => {
      const peer = {kind:'user', id:'42', title:'Saved Messages'};
      telState.user = {id:'42'};
      telState.dialogs = [{peer}];
      telEnterThread(telPeerKey(peer), peer);
      telThread(telPeerKey(peer)).msgs = Array.from({length: 100}, (_, i) => ({
        id: 100 + i, text: 'Local test message ' + i,
      }));
      telRender();
      const list = document.getElementById('telMsgs');
      list.style.height = '300px';
      list.scrollTop = 500;
    });
    const pos = await page.locator('#telMsgs').evaluate(el => el.scrollTop);
    assert.ok(pos > 0);
    await page.evaluate(() => {
      const peer = telState.peer;
      telThread(telPeerKey(peer)).msgs[0].text = 'Added lines\n'.repeat(30);
      telRender();
    });
    assert.ok(await page.locator('#telMsgs').evaluate((el, pos) =>
      el.scrollTop > pos && el.scrollHeight - el.scrollTop - el.clientHeight > 40, pos));
    const cursorBeforeUpload = await page.evaluate(() => telFetchCursor(telThread(telPeerKey(telState.peer))));
    let uploads = 0;
    await page.route('**/api/tel/upload', async route => {
      const req = route.request();
      uploads++;
      assert.equal(req.headers()['x-tel-account'], '1111111111111111');
      assert.match(req.headers()['content-type'], /^multipart\/form-data;/);
      assert.match(req.postData(), /"id":"42"/);
      assert.match(req.postData(), /"caption":"Fixture caption"/);
      assert.match(req.postData(), /filename="fixture.txt"/);
      assert.match(req.postData(), /file bytes/);
      await route.fulfill({json:{ok:true,msgId:321}});
    });
    const picker = page.locator('#telUploadInput');
    const chosen = {name:'fixture.txt', mimeType:'text/plain', buffer:Buffer.from('file bytes')};
    await picker.setInputFiles(chosen);
    await page.getByText('fixture.txt', {exact:true}).waitFor();
    await page.getByRole('button', {name:'Remove attachment'}).click();
    assert.equal(uploads, 0);
    await picker.setInputFiles(chosen);
    await page.locator('#telInput').fill('Fixture caption');
    await page.getByRole('button', {name:'Send',exact:true}).click();
    await page.locator('.tel-upload-draft').waitFor({state:'detached'});
    assert.equal(await page.locator('#telInput').inputValue(), '');
    await page.locator('.tel-msg[data-mid="321"]').waitFor();
    assert.equal(uploads, 1);
    assert.equal(await page.evaluate(() => telFetchCursor(telThread(telPeerKey(telState.peer)))), cursorBeforeUpload,
      'a locally sent upload must not hide earlier incoming messages from the next refresh');

    // Independent progressive responses, including an explicit abort.
    await page.evaluate(() => {
      const originalFetch = window.fetch;
      window.uploadStreams = new Map();
      window.fetch = (url, opts) => {
        if (url !== '/api/tel/upload') return originalFetch(url, opts);
        const file = opts.body.get('file');
        const randomId = JSON.parse(opts.body.get('meta')).randomId;
        const stream = new ReadableStream({start(controller) {
          window.uploadStreams.set(file.name, {
            emit(event) { controller.enqueue(new TextEncoder().encode(JSON.stringify(event) + '\n')); },
            done() { controller.close(); }, aborted: false, randomId
          });
        }});
        opts.signal.addEventListener('abort', () => { window.uploadStreams.get(file.name).aborted = true; });
        return Promise.resolve(new Response(stream, {headers:{'Content-Type':'application/x-ndjson'}}));
      };
    });
    const first = {name:'first.png', mimeType:'image/png',
      buffer:Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRzUAAAAASUVORK5CYII=', 'base64')};
    const second = {name:'second.txt', mimeType:'text/plain', buffer:Buffer.alloc(4096, 65)};
    for (const file of [first, second]) {
      await picker.setInputFiles(file);
      await page.getByRole('button', {name:'Send',exact:true}).click();
    }
    const bubble = name => page.locator('.tel-upload-bubble').filter({hasText:name});
    await bubble(first.name).locator('img').waitFor();
    await page.evaluate(() => {
      uploadStreams.get('first.png').emit({uploaded:12});
      uploadStreams.get('second.txt').emit({relayed:256});
      telState.bg = true;
      telState.bgLabel = 'Fetching biography';
      telState.info = {...telState.info, sentCells:150,totalCells:957};
      telPaintProgress();
    });
    await page.waitForFunction(() => Array.from(document.querySelectorAll('.tel-upload-bubble progress')).map(el=>el.value).join(',') === '12,256');
    await bubble(second.name).getByText(/Sending to relay/).waitFor();
    await page.waitForFunction(() => document.querySelector('.tel-prog-label')?.textContent === 'Uploading 2 files…');
    await page.evaluate(() => {
      telShowList();
      const p = {kind:'user',id:'42',title:'Saved Messages'};
      telEnterThread(telPeerKey(p),p);
      telRender();
    });
    assert.equal(await bubble(first.name).locator('progress').getAttribute('value'), '12');
    assert.equal(await bubble(second.name).locator('progress').getAttribute('value'), '256');
    await page.evaluate(() => uploadStreams.get('second.txt').emit({relayed:512}));
    await page.waitForFunction(() => Array.from(document.querySelectorAll('.tel-upload-bubble progress')).map(el=>el.value).join(',') === '12,512');
    assert.equal(await page.locator('.tel-prog-label').first().textContent(), 'Uploading 2 files…');
    await bubble(first.name).getByRole('button', {name:'Cancel',exact:true}).click();
    assert.equal(await bubble(first.name).count(), 0);
    assert.equal(await bubble(second.name).locator('progress').getAttribute('value'), '512');
    assert.equal(await page.evaluate(() => uploadStreams.get('first.png').aborted), true);
    assert.equal(await page.evaluate(() => uploadStreams.get('second.txt').aborted), false);
    await page.evaluate(() => {
      uploadStreams.get('first.png').done();
      uploadStreams.get('second.txt').emit({uploaded:4096});
    });
    await bubble(second.name).getByText('Finishing upload…').waitFor();
    const sentRandomId = await page.evaluate(() => {
      const upload = uploadStreams.get('second.txt');
      upload.emit({uploaded:3072});
      upload.emit({ok:false,unconfirmed:true});
      return upload.randomId;
    });
    await bubble(second.name).getByText('Telegram did not confirm the send').waitFor();
    assert.equal(await bubble(second.name).locator('progress').getAttribute('value'), '4096');
    await bubble(second.name).getByRole('button', {name:'Try again',exact:true}).click();
    await bubble(second.name).getByText('Retrying upload…').waitFor();
    await page.evaluate(() => {
      uploadStreams.get('second.txt').emit({ok:true,msgId:322});
      uploadStreams.get('second.txt').done();
      telState.bg = false;
    });
    assert.equal(await page.evaluate(() => uploadStreams.get('second.txt').randomId), sentRandomId);
    await page.locator('.tel-msg[data-mid="322"]').waitFor();
    assert.equal(await page.locator('.tel-upload-bubble').count(),0);
    const refused = {name:'refused.txt', mimeType:'text/plain', buffer:Buffer.from('test')};
    await picker.setInputFiles(refused);
    await page.getByRole('button', {name:'Send',exact:true}).click();
    await page.evaluate(() => {
      uploadStreams.get('refused.txt').emit({ok:false,reason:'tel_err_cannot_write'});
    });
    await bubble(refused.name).getByText('You cannot send messages here.').waitFor();
    await bubble(refused.name).getByRole('button', {name:'Remove attachment'}).click();
    assert.equal(await bubble(refused.name).count(),0);
    const photoRequests = [];
    const downloadedPhotos = new Set();
    const choicesByMessage = new Map();
    let photoPreference;
    await page.route('**/api/tel/photo-quality', async route => {
      const body = route.request().postDataJSON();
      assert.equal(body.mediaId, '90071992547409' + body.msgId);
      choicesByMessage.set(body.msgId, body.photoQuality);
      photoPreference = {id: body.id, edge: body.edge};
      return route.fulfill({json: {ok: true}});
    });
    await page.route('**/api/tel/info', route => route.fulfill({json:{photoQuality: photoPreference}}));
    const qualityPhoto = async route => {
      const body = route.request().postDataJSON();
      if (![70, 71, 72, 73, 74, 75].includes(body.msgId)) return route.fallback();
      let quality = body.photoQuality || '';
      const explicit = body.restorePhoto && choicesByMessage.has(body.msgId);
      if (explicit) {
        quality = choicesByMessage.get(body.msgId);
      } else if (body.restorePhoto && !downloadedPhotos.has(body.msgId + ':' + quality)) {
        quality = ['', 'x'].find(q => downloadedPhotos.has(body.msgId + ':' + q)) ?? quality;
      }
      const key = body.msgId + ':' + quality;
      const extraBytes = quality === 'x' ? photo.length : quality === 'm' ? photo.length / 2 : 0;
      const imageBytes = Buffer.concat([photo, Buffer.alloc(extraBytes)]);
      if (body.background && !downloadedPhotos.has(key)) {
        photoRequests.push(key);
        downloadedPhotos.add(key);
      }
      if (body.cachedOnly) {
        assert.ok(downloadedPhotos.has(key));
        return route.fulfill({body: imageBytes, headers: {
          'Content-Length': String(imageBytes.length),
          'X-Attachment-Mime': 'image/jpeg',
        }});
      }
      const ready = downloadedPhotos.has(key);
      return route.fulfill({json: {
        state: ready ? 'ready' : 'idle',
        total: imageBytes.length,
        received: ready ? imageBytes.length : 0,
        ...(body.restorePhoto ? {photoQuality:quality, explicitPhotoQuality:explicit} : {}),
      }});
    };
    await page.route('**/api/tel/attachment', qualityPhoto);
    const legacyLookups = new Map();
    const fetchOldPhoto = route => {
      const query = new URL(route.request().url()).searchParams;
      const id = Number(query.get('offsetId')) - 1;
      if (![73, 74].includes(id)) return route.fallback();
      assert.equal(query.get('limit'), '1');
      legacyLookups.set(id, (legacyLookups.get(id) || 0) + 1);
      const sizes = [{id:'s',width:300,height:150,size:8192}];
      if (id === 73) sizes.push({id:'x',width:1200,height:600,size:16384});
      return route.fulfill({json:{ok:true,messages:[{id, media:'photo', mediaId:'90071992547409' + id,
        mediaSize:8192, mediaWidth:1200, mediaHeight:600, photoQualities:sizes}]}});
    };
    await page.route('**/api/tel/history?*', fetchOldPhoto);
    try {
      await page.evaluate(() => {
        const th = telThread(telPeerKey(telState.peer));
        for (const id of [70, 71, 72]) {
          th.msgs.push({id, media: 'photo', mediaId: '90071992547409' + id,
            mediaSize: 8192, mediaWidth: 1200, mediaHeight: 600, photoQualities: [
              {id: 's', width: 300, height: 150, size: 8192},
              {id: 'x', width: 1200, height: 600, size: 16384},
            ]});
        }
        for (const id of [73, 74]) {
          th.msgs.push({id, media:'photo', mediaId:'90071992547409' + id, mediaSize:8192, mediaWidth:1200, mediaHeight:600});
        }
        th.msgs.push({id:75, media:'photo', mediaId:'9007199254740975', mediaSize:8192, mediaWidth:720, mediaHeight:360,
          photoQualities:[{id:'s',width:300,height:150,size:8192}, {id:'m',width:720,height:360,size:12288}]});
        telRender();
      });
      await button(73, 'Photo quality').waitFor();
      assert.equal(legacyLookups.size, 0, 'rendering a cached photo does not look up sizes');
      for (let open = 0; open < 2; open++) {
        await button(73, 'Photo quality').click();
        await menuAction(/1200 × 600.*16/).waitFor();
        assert.equal(legacyLookups.get(73), 1, 'only the first explicit open reads the old message');
        await menuAction('Cancel').click();
      }
      await button(74, 'Photo quality').click();
      await page.getByText('No other quality is available for this photo.', {exact:true}).waitFor();
      assert.equal(legacyLookups.get(74), 1);
      assert.equal(await button(74, 'Photo quality').count(), 0, 'one available quality needs no selector');
      await button(74, 'Download').waitFor();
      assert.deepEqual(photoRequests, [], 'looking up sizes does not download the photo');
      async function openQualityMenu(id) {
        assert.equal(await button(id, 'Photo quality').count(), 0, 'downloaded photos use the message menu');
        await menuButton(id).click();
        await menuAction('Photo quality').click();
      }
      const inlineQuality = button(70, 'Photo quality');
      await inlineQuality.waitFor();
      const qualityBox = await inlineQuality.boundingBox();
      const downloadBox = await button(70, 'Download').boundingBox();
      assert.equal(qualityBox.y, downloadBox.y, 'quality and download share a row');
      await inlineQuality.click();
      await sheet.getByText('Photo quality', {exact:true}).waitFor();
      assert.equal(await menuAction(/300 × 150.*8/).getAttribute('aria-pressed'), 'true');
      assert.deepEqual(photoRequests, [], 'opening the picker must not download');
      await menuAction(/1200 × 600.*16/).click();
      await button(70, 'Download').getByText(/16/).waitFor();
      assert.deepEqual(photoRequests, [], 'selecting an undownloaded quality must wait for Download');
      await button(70, 'Download').click();
      await page.waitForFunction(() => telAttachments.get(70)?.blob?.size === 16384);
      await button(71, 'Download').click();
      await page.waitForFunction(() => telAttachments.get(71)?.blob?.size === 16384);
      await openQualityMenu(70);
      assert.equal(await menuAction(/1200 × 600.*16/).getAttribute('aria-pressed'), 'true');
      const saved = page.waitForResponse(r => r.url().endsWith('/api/tel/photo-quality') && r.ok());
      await menuAction(/300 × 150.*8/).click();
      await saved;
      await button(70, 'Download').getByText(/8/).waitFor();
      assert.deepEqual(photoRequests, ['70:x', '71:x'], 'changing a displayed photo to an uncached quality waits');
      await page.evaluate(async () => {
        localStorage.removeItem('tel-photo-quality:' + telPageAccount);
        telPhotoPreference = null;
        const info = await telFetch('/api/tel/info');
        telState.info = Object.assign(telState.info || {}, info);
        delete telThread(telPeerKey(telState.peer)).photoQuality;
        telClearAttachments();
        telRender();
      });
      await button(70, 'Download').getByText(/8/).waitFor();
      await button(72, 'Download').getByText(/8/).waitFor();
      await page.waitForFunction(() => telAttachments.get(71)?.blob?.size === 16384);
      assert.deepEqual(photoRequests, ['70:x','71:x'], 'restore keeps a cached variant and respects an uncached manual choice');
      await button(70, 'Download').click();
      await page.waitForFunction(() => telAttachments.get(70)?.blob?.size === 8192);
      await button(70, 'Open').click();
      const lightbox = page.locator('#mediaLightbox');
      const viewerQuality = lightbox.getByRole('button', {name:'Photo quality',exact:true});
      await viewerQuality.click();
      await lightbox.locator('#telSheet').waitFor();
      await page.keyboard.press('Escape');
      await sheet.waitFor({state:'detached'});
      assert.equal(await lightbox.isVisible(), true, 'closing the picker keeps the image open');
      await viewerQuality.click();
      await menuAction(/1200 × 600.*16/).click();
      await lightbox.waitFor({state:'detached'});
      await page.waitForFunction(() => telAttachments.get(70)?.blob?.size === 16384);
      assert.deepEqual(photoRequests, ['70:x', '71:x', '70:'], 'switching back must reuse the downloaded quality');
      assert.equal(photoPreference.id,'x');
      await button(75, 'Photo quality').click();
      assert.equal(await menuAction(/720 × 360.*12/).getAttribute('aria-pressed'), 'true');
      assert.equal(await menuAction(/1200 × 600/).count(), 0, 'a missing preferred variant is never offered');
      await menuAction('Cancel').click();
      await button(75, 'Download').click();
      await page.waitForFunction(() => telAttachments.get(75)?.blob?.size === 12288);
      assert.equal(photoRequests.at(-1), '75:m', 'downloads the closest variant actually offered');
      const emptyReaction = async route => {
        const body = route.request().postDataJSON();
        assert.ok(body.ids.includes(72), 'the visible message is included in the counter refresh');
        return route.fulfill({json:{ok:true,stats:body.what === 'reactions' ? [{id:72,reactions:[]}] : [{id:72,views:5}]}});
      };
      await page.route('**/api/tel/stats', emptyReaction);
      try {
        await page.evaluate(() => {
          telFindMsg(72).reactions = [{emoji:'👍',count:1}];
          telRender();
          document.querySelector('.tel-msg[data-mid="72"]').scrollIntoView();
        });
        const count = page.locator('.tel-msg[data-mid="72"] .tel-react-n');
        assert.equal(await count.innerText(), '1');
        await page.evaluate(() => telRefreshStats(telPeerKey(telState.peer), telState.peer));
        await count.waitFor({state:'detached'});
      } finally { await page.unroute('**/api/tel/stats', emptyReaction); }
    } finally {
      await page.unroute('**/api/tel/history?*', fetchOldPhoto);
      await page.unroute('**/api/tel/attachment', qualityPhoto);
    }

    await page.route('**/api/tel/accounts', async route => {
      if (route.request().method() === 'POST') {
        assert.deepEqual(route.request().postDataJSON(), {});
        return route.fulfill({ json:{id:'2222222222222222'} });
      }
      return route.fulfill({json:{accounts:[
        {id:'primary', authorized:true, identity:{name:'First Fixture',username:'fixture_first'}},
        {id:'1111111111111111', authorized:false, name:'Old Manual Label', identity:{name:'Signed Out Fixture'}}
      ]}});
    });
    await page.evaluate(() => telAccountsSheet());
    await page.getByText('First Fixture', {exact:true}).waitFor();
    assert.equal(await page.getByText('@fixture_first', {exact:true}).count(),1);
    assert.equal(await page.getByText('Signed Out Fixture', {exact:true}).count(),0);
    assert.equal(await page.getByText('Old Manual Label', {exact:true}).count(),0);
    await page.getByRole('button', {name:'Add account',exact:true}).click();
    await page.waitForURL(/telAccount=2222222222222222/);
    assert.deepEqual(errors, []);
  } finally {
    await page.close();
    await new Promise(resolve => {
      server.close(resolve);
      server.closeAllConnections();
    });
  }
  console.log(platform, theme, 'attachment fixtures passed');
}

(async () => {
  const browser = await chromium.launch({executablePath: process.env.CHROME_PATH, args: ['--renderer-process-limit=2']});
  try {
    await require('./tel_stickers.cjs')(browser);
    await require('./tel_stickers.cjs')(browser, true);
    for (const [platform, theme] of [['web','light'], ['web','dark'], ['IOS','light'], ['Android','dark']])
      await exercise(browser, platform, theme);
  } finally { await browser.close(); }
})().catch(err => { console.error(err); process.exitCode = 1; });
