const assert = require('node:assert/strict');

module.exports = async function checkProgress(page) {
  await page.evaluate(() => {
    const thread = telThread(telPeerKey(telState.peer));
    thread.msgs = Array.from({length: 60}, (_, i) => ({
      id: i + 100, date: 1700000000 + i, text: 'Message ' + i,
    }));
    telState.busy = true;
    telState.busyLabel = 'tel_loading_messages';
    telRender();
    telPaintProgress();
  });
  const button = page.locator('#telPane .tel-prog-toggle');
  const list = page.locator('#telMsgs');
  await button.waitFor();
  await list.evaluate(el => { el.scrollTop = 800; });
  const position = () => list.evaluate(el => {
    const date = el.querySelector('.tel-date-sep').getBoundingClientRect();
    const top = document.querySelector('#telPane .tel-prog-wrap');
    const bar = top.querySelector('.tel-prog').getBoundingClientRect();
    const label = top.querySelector('.tel-prog-label').getBoundingClientRect();
    return [el.scrollTop, el.querySelector('.tel-msg').getBoundingClientRect().top,
      date.top > Math.max(bar.bottom, label.bottom), label.height > 0];
  });
  const start = await position();
  assert.ok(start[0] > 0);
  assert.deepEqual(start.slice(2), [true, false]);
  await button.tap();
  assert.deepEqual(await position(), [...start.slice(0, 2), true, true]);
  await page.evaluate(() => { telProgShow(false); telProgShow(true); });
  assert.equal(await button.getAttribute('aria-expanded'), 'true');
  await button.tap();
  assert.deepEqual(await position(), start);
  await page.evaluate(() => { telState.busy = false; telState.busyLabel = ''; telPaintProgress(); });
  await button.waitFor({state: 'hidden'});
};
