// ===== TELEGRAM (real Telegram over the DNS tunnel) =====
// A section, not a modal: list → #telSidebar, conversation → #telPane, sheets
// → #telModal, selected by html.tel-section. Separate from chat.js (different
// protocol and account). Every byte is a DNS query, so: cache, fetch deltas
// only, one request at a time.

// ---------------------------------------------------------------- state ------

var telState = {
  open: false,
  info: null,            // last /api/tel/info
  authorized: false,
  user: null,            // signed-in account

  // Memory only: Telegram content must not reach the browser's disk.
  dialogs: [],
  // The account's blocklist as the backend last learnt it, by user id:
  // {peer, date, deleted} rows.
  blocked: {},
  // Member counts read on demand, by conversation key (0: hidden by the
  // channel). A count that came with the list row is on the peer itself.
  members: {},
  // Whether each of those is still current in the backend (a read holds a
  // day). A stale one stays on screen until the step reads it again.
  membersFresh: {},
  // Channel descriptions as last read, by conversation key: {text, fresh}.
  // An old one is still shown when a new read fails.
  about: {},
  aboutBusy: {},         // being read for the open info sheet
  aboutFailed: {},       // the last read failed with nothing to show
  cursor: null,          // {date,id,peer} — where the next page continues
  more: false,           // another page exists
  total: 0,              // rows Telegram says exist, when it says
  loadedOnce: false,
  tab: 'all',

  // peerKey -> {peer, msgs[], more, loading}. msgs is oldest-first.
  threads: {},
  peer: null,            // the open conversation
  draft: '',

  // peerKey -> the message id the "new messages" line sits after. Pinned the
  // moment unread messages are known about and held there for a sticky window,
  // so a refresh landing a second later cannot move the line out from under
  // the person reading it.
  sep: {},
  // Set when a line has just been pinned and not yet scrolled to. Cleared only
  // once the scroll actually lands: on a cold open the messages arrive after
  // the line is decided, so the intent has to outlive a render with nothing to
  // scroll to.
  sepScroll: '',

  busy: false,           // a user-initiated call is in flight
  busyLabel: '',
  // Which round trip of a multi-step action is running, and how many there
  // are. Zero means a single-step action, which says nothing.
  stepNo: 0,
  stepTotal: 0,
  // What the running action is about, when it is about one conversation.
  // Taken from the action, never from whatever pane happens to be open: a
  // dialog-list fetch labelled with the open chat's name says something that
  // is simply not true.
  opTitle: '',
  bg: false,             // a background refresh is in flight
  error: '',

  // login
  codeHash: '',
  codeVia: '',   // where Telegram says it put the code
  codeEmail: '', // masked address an email code went to
  emailSent: '', // setupemail: masked address the setup code went to
  phone: '',
  needPassword: false,
  passwordHint: '',
  editCreds: false,
  dial: '',

  // connect follow-up
  server: '',
  attempt: 0,
  cancelled: false,

  nextAt: 0,             // when the next auto-refresh is due
  showIntro: false,

  // Searches the cache only. searchIn is 'list' or 'thread': the desktop
  // shows both at once and there is one box.
  search: '',
  searchIn: '' 
};

// Auto-refresh cadence. ONE value, whatever is open.
//
// A delta on an open conversation looks cheap, but over DNS nothing is: at
// twenty seconds the section refetches a channel continuously. Sixty is where
// an automatic check stops competing with the person using the link, and the
// refresh button covers anyone who wants it sooner.
//
// One value is also what keeps the two countdowns -- the list's and the open
// conversation's -- from disagreeing as the user moves between them.
var TEL_POLL_MS = 60000;
// How many messages one counter refresh asks about: a screenful, not the whole
// thread. Each id costs bytes in the answer, and every byte is a DNS query.
var TEL_STATS_MAX = 15;
// A message's counters are not asked about again within this. Scrolling back
// and forth over the same posts would otherwise spend the link re-reading
// numbers that cannot have moved.
var TEL_STATS_MIN_MS = 10000;
// How long after scrolling stops before the newly visible messages are asked
// about, so dragging through a channel does not fire a request per frame.
var TEL_STATS_SCROLL_MS = 600;
// Page size and the ceiling on how much of the list is ever held.
var TEL_DIALOG_PAGE = 40;
var TEL_DIALOG_MAX = 400;
// How many times the "load more chats" button waits for the link before
// giving up and letting the user press again.
var TEL_MORE_TRIES = 6;

// Messages per fetch. Downstream is where a conversation's bulk travels and
// every reply is a DNS query, so a page is kept small enough to paint quickly
// on a slow link; "load older" brings the rest.
var TEL_HISTORY_PAGE = 15;
// Pages one check for new messages may walk when more than a page arrived.
var TEL_NEW_MAX_PAGES = 6;
// How many pages back a jump may walk. Each one is a DNS round trip, so a
// quote pointing far up a channel gives up rather than fetching for minutes.
var TEL_JUMP_MAX_PAGES = 3;
// How long the "new messages" line stays after the messages under it have been
// read. Without a delay the next refresh -- sixty seconds away at most, and
// immediately when the open conversation is the one that moved -- would dismiss
// the line before the user had a chance to see where the new posts began. Same
// value as the feed's, for the same reason.
var TEL_SEP_STICKY_MS = 10000;
// Unacknowledged messages get a synthetic id above any real one, so they sort
// last and are never mistaken for Telegram's.
var TEL_PENDING_BASE = 1e12;
var telPendingSeq = 0;
var TEL_MAX_ATTEMPTS = 3;

// Conversation tabs; a forum is a supergroup, so both sit under Groups.
var TEL_TABS = [
  { key: 'all', kinds: null },
  { key: 'user', kinds: ['user'] },
  { key: 'group', kinds: ['group', 'forum'] },
  { key: 'channel', kinds: ['channel'] },
  { key: 'bot', kinds: ['bot'] }
];

// --------------------------------------------------------------- helpers -----

function telT(k) { return (typeof t === 'function') ? (t(k) || k) : k; }
function telEsc(s) { return esc(String(s == null ? '' : s)); }
function telAttrQ(s) { return escAttr(String(s == null ? '' : s)); }

// telPeerKey identifies a conversation; the kind is part of it, since a user
// and a channel can share an id.
function telPeerKey(p) { return p ? (p.kind + ':' + p.id) : ''; }

function telIsFa() { return (typeof lang !== 'undefined' && lang === 'fa'); }

function telFmtTime(ts) {
  if (!ts) return '';
  return new Date(ts * 1000).toLocaleTimeString(telIsFa() ? 'fa-IR' : undefined,
    { hour: '2-digit', minute: '2-digit' });
}

// telFmtDate renders a day label: Jalali for Persian, Gregorian otherwise.
function telFmtDate(ts) {
  if (!ts) return '';
  var d = new Date(ts * 1000);
  var fa = telIsFa();
  var opts = { year: 'numeric', month: 'long', day: 'numeric' };
  if (fa) opts.calendar = 'persian';
  try { return d.toLocaleDateString(fa ? 'fa-IR' : undefined, opts); }
  catch (e) { return d.toLocaleDateString(); }
}

// telFmtWhen is the list's right-hand stamp: a time today, a date before that.
function telFmtWhen(ts) {
  if (!ts) return '';
  var d = new Date(ts * 1000);
  var now = new Date();
  if (d.toDateString() === now.toDateString()) return telFmtTime(ts);
  return d.toLocaleDateString(telIsFa() ? 'fa-IR' : undefined,
    telIsFa() ? { month: 'short', day: 'numeric', calendar: 'persian' }
      : { month: 'short', day: 'numeric' });
}

// telAvatar draws the lettered circle the feed and messenger lists use.
// telAvatar draws a conversation's picture, falling back to its initial.
//
// thumb is the tiny JPEG Telegram already sent with the conversation list --
// about forty pixels on its longest side, so it is soft, but at this size that
// reads as a photo rather than as a blur. It costs nothing: those bytes cross
// the link whether or not anything looks at them.
function telAvatar(name, size, thumb) {
  size = size || 44;
  if (thumb) {
    // Nothing from Telegram reaches an attribute un-escaped, base64 or not.
    return '<span class="tel-avatar tel-avatar-pic" style="width:' + size +
            // No loading="lazy": the bytes are already here, inside the attribute.
      // There is no fetch to defer, and deferring it only risks an avatar that
      // never paints -- which is what happened while the pane was off screen.
      'px;height:' + size + 'px"><img alt="" src="data:image/jpeg;base64,' +
      telAttrQ(thumb) + '"></span>';
  }
  var palette = ['#e57373', '#f06292', '#ba68c8', '#9575cd', '#7986cb',
    '#64b5f6', '#4fc3f7', '#4dd0e1', '#4db6ac', '#81c784',
    '#aed581', '#dce775', '#ffd54f', '#ffb74d', '#ff8a65'];
  var disp = (name || '').trim() || '?';
  var h = 0;
  for (var i = 0; i < disp.length; i++) h = (h * 31 + disp.charCodeAt(i)) >>> 0;
  return '<span class="tel-avatar" style="width:' + size + 'px;height:' + size +
    'px;font-size:' + Math.round(size * 0.42) + 'px;background:' + palette[h % palette.length] + '">' +
    telEsc(disp.charAt(0).toUpperCase()) + '</span>';
}

function telPeerTitle(peer) {
  return peer.self ? telT('saved_messages') : (peer.title || peer.username || '');
}

function telPeerAvatar(peer, size) {
  if (!peer.self) return telAvatar(peer.title, size, peer.thumb);
  return '<span class="tel-avatar tel-avatar-saved" aria-hidden="true" style="width:' +
    size + 'px;height:' + size + 'px">' + icon('bookmark') + '</span>';
}

// ------------------------------------------------------------------- api -----

function telPost(body) {
  return {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {})
  };
}

// The account belongs to this page. In-flight requests keep their original
// account even if another tab switches or this page is about to navigate.
var telPageAccount = typeof location === 'undefined' ? '' :
  (new URLSearchParams(location.search).get('telAccount') || '');

async function telFetch(url, opts, raw) {
  // A new login can reuse this page and account slot while a reply is in flight.
  var generation = telState.sessionGeneration;
  if (telPageAccount && telPageAccount !== 'primary') {
    var headers = new Headers(opts && opts.headers);
    headers.set('X-Tel-Account', telPageAccount);
    opts = Object.assign({}, opts, { headers: headers });
  }
  var r = await fetch(url, opts);
  if (!raw && !r.ok) throw new Error('http ' + r.status);
  var result = raw ? r : await r.json();
  if (generation !== telState.sessionGeneration) {
    if (raw && r.body) r.body.cancel().catch(function () {});
    var stale = new Error('Session changed');
    stale.name = 'AbortError';
    throw stale;
  }
  return result;
}

// telReason translates a failure. tel_err_generic means the backend did not
// recognise the error, so the raw text is shown instead of a useless sentence.
function telReason(r, fallbackKey) {
  if (r && r.reason && r.reason !== 'tel_err_generic') {
    var txt = telT(r.reason);
    if (txt !== r.reason) return txt;
  }
  if (r && r.error) return r.error;
  return telT(fallbackKey || 'tel_err_generic');
}

// telHistAbort cancels the history fetch still in flight, if any.
//
// One tunnel carries one request at a time, so a fetch nobody is waiting for
// blocks the one they are: four taps means four pages of messages queued
// ahead of the channel actually on screen. The abort cancels the backend
// context too, which abandons the RPC rather than ignoring its answer.
var telHistCtl = null;

function telHistAbort() {
  if (telHistCtl) {
    try { telHistCtl.abort(); } catch (e) { }
    telHistCtl = null;
  }
}

// telCallQuiet is for calls the user did not ask for -- counters, read marks,
// warming the cache. A lost link must not put a banner in front of someone who
// is reading or typing: the shield already says it, the reconnect is already
// running, and the message they were sending goes through anyway. Raising it
// here showed "not connected" over a connection that was about to work.
async function telCallQuiet(url, body, signal) {
  var had = telState.error;
  var r = await telCall(url, body, undefined, signal);
  if (!r) telState.error = had;
  return r;
}

// telCall wraps every backend call: translated error, null on failure.
async function telCall(url, body, fallbackKey, signal) {
  try {
    var opts = body === undefined ? undefined : telPost(body);
    if (signal) opts = Object.assign({}, opts || {}, { signal: signal });
    var r = await telFetch(url, opts);
    if (r && r.ok) return r;
    telState.error = telReason(r, fallbackKey);
    // The reason as a key, for code that acts on it (the text is for people).
    telState.errorKey = (r && r.reason) || '';
    // NOT a sign-out. authorized means "this account is signed in to
    // Telegram", which a dropped tunnel says nothing about: clearing it here
    // dropped the whole section back to the login screen on any transient
    // failure, which is what made a reload look like the cache and the account
    // had been wiped. The red shield is the only thing a lost link changes.
  } catch (e) {
    // An abort is this code's own doing, not a failure to report.
    if (e && e.name === 'AbortError') return null;
    telState.error = telT(fallbackKey || 'tel_err_generic');
  }
  return null;
}

// telOp runs one user-initiated call with the progress label and a guaranteed
// unlock. One tunnel, so a second operation is refused rather than queued.
// telSteps declares that the action about to run takes more than one round
// trip, so each can say which it is -- otherwise one "send" reads as two or
// three unrelated progress bars.
//
// The total may grow: a send only learns whether it needs the fallback
// read-back once it answers. Still better than leaving the user to count bars.
function telSteps(total, title) {
  telState.stepNo = 0;
  telState.stepTotal = total > 1 ? total : 0;
  telState.opTitle = title || '';
}

function telStepsMore(total) {
  if (telState.stepTotal && total > telState.stepTotal) telState.stepTotal = total;
}

// telStepAdvance counts a round trip that happens INSIDE an operation rather
// than as its own telOp. The bar is redrawn per request, not per operation, so
// a second fetch within one op is a second bar to the user and has to be
// numbered like one.
function telStepAdvance() {
  if (telState.stepTotal) {
    telState.stepNo++;
    telPaintProgress();
  }
}

function telStepsDone() {
  telState.stepNo = 0;
  telState.stepTotal = 0;
  telState.opTitle = '';
}

async function telOp(label, fn) {
  if (telState.busy || telState.bg) return null;
  telAdAbort();
  telState.busy = true;
  telState.busyLabel = label || 'tel_working';
  // One step of the declared plan, counted as it starts.
  if (telState.stepTotal) telState.stepNo++;
  telState.error = '';
  telRender();
  try {
    return await fn();
  } finally {
    telState.busy = false;
    telState.busyLabel = '';
    telRender();
    telReleaseIdle();
  }
}

// telBgOp is the same for a background refresh, disabling nothing.
async function telBgOp(label, fn) {
  if (telState.busy || telState.bg) return null;
  telAdAbort();
  if (telState.stepTotal) telState.stepNo++;
  telState.bg = true;
  telState.bgLabel = label || 'tel_checking_new';
  telPaintProgress();
  try {
    return await fn();
  } finally {
    telState.bg = false;
    telState.bgLabel = '';
    telPaintProgress();
    telReleaseIdle();
  }
}

// A user action that finds the tunnel busy parks here instead of being
// dropped.
var telIdleWaiters = [];

function telWhenIdle() {
  // Optional reads give way to an explicit action.
  telAbortStats();
  telAboutAbort();
  if (!telState.busy && !telState.bg) return Promise.resolve();
  return new Promise(function (resolve) { telIdleWaiters.push(resolve); });
}

function telReleaseIdle() {
  var waiting = telIdleWaiters;
  telIdleWaiters = [];
  waiting.forEach(function (resolve) { resolve(); });
}

// ----------------------------------------------------------- alerts ---------
// Rings and notifies while the page is open. A closed app is the backend
// watcher's job — nothing here runs then.

function telRequestNotifyPermission() {
  try {
    if (typeof Notification !== 'undefined' && Notification.permission === 'default') {
      Notification.requestPermission();
    }
  } catch (e) { }
}

function telSoundOff() {
  try { return localStorage.getItem('telSoundOff') === '1'; } catch (e) { return false; }
}

function telToggleSound() {
  try { localStorage.setItem('telSoundOff', telSoundOff() ? '0' : '1'); } catch (e) { }
  showToast(telT(telSoundOff() ? 'tel_sound_off' : 'tel_sound_on'));
  telRender();
}
window.telToggleSound = telToggleSound;

function telBeep() {
  if (telSoundOff()) return;
  try {
    var Ctx = window.AudioContext || window.webkitAudioContext;
    if (!Ctx) return;
    var ac = new Ctx();
    var o = ac.createOscillator(), g = ac.createGain();
    o.type = 'sine';
    o.frequency.value = 760;
    g.gain.value = 0.05;
    o.connect(g);
    g.connect(ac.destination);
    o.start();
    setTimeout(function () { o.stop(); ac.close(); }, 140);
  } catch (e) { }
}

// telNotifyNew announces messages the user is not already looking at.
function telNotifyNew(n, title) {
  if (n <= 0) return;
  var watching = telState.open && !document.hidden;
  telBeep();
  if (watching) return;
  try {
    if (typeof Notification !== 'undefined' && Notification.permission === 'granted') {
      new Notification(telT('tel_title'), {
        body: title
          ? telT('tel_new_from').replace('{name}', title)
          : telT('tel_new_messages').replace('{n}', n)
      });
    }
  } catch (e) { }
}

function telReady() {
  return !!(telState.info && telState.info.connected && telState.authorized);
}

// ----------------------------------------------- section open / close --------
// Each layer owns a history entry so back walks conversation → list → out.

var telHistoryPushed = false;
var telThreadPushed = false;
var telSuppressPopstate = 0;

function openTel(adopt) {
  document.documentElement.classList.add('tel-section');
  telState.open = true;
  if (adopt) {
    telHistoryPushed = true;
  } else if (!telHistoryPushed) {
    try { history.pushState({ view: 'telSection' }, ''); telHistoryPushed = true; } catch (e) { }
  }
  // First visit explains itself before asking for anything.
  if (!telIntroSeen()) telState.showIntro = true;
  telRender();
  telStartTimers();
  telRequestNotifyPermission();
  // Before anything that touches the link, and NOT awaited: the cached list
  // needs no tunnel, and behind telRefreshInfo()'s auth check a reload would
  // sit on "fetching…" for a round trip before showing conversations already
  // on disk. Authorization does not gate it either -- an unauthorized account
  // has nothing cached to show.
  telPrimeFromCache();
  telRefreshInfo().then(function () {
    // The cache does not need a tunnel, so the list is shown on being signed
    // in alone -- not on being connected, and not instead of connecting.
    // Gating this on the link is what made a reload show an empty section
    // while the tunnel was coming back up, as if the conversations had been
    // wiped; they are on disk, sealed, and already ours.
    if (telState.authorized) telPrimeFromCache();
    if (telState.info && telState.info.connecting) telFollowConnect();
    else if (!telReady()) telAutoCheckServers();
  });
}

function telTeardown() {
  telClearAttachments();
  telStopTimers();
  telState.open = false;
  telPresenceTick();
  telClearUpload();
  telState.peer = null;
  document.documentElement.classList.remove('tel-section');
  document.documentElement.classList.remove('tel-thread');
  document.documentElement.classList.remove('tel-search-open');
  var app = document.getElementById('app'); if (app) app.classList.remove('chat-open');
  telCloseSheet();
  var sb = document.getElementById('telSidebar'); if (sb) sb.innerHTML = '';
  var pane = document.getElementById('telPane'); if (pane) pane.innerHTML = '';
}

// telCloseForNav tears down for a nav switch without the history unwind, and
// reports whether an entry is left for the next section to adopt.
window.telCloseForNav = function () {
  var had = telHistoryPushed || telThreadPushed;
  telHistoryPushed = false;
  telThreadPushed = false;
  telTeardown();
  return had;
};

function closeTel() {
  var steps = (telHistoryPushed ? 1 : 0) + (telThreadPushed ? 1 : 0);
  telHistoryPushed = false;
  telThreadPushed = false;
  telTeardown();
  if (steps > 0) {
    telSuppressPopstate += steps;
    try { history.go(-steps); } catch (e) { }
  }
}

window.addEventListener('popstate', function () {
  if (telSuppressPopstate > 0) { telSuppressPopstate--; return; }
  if (telThreadPushed) {
    telThreadPushed = false;
    telShowList();
    return;
  }
  if (telHistoryPushed) {
    telHistoryPushed = false;
    telTeardown();
  }
});

window.openTel = openTel;
window.closeTel = closeTel;

// ------------------------------------------------------------ onboarding -----
// Shown once, and from the ⋮ menu after that.

function telIntroSeen() {
  try { return localStorage.getItem('tel_intro_seen') === '1'; } catch (e) { return false; }
}

function telDismissIntro() {
  try { localStorage.setItem('tel_intro_seen', '1'); } catch (e) { }
  // Also on the backend: Android starts on a new port each launch, and the
  // page's own storage goes with the port.
  try {
    fetch('/api/settings', telPost({ telIntroSeen: true })).catch(function () { });
  } catch (e) { }
  telState.showIntro = false;
  telRender();
  telRefreshInfo();
}
window.telDismissIntro = telDismissIntro;

// telIntroRead takes the backend's word that the intro was read, which may
// arrive after the section has opened.
function telIntroRead() {
  try { localStorage.setItem('tel_intro_seen', '1'); } catch (e) { }
  if (!telState.showIntro) return;
  telState.showIntro = false;
  if (telState.open) telRender();
}
window.telIntroRead = telIntroRead;

function telShowIntro() { telState.showIntro = true; telRender(); }
window.telShowIntro = telShowIntro;

// TEL_INTRO_CARDS: one row each, icon + title + body, from i18n.
var TEL_INTRO_CARDS = [
  { icon: 'navTel', key: 'what' },
  { icon: 'heart', key: 'why' },
  { icon: 'antenna', key: 'how' },
  { icon: 'link', key: 'need' },
  { icon: 'shield', key: 'safe' },
  { icon: 'clock', key: 'slow' }
];

function telRenderIntro() {
  var html = '<div class="tel-intro-screen">' +
    '<div class="tel-intro-hero">' + icon('navTel') +
    '<h3 dir="auto">' + telEsc(telT('tel_intro_title')) + '</h3>' +
    '<p dir="auto">' + telEsc(telT('tel_intro_lead')) + '</p></div>';
  TEL_INTRO_CARDS.forEach(function (c) {
    html += '<div class="tel-intro-card">' +
      '<span class="tel-intro-ic">' + icon(c.icon) + '</span>' +
      '<span class="tel-intro-text"><b dir="auto">' + telEsc(telT('tel_intro_' + c.key + '_t')) + '</b>' +
      '<span dir="auto">' + telEsc(telT('tel_intro_' + c.key + '_b')) + '</span></span></div>';
  });
  html += '<button type="button" class="tel-btn tel-btn-primary" onclick="telDismissIntro()">' +
    telEsc(telT('tel_intro_ok')) + '</button>' +
    '</div>';
  return html;
}

// ------------------------------------------------------------- connection ----

async function telRefreshInfo() {
  try {
    telState.info = await telFetch('/api/tel/info');
    if (telState.info.reason) telState.error = telT(telState.info.reason);
  } catch (e) {
    if (e && e.name === 'AbortError') return;
    // The backend is gone (restarted, or still starting). Keeping the last
    // answer would leave the page on a screen whose connection no longer
    // exists, where every button fails with "not connected".
    telState.error = telT('tel_err_backend');
    if (telState.info) {
      telState.info = Object.assign({}, telState.info, { connected: false, connecting: false });
    }
  }
  // A fresh page paints from the stored answer straight away. Waiting for
  // the auth check first kept a second tab on "fetching…" for a whole round
  // trip, with the conversations already on disk; the check still runs, and
  // repaints if Telegram says otherwise.
  if (telState.info && telState.info.connected) {
    if (telState.info.hasSession && !telState.authorized) {
      telState.authorized = true;
      telRender();
    }
    await telAuthStatus();
  }
  // hasSession is the backend's PERSISTED answer to "has Telegram confirmed
  // this session?", so it is what a freshly loaded page has to go on: nothing
  // is remembered in telState yet. Only clearing it here, never setting it,
  // meant every reload started out signed-out until the tunnel came back --
  // which is what put the phone-number screen in front of a signed-in user and
  // made the cached conversations look as if they had been wiped.
  else telState.authorized = !!(telState.info && telState.info.hasSession);
  // With a stored session the last known answer stands: the connection being
  // down says nothing about whether the account is signed in, and clearing it
  // here is what put the phone-number screen in front of a signed-in user.
  // A code hash belongs to the connection that issued it: signing in with one
  // from a dead connection is rejected as an invalid code.
  if (!telState.info || !telState.info.connected) telClearLoginStep();
  telRender();
  telAutoResume();
}

// telAutoResume rebuilds a connection that dropped on its own.
//
// Reconnecting costs about three queries -- two handshake fragments and the
// tunnel OPEN -- and reuses the stored auth key. That is less than fetching a
// single chat, so the first attempts come straight away rather than being
// rationed: a blip should heal before the user notices it. Only once it is
// clearly not a blip does it drop to a slow poll, which is what stops a server
// that is genuinely down from being hammered.
var TEL_RESUME_FAST_TRIES = 3;
var TEL_RESUME_FAST_MS = 1000;
var TEL_RESUME_SLOW_MS = 10000;
var telResumeAfter = 0;
var telResumeTries = 0;

function telAutoResume() {
  var info = telState.info || {};
  // Connected again: the next drop starts from scratch rather than serving out
  // a wait earned by an earlier failure.
  if (info.connected) { telResumeAfter = 0; telResumeTries = 0; return; }
  if (!info.resumeServer || info.connecting) return;
  if (telState.busy || telState.cancelled || telState.cancelling) return;
  var now = Date.now();
  if (now < telResumeAfter) return;
  telResumeTries++;
  telResumeAfter = now +
    (telResumeTries < TEL_RESUME_FAST_TRIES ? TEL_RESUME_FAST_MS : TEL_RESUME_SLOW_MS);
  telResume();
}

// telClearLoginStep drops the half-finished sign-in, which only means anything
// on the connection that started it.
function telClearLoginStep() {
  telState.codeHash = '';
  telState.codeVia = '';
  telState.codeEmail = '';
  telState.emailSent = '';
  telState.needPassword = false;
  telState.passwordHint = '';
}

async function telAuthStatus() {
  try {
    var r = await telFetch('/api/tel/auth', telPost({ action: 'status' }));
    if (r.ok) { telState.authorized = !!r.authorized; telState.user = r.user || null; }
  } catch (e) { /* keep the last known state */ }
}

// Connect answers immediately and the work runs on the backend; /api/tel/info
// is followed until it settles.
async function telConnect(serverKey, attempt) {
  if (telState.busy && !attempt) return;
  // A running connect is not restarted by a second click.
  if (!attempt && telState.info && telState.info.connecting) return;
  telState.cancelled = false;
  telState.cancelling = false;
  telState.server = serverKey;
  telState.attempt = attempt || 1;
  await telOp('tel_connecting', async function () {
    // The UI language goes along, so Telegram's own texts (an ad's button)
    // come back in it.
    var r = await telCall('/api/tel/connect', { server: serverKey, lang: (typeof lang === 'string' ? lang : '') }, 'tel_err_connect');
    if (!r) return;
    await telRefreshInfo();
    telFollowConnect();
  });
}
window.telConnect = telConnect;

// telFollowConnect polls while a connect is in flight.
function telFollowConnect() {
  clearTimeout(telState.followTimer);
  if (!telState.open) return;
  telState.followTimer = setTimeout(async function () {
    await telRefreshInfo();
    if (telState.cancelled) {
      // Still winding down: keep watching until the backend lets go.
      if (telState.info && telState.info.connecting) { telFollowConnect(); return; }
      telState.cancelling = false;
      telRender();
      return;
    }
    if (telState.info && telState.info.connecting) { telFollowConnect(); return; }
    if (telState.info && telState.info.connected) {
      if (telReady() && !telState.loadedOnce) telLoadDialogs();
      return;
    }
    // Retry: on a bad link one failure says little.
    if (telState.error && telState.attempt < TEL_MAX_ATTEMPTS && telState.server) {
      setTimeout(function () {
        if (!telState.cancelled) telConnect(telState.server, telState.attempt + 1);
      }, 3000);
    }
  }, 2000);
}

// telCancelConnect gives up on an attempt, following until the backend
// confirms it has stopped.
async function telCancelConnect() {
  telState.cancelled = true;
  telState.cancelling = true;
  telState.attempt = 0;
  telRender();
  try { await telFetch('/api/tel/disconnect', telPost({})); } catch (e) { }
  telState.busy = false;
  await telRefreshInfo();
  if (telState.info && telState.info.connecting) { telFollowConnect(); return; }
  telState.cancelling = false;
  telRender();
}
window.telCancelConnect = telCancelConnect;

async function telDisconnect() {
  telClearAttachments();
  telCloseSheet();
  telState.cancelled = true;
  clearTimeout(telState.followTimer);
  try { await telFetch('/api/tel/disconnect', telPost({})); } catch (e) { }
  telState.authorized = false;
  telDropUploads();
  telState.peer = null;
  await telRefreshInfo();
}
window.telDisconnect = telDisconnect;

// telChangeServer drops the tunnel and returns to the picker, keeping the
// stored session.
async function telChangeServer() {
  // Same reasoning as telPickServer: only the half-finished login is bound to
  // the connection. The chats are the account's, so they survive and are there
  // the moment the new config connects.
  telState.codeHash = '';
  telState.codeVia = '';
  telState.codeEmail = '';
  telState.emailSent = '';
  telState.needPassword = false;
  await telDisconnect();
}
window.telChangeServer = telChangeServer;

// telRecheck re-reads every config's metadata; the tunnel bit otherwise only
// arrives with ordinary feed traffic.
async function telRecheck() {
  await telOp('tel_rechecking', async function () {
    try {
      // The endpoint answers with the refreshed info, so no second call.
      telState.info = await telFetch('/api/tel/recheck', telPost({}));
      telState.error = telState.info.reason ? telT(telState.info.reason) : '';
    } catch (e) {
      telState.error = telT('tel_err_generic');
    }
  });
}
window.telRecheck = telRecheck;

// telResetData clears everything derived from one account.
function telResetData() {
  telState.sessionGeneration = (telState.sessionGeneration || 0) + 1;
  Object.keys(telState.sep).forEach(function (key) { clearTimeout(telState.sep[key].timer); });
  telState.sep = {};
  telState.sepScroll = '';
  telState.reply = null;
  telState.search = '';
  telState.searchIn = '';
  telState.lastProgress = null;
  telState.opTitle = '';
  telClearAttachments();
  telCloseSheet();
  telState.dialogs = [];
  telState.blocked = {};
  telState.members = {};
  telState.membersFresh = {};
  telState.about = {};
  telState.aboutBusy = {};
  telState.aboutFailed = {};
  telState.threads = {};
  telState.cursor = null;
  telState.more = false;
  telState.total = 0;
  telState.loadedOnce = false;
  telDropUploads();
  telState.peer = null;
  telState.draft = '';
}

// --------------------------------------------------------------- login -------

async function telSaveCredentials() {
  var id = parseInt(((document.getElementById('telApiId') || {}).value || '').trim(), 10);
  var hash = ((document.getElementById('telApiHash') || {}).value || '').trim();
  if (!id || !hash) { telState.error = telT('tel_creds_required'); telRender(); return; }
  var info = telState.info || {};
  // Nothing typed: just close the editor. Saving was spending a round trip --
  // the local write is free, but the info refresh behind it checks the
  // authorization over the tunnel -- to store the values that were already
  // there, and showing a progress bar for it suggested something happened.
  if (id === (info.apiId | 0) && hash === (info.apiHash || '')) {
    telState.editCreds = false;
    telRender();
    return;
  }
  // The stored session belongs to the app that created it, so changing these
  // signs the account out. Said before the fact, not discovered afterwards.
  if (info.hasSession && !(await showConfirmDialog(telT('tel_creds_signout_confirm')))) return;
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/credentials', { apiId: id, apiHash: hash });
    if (!r) return;
    telState.editCreds = false;
    if (r.signedOut) {
      telState.authorized = false;
      telState.user = null;
      telResetData();
    }
    await telRefreshInfo();
  });
}
window.telSaveCredentials = telSaveCredentials;

// telUseDefaultCredentials drops the user's own key for the built-in one. Like
// any change of key, it signs the account out.
async function telUseDefaultCredentials() {
  var info = telState.info || {};
  if (info.hasSession && !(await showConfirmDialog(telT('tel_creds_signout_confirm')))) return;
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/credentials', { useDefault: true });
    if (!r) return;
    telState.editCreds = false;
    if (r.signedOut) {
      telState.authorized = false;
      telState.user = null;
      telResetData();
    }
    await telRefreshInfo();
  });
}
window.telUseDefaultCredentials = telUseDefaultCredentials;

function telEditCredentials() { telState.editCreds = true; telCloseSheet(); telRender(); }
function telCancelCreds() { telState.editCreds = false; telRender(); }
window.telEditCredentials = telEditCredentials;
window.telCancelCreds = telCancelCreds;

// TEL_DIAL_TOP opens the sign-in picker, likeliest first; every other region
// follows in alphabetical order.
var TEL_DIAL_TOP = ['ir', 'tr', 'ae', 'de', 'gb', 'us', 'ca', 'fr', 'nl', 'se', 'it', 'es',
  'ru', 'iq', 'af', 'az', 'am', 'ge', 'qa', 'om', 'au', 'my', 'in'];
var telCountryList = null;

// telCountries decodes TEL_COUNTRIES_B64 (telcountries.js) once: {id, code, en, fa}.
function telCountries() {
  if (telCountryList) return telCountryList;
  var bin = atob(typeof TEL_COUNTRIES_B64 === 'string' ? TEL_COUNTRIES_B64 : '');
  var bytes = new Uint8Array(bin.length);
  for (var i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  telCountryList = new TextDecoder().decode(bytes).split('\n').map(function (line) {
    var f = line.split('\t');
    return { id: f[0], code: '+' + f[1], en: f[2], fa: f[3] };
  }).filter(function (c) { return c.id && c.fa; });
  return telCountryList;
}

function telCountryName(c) { return (typeof lang !== 'undefined' && lang === 'fa') ? c.fa : c.en; }

// telDialCountry is the picked region; telState.dial holds its id, since one
// code can belong to several (+1, +7).
function telDialCountry() {
  var all = telCountries();
  var find = function (id) {
    for (var i = 0; i < all.length; i++) if (all[i].id === id) return all[i];
    return null;
  };
  return find(telState.dial) || find(TEL_DIAL_TOP[0]) || { id: '', code: '+' };
}

// telDialSelectHTML is the picker: the likeliest regions, then the rest by name.
function telDialSelectHTML() {
  var picked = telDialCountry().id, byId = {}, rest = [];
  telCountries().forEach(function (c) { byId[c.id] = c; if (TEL_DIAL_TOP.indexOf(c.id) < 0) rest.push(c); });
  var col = typeof lang !== 'undefined' && lang === 'fa' ? 'fa' : 'en';
  rest.sort(function (a, b) { return telCountryName(a).localeCompare(telCountryName(b), col); });
  var opt = function (c) {
    return '<option value="' + telAttrQ(c.id) + '"' + (c.id === picked ? ' selected' : '') +
      '>' + telEsc(telCountryName(c)) + ' (' + telEsc(c.code) + ')</option>';
  };
  var html = '<select id="telDial" class="tel-input tel-dial" dir="ltr" onchange="telOnDialChange(this.value)">';
  TEL_DIAL_TOP.forEach(function (id) { if (byId[id]) html += opt(byId[id]); });
  html += '<option disabled>──────────</option>';
  rest.forEach(function (c) { html += opt(c); });
  return html + '</select>';
}

function telDialCode() { return telDialCountry().code; }

function telOnDialChange(v) {
  telState.dial = v;
  var el = document.getElementById('telPhone');
  if (el) el.focus();
}
window.telOnDialChange = telOnDialChange;

// telFullPhone prefixes the dial code, leaving a full international number.
function telFullPhone() {
  var el = document.getElementById('telPhone');
  var typed = (el ? el.value : '') || telState.phone || '';
  var n = typed.replace(/[^0-9+]/g, '');
  if (n.indexOf('+') === 0) return n;
  return telDialCode() + n.replace(/^0+/, '');
}

async function telSendCode() {
  var phone = telFullPhone();
  if (!phone || phone === telDialCode()) { telState.error = telT('tel_err_phone_invalid'); telRender(); return; }
  telState.phone = phone;   // remembered, so a failure never clears the field
  await telOp('tel_sending_code', async function () {
    var r = await telCall('/api/tel/auth', { action: 'code', phone: phone }, 'tel_err_code');
    if (r) await telTakeCode(r);
  });
}

// telTakeCode records where Telegram sent the code. done: Telegram signed the
// session in without one.
async function telTakeCode(r) {
  if (r.done) { await telSignedIn(); return; }
  if (!r.codeHash) return;
  telState.codeHash = r.codeHash;
  telState.codeVia = r.via || '';
  telState.codeEmail = r.emailPattern || '';
  telState.emailSent = '';
}

// telSignedIn starts the new account clean, whatever a late answer for the
// previous one left behind.
async function telSignedIn() {
  telState.codeHash = '';
  telState.codeVia = '';
  telState.codeEmail = '';
  telState.emailSent = '';
  telState.needPassword = false;
  telResetData();
  await telRefreshInfo();
  if (telReady()) telLoadDialogs();
}
window.telSendCode = telSendCode;

// telResendCode asks for the code again; its new hash replaces ours, since a
// stale hash is rejected as an invalid code.
async function telResendCode() {
  await telOp('tel_sending_code', async function () {
    var r = await telCall('/api/tel/auth',
      { action: 'resend', phone: telState.phone, codeHash: telState.codeHash }, 'tel_err_code');
    if (r) await telTakeCode(r);
  });
}
window.telResendCode = telResendCode;

// telEditPhone goes back to the number field, keeping what was typed. Local
// only: the code already sent simply expires, which costs no query.
function telEditPhone() {
  if (telState.busy) return;
  telState.codeHash = '';
  telState.codeVia = '';
  telState.codeEmail = '';
  telState.emailSent = '';
  telState.error = '';
  telRender();
}
window.telEditPhone = telEditPhone;

async function telSignIn() {
  var code = ((document.getElementById('telCode') || {}).value || '').trim();
  if (!code) return;
  await telOp('tel_signing_in', async function () {
    var payload = {
      action: 'signin', phone: telState.phone, code: code, codeHash: telState.codeHash,
      via: telState.codeVia
    };
    try {
      var r = await telFetch('/api/tel/auth', telPost(payload));
      // A 2FA account needs the password step next; that is not a failure.
      if (r.needPassword) {
        telState.needPassword = true;
        telState.passwordHint = r.hint || '';
        return;
      }
      if (!r.ok) { telState.error = telReason(r, 'tel_err_signin'); return; }
    } catch (e) {
      telState.error = telT('tel_err_signin');
      return;
    }
    await telSignedIn();
  });
}
window.telSignIn = telSignIn;

// telSetupEmail answers "setupemail": Telegram sent no code and wants a login
// email first. It sends a code to the address given, to prove it is theirs.
async function telSetupEmail() {
  var email = ((document.getElementById('telEmail') || {}).value || '').trim();
  if (!email || email.indexOf('@') < 1) { telState.error = telT('tel_err_email_invalid'); telRender(); return; }
  await telOp('tel_sending_code', async function () {
    var r = await telCall('/api/tel/auth', {
      action: 'emailsetup', phone: telState.phone, codeHash: telState.codeHash, email: email
    }, 'tel_err_code');
    if (r) telState.emailSent = r.emailPattern || email;
  });
}
window.telSetupEmail = telSetupEmail;

// telVerifyEmail checks the setup code; Telegram then sends the login code
// itself, usually to that same email.
async function telVerifyEmail() {
  var code = ((document.getElementById('telEmailCode') || {}).value || '').trim();
  if (!code) return;
  await telOp('tel_signing_in', async function () {
    var r = await telCall('/api/tel/auth', {
      action: 'emailverify', phone: telState.phone, codeHash: telState.codeHash, code: code
    }, 'tel_err_signin');
    if (r) await telTakeCode(r);
  });
}
window.telVerifyEmail = telVerifyEmail;

// telChangeEmail goes back to the address field. Local only.
function telChangeEmail() {
  if (telState.busy) return;
  telState.emailSent = '';
  telState.error = '';
  telRender();
}
window.telChangeEmail = telChangeEmail;

async function telSignInPassword() {
  var pw = (document.getElementById('telPassword') || {}).value || '';
  if (!pw) return;
  await telOp('tel_signing_in', async function () {
    var r = await telCall('/api/tel/auth', { action: 'password', password: pw }, 'tel_err_signin');
    if (!r) return;
    await telSignedIn();
  });
}
window.telSignInPassword = telSignInPassword;

async function telLogout() {
  telCloseSheet();
  // Not confirm(): iOS WKWebView has no UI delegate, so it returns false
  // without showing anything and the button would do nothing.
  if (!(await showConfirmDialog(telT('tel_logout_confirm')))) return;
  // Deliberately NOT inside telOp: telOp does nothing while another operation
  // holds the link, which would make "log out" during a fetch a no-op with
  // nothing on screen to say so. Signing out must always be possible, so it
  // takes no lock and waits for nobody.
  //
  // The account leaving this device is what matters: say so at once, abandon
  // whatever is in flight, and wipe over loopback -- no DNS link needed.
  telHistAbort();
  if (telState.info) telState.info.hasSession = false;
  telState.authorized = false;
  telState.user = null;
  telState.codeHash = '';
  telState.codeVia = '';
  telState.codeEmail = '';
  telState.emailSent = '';
  telState.needPassword = false;
  telResetData();
  telRender();
  try { await telFetch('/api/tel/auth', telPost({ action: 'logout' })); } catch (e) { }
  await telRefreshInfo();
}
window.telLogout = telLogout;

// ------------------------------------------------------------- dialogs -------

// telPrimeFromCache shows the conversations already on disk.
//
// Deliberately outside telOp: that lock exists to keep two things off the one
// tunnel, and this touches no tunnel at all. Taking it meant a connect in
// progress swallowed the load and the user stared at an empty list until the
// link came up -- the thing that looked like the cache had been wiped.
async function telPrimeFromCache() {
  telLoadBlocked();
  if (telState.loadedOnce || telState.dialogs.length) return;
  var r = null;
  try {
    r = await telFetch('/api/tel/dialogs?cacheOnly=1&limit=' + TEL_DIALOG_PAGE);
  } catch (e) { return; }
  // An empty cache is not an error worth showing: the live load will fill it.
  if (!r || !r.ok || !r.page) return;
  if (telState.loadedOnce || telState.dialogs.length) return;
  // The cached answer carries Telegram's own total and a cursor, so the list
  // knows whether there is more and where it continues -- which is what puts
  // the "load more chats" button on screen. Nothing is fetched here: the rest
  // of the list costs a page of DNS queries each and is the user's to ask for.
  telApplyPage(r.page, true, true);
}
window.telPrimeFromCache = telPrimeFromCache;

// --------------------------------------------------- new-messages line -------
// Landing on the newest message is the worst place to open a conversation
// with unread posts: the user sees the end of a run with no way to tell where
// it started. The feed draws a line for this, and so does every Telegram
// client.
//
// The boundary is Telegram's own read mark (readInbox), not a local guess, so
// the line falls where it does on the phone.

// telSepFor is the message id the line sits after in this conversation, or 0.
function telSepFor(key) {
  var s = telState.sep[key];
  return s ? s.id : 0;
}

// telSepPin fixes the line at id and asks for one scroll to it.
//
// First pin wins until the sticky window runs out. A conversation that keeps
// receiving while it is open would otherwise walk the line forwards message by
// message, which both re-scrolls the reader and quietly redefines "new" as
// "the last one".
function telSepPin(key, id) {
  if (!id || !key) return;
  if (telState.sep[key]) return;
  telState.sep[key] = { id: id };
  telState.sepScroll = key;
  telSepArmCommit(key);
}

// telSepArmCommit drops the line once the sticky window is over, and renders so
// it actually disappears rather than waiting for the next refresh.
function telSepArmCommit(key) {
  var s = telState.sep[key];
  if (!s || s.timer) return;
  s.timer = setTimeout(function () {
    delete telState.sep[key];
    if (telState.sepScroll === key) telState.sepScroll = '';
    telRender();
  }, TEL_SEP_STICKY_MS);
}

// telSepFromUnread places the line from a count when the read mark is missing
// -- a row cached before the mark was carried, say.
//
// Counts incoming messages back from the newest: Telegram's unread count is
// exactly how many of those sit after the mark. Gives up rather than guessing
// when that many are not loaded; a line in the wrong place is worse than none.
function telSepFromUnread(th, n) {
  if (!n || !th || !th.msgs.length) return 0;
  var seen = 0;
  for (var i = th.msgs.length - 1; i >= 0; i--) {
    var m = th.msgs[i];
    if (m.out || m.service) continue;
    seen++;
    if (seen === n) return m.id - 1;
  }
  return 0;
}

// telScrollToSep puts the line at the top of the view. Returns false when it is
// not on screen, so the caller can keep the intent for a later render.
function telScrollToSep() {
  var el = document.getElementById('telNewSep');
  if (!el) return false;
  // Instant, not smooth: a smooth scroll janks the Android WebView compositor,
  // and the next render would interrupt the animation anyway.
  el.scrollIntoView({ block: 'start' });
  return true;
}

// telScrollToMsg puts one message on screen and flashes it. Returns false when
// that message is not loaded, so the caller can decide whether to go and get
// it -- over DNS that is a real cost, never something to do speculatively.
function telScrollToMsg(id) {
  var el = document.querySelector('#telMsgs .tel-msg[data-mid="' + (id | 0) + '"]');
  if (!el) return false;
  // Instant, not smooth: a long smooth scroll eats the highlight before it
  // arrives, and the animation janks the Android WebView compositor.
  el.scrollIntoView({ block: 'center' });
  el.classList.remove('tel-msg-flash');
  void el.offsetWidth; // restart the animation when the same message is hit twice
  el.classList.add('tel-msg-flash');
  return true;
}
window.telScrollToMsg = telScrollToMsg;

// telJumpToMsg goes to a message in the open conversation, fetching back
// towards it if it is not loaded yet.
//
// Bounded on purpose: each page back is a round trip over DNS, so a quote
// pointing years up a channel gives up rather than walking there for minutes.
async function telJumpToMsg(id) {
  if (!id || !telState.peer) return;
  if (telScrollToMsg(id)) return;
  var key = telPeerKey(telState.peer);
  for (var i = 0; i < TEL_JUMP_MAX_PAGES; i++) {
    var th = telThread(key);
    // Already older than the target and still not found: it was deleted, or
    // it lives in another conversation.
    if (th.msgs.length && th.msgs[0].id <= id) break;
    if (!th.more && th.fetched && th.msgs.length) break;
    await telThreadFetchOlder();
    if (telPeerKey(telState.peer) !== key) return; // the user moved on
    if (telScrollToMsg(id)) return;
  }
  telState.error = telT('tel_err_msg_not_found');
  telRender();
}
window.telJumpToMsg = telJumpToMsg;

// telJoinChannel subscribes to a channel being read through a link.
//
// Separate from opening it on purpose: following a link must never sign the
// user up to anything, so this only ever runs from the menu item they chose.
async function telJoinChannel(key) {
  var d = telDialogFor(key);
  if (!d) return;
  // Taken behind whatever runs (a refresh, the info sheet's read), not
  // dropped: telOp alone refuses while anything is in flight.
  await telWhenIdle();
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/join', { peer: d.peer }, 'tel_err_generic');
    if (!r) return;
    d.visiting = false;
  });
  telRender();
  // The list Telegram keeps is the real one; ours was a placeholder.
  telRefreshDialogs(true);
}
window.telJoinChannel = telJoinChannel;

// User actions take precedence over optional counter refreshes.
var telStatsCtl = null;
function telAbortStats() {
  if (telStatsCtl) telStatsCtl.abort();
}

// telRefreshStats brings view and reaction counts on screen up to date.
//
// History only ever answers with messages, so a post read in its first minute
// would keep the counts it had then for ever: no reactions, a handful of
// views. This asks for the counters alone -- no message bodies cross the link
// -- so a whole screen costs a fraction of re-reading the page.
async function telRefreshStats(key, peer) {
  if (telFileTransfer() || telStatsCtl) return;
  var th = telThread(key);
  var ids = telStatsWanted(th);
  if (!ids.length) return;
  // Views and reactions are two Telegram methods and therefore two round
  // trips. Asked separately so each draws its own bar under its own name:
  // as one request they produced two identical bars and the second looked
  // like the first had restarted.
  var wants = [];
  if (peer.kind === 'channel' || peer.kind === 'forum') {
    wants.push({ what: 'views', label: 'tel_updating_views' });
  }
  wants.push({ what: 'reactions', label: 'tel_updating_reactions' });
  telStepsMore(telState.stepNo + wants.length);

  var stats = [];
  for (var w = 0; w < wants.length; w++) {
    // In the background: it still holds the tunnel and draws its bar, but it
    // is never something the user asked for, so it must not disable the
    // composer or rebuild the page under someone typing. A send waits for it.
    if (telFileTransfer()) return;
    var ctl = telStatsCtl = new AbortController();
    var part;
    try {
      part = await telBgOp(wants[w].label, function () {
        return telCallQuiet('/api/tel/stats', { peer: peer, ids: ids, what: wants[w].what }, ctl.signal);
      });
    } finally {
      if (telStatsCtl === ctl) telStatsCtl = null;
    }
    if (ctl.signal.aborted) return;
    if (part && part.stats) stats = stats.concat(part.stats);
    // The conversation may have been left behind between the two.
    if (telPeerKey(telState.peer) !== key) return;
  }
  var r = { stats: stats };
  if (!r.stats.length) return;
  // The user may have moved on while this was in flight.
  if (telPeerKey(telState.peer) !== key) return;
  var now = Date.now();
  if (!th.statsAt) th.statsAt = {};
  ids.forEach(function (id) { th.statsAt[id] = now; });
  var byID = {};
  r.stats.forEach(function (s) { byID[s.id] = Object.assign(byID[s.id] || {}, s); });
  var changed = false;
  th.msgs.forEach(function (m) {
    var s = byID[m.id];
    if (!s) return;
    // A missing count is Telegram declining to say, not a drop to zero.
    if (s.views && s.views > (m.views || 0)) { m.views = s.views; changed = true; }
    if (Array.isArray(s.reactions) && JSON.stringify(s.reactions) !== JSON.stringify(m.reactions || [])) {
      m.reactions = s.reactions;
      changed = true;
    }
  });
  if (changed) telRender();
}
window.telRefreshStats = telRefreshStats;

// telStatsWanted picks which messages to ask about: the ones ON SCREEN, minus
// any asked about recently.
//
// The counters belong to what the reader is looking at. Asking about every
// message ever loaded made one refresh cost more than fetching the messages
// had, and asking again about a post scrolled past twice in ten seconds spent
// the link on numbers that could not have moved.
function telStatsWanted(th) {
  var now = Date.now();
  var fresh = th.statsAt || {};
  var visible = telVisibleMsgIDs();
  var pool = visible.length ? visible : th.msgs.map(function (m) { return m.id; });
  var out = [];
  for (var i = pool.length - 1; i >= 0 && out.length < TEL_STATS_MAX; i--) {
    var id = pool[i];
    if (!id || id <= 0) continue;
    if (fresh[id] && now - fresh[id] < TEL_STATS_MIN_MS) continue;
    out.push(id);
  }
  return out.reverse();
}

// telVisibleMsgIDs lists the messages inside the scroller's viewport.
function telVisibleMsgIDs() {
  var box = document.getElementById('telMsgs');
  if (!box) return [];
  var top = box.getBoundingClientRect().top, bottom = top + box.clientHeight;
  // A long caption may be the only part of an album still in view.
  var out = new Set();
  box.querySelectorAll('.tel-msg[data-mid], [data-caption-mid]').forEach(function (el) {
    var r = el.getBoundingClientRect();
    if (r.bottom < top || r.top > bottom) return; // fully off screen
    var id = Number(el.dataset.mid || el.dataset.captionMid);
    if (id > 0) out.add(id);
  });
  return Array.from(out);
}

// telStatsOnScroll asks about whatever scrolling brought into view, once it
// stops. Bounded by the same ten-second rule, so a reader moving up and down a
// channel does not turn the link into a counter feed.
var telStatsScrollTimer = 0;

function telStatsOnScroll() {
  clearTimeout(telStatsScrollTimer);
  telStatsScrollTimer = setTimeout(function () {
    var peer = telState.peer;
    if (!peer || telState.busy || telState.bg) return;
    if (!telReady()) return;
    var key = telPeerKey(peer);
    var th = telThread(key);
    if (telRefreshLegacyAlbumPage(th, peer)) return;
    if (!telStatsWanted(th).length) return;
    telRefreshStats(key, peer);
  }, TEL_STATS_SCROLL_MS);
}
window.telStatsOnScroll = telStatsOnScroll;

function telRefreshLegacyAlbumPage(th, peer) {
  if (!th.fetched || telFileTransfer() || (telState.searchIn === 'thread' && telState.search)) return false;
  var visible = new Set(telVisibleMsgIDs());
  var checked = th.albumMetadataChecked;
  var index = th.msgs.findIndex(function (m) {
    return visible.has(m.id) && telNeedsAlbumMetadata(m) && !(checked && checked.has(m.id));
  });
  if (index < 0) return false;
  // Old local pages do not carry group IDs. Read one page around the visible
  // message, including enough neighbors to cover albums split by pagination.
  var targetID = th.msgs[index].id;
  var last = Math.min(index + TEL_HISTORY_PAGE - 1, th.msgs.length - 1);
  while (last > index && th.msgs[last].id >= TEL_PENDING_BASE) last--;
  var limit = 2 * TEL_HISTORY_PAGE;
  var key = telPeerKey(peer);
  var upper = th.msgs[last].id + 1;
  telBgOp('tel_loading_messages', async function () {
    // Like counters, this optional history read yields to user actions.
    var ctl = telStatsCtl = telHistCtl = new AbortController();
    try {
      var r = await telCallQuiet(telHistoryQuery(peer, { offsetId: upper, limit: limit }), undefined, ctl.signal);
    } finally {
      if (telStatsCtl === ctl) telStatsCtl = null;
      if (telHistCtl === ctl) telHistCtl = null;
    }
    if (ctl.signal.aborted || !r || r.cached || telPeerKey(telState.peer) !== key) return;
    if (r.gone) { telDiscardDialogs([key]); return; }
    th.albumMetadataChecked = checked || new Set();
    th.albumMetadataChecked.add(targetID);
    telDropDeleted(th, r.deleted);
    telMergeMessages(th, r.messages || [], true);
    telRender();
  });
  return true;
}

// telPrimeThreadFromCache fills a conversation from what is already on disk.
// Outside telOp for the same reason as telPrimeFromCache: no tunnel involved.
async function telPrimeThreadFromCache(key, peer) {
  var r = null;
  try {
    r = await telFetch(telHistoryQuery(peer, { limit: TEL_HISTORY_PAGE }) + '&cacheOnly=1');
  } catch (e) { return; }
  if (!r || !r.ok || !r.messages || !r.messages.length) return;
  // The user may have moved on while this was in flight.
  if (telPeerKey(telState.peer) !== key) return;
  var th = telThread(key);
  if (th.msgs.length) return;
  telDropDeleted(th, r.deleted);
  // NOT live: these came off the disk, so their counts are as old as the
  // cache is and the refresh that follows must still ask about them.
  telMergeMessages(th, r.messages, false);
  telState.jumpToBottom = true;
  telRender();
}
window.telPrimeThreadFromCache = telPrimeThreadFromCache;

// telLoadDialogs fetches the first page and merges it into the list.
//
// force=true means the user asked Telegram, so the backend must not answer
// from its cache: that is the only way a conversation started on another
// device shows up here.
//
// Merged, never replaced: a live answer is the newest page only, and
// replacing with it dropped every older row from the screen -- the quiet
// private chats first, since active channels and bots fill that page. A new
// account starts from an empty list anyway (telResetData).
async function telLoadDialogs(force) {
  await telOp('tel_loading_chats', async function () {
    var r = await telCall('/api/tel/dialogs?limit=' + TEL_DIALOG_PAGE +
      (force ? '&refresh=1' : ''));
    if (!r) return;
    telApplyPage(r.page, false, true);
    telState.loadedOnce = true;
    // ONE page, and that is all: the rest is the user's to ask for, one page
    // per press of "load more chats".
  });
}
window.telLoadDialogs = telLoadDialogs;

// telRefreshDialogs merges the newest page into the cache.
async function telRefreshDialogs(background) {
  var run = async function () {
    var before = telUnreadTotal();
    // A manual ⟳ is the user asking Telegram; a background pass is happy with
    // whatever the backend's own polling has already learnt.
    var r = await telCall('/api/tel/dialogs?limit=' + TEL_DIALOG_PAGE +
      (background ? '' : '&refresh=1'));
    if (!r) return;
    telApplyPage(r.page, false, true);
    telLoadBlocked();
    var grew = telUnreadTotal() - before;
    if (background && grew > 0) telNotifyNew(grew);
  };
  if (background) await telBgOp('tel_updating_chats', run);
  else await telOp('tel_loading_chats', run);
}
window.telRefreshDialogs = telRefreshDialogs;

// telLoadMoreDialogs pulls the next page from the cursor.
async function telLoadMoreDialogs(background) {
  if (!telState.more || !telState.cursor) return;
  var c = telState.cursor;
  var q = '/api/tel/dialogs?limit=' + TEL_DIALOG_PAGE +
    '&offsetDate=' + encodeURIComponent(c.date || 0) +
    '&offsetId=' + encodeURIComponent(c.id || 0);
  // Telegram pages from this peer, and cannot address it without its hash.
  // Its own fields: offsetId is the message, not the peer.
  if (c.peer && c.peer.id) {
    q += '&offsetPeerKind=' + encodeURIComponent(c.peer.kind) +
      '&offsetPeerId=' + encodeURIComponent(c.peer.id) +
      '&offsetPeerAccessHash=' + encodeURIComponent(c.peer.accessHash || 0);
  }
  var ran = false;
  var added = 0;
  var run = async function () {
    ran = true;
    var r = await telCall(q);
    if (r) added = telApplyPage(r.page, false);
  };
  if (background) await telBgOp('tel_loading_chats', run);
  else await telOp('tel_loading_chats', run);
  // null means it never ran: telOp and telBgOp drop a call when something
  // else holds the link. The caller has to be able to tell that apart from a
  // page that genuinely brought nothing.
  return ran ? added : null;
}
window.telLoadMoreDialogs = telLoadMoreDialogs;

// telLoadMoreNow is the "load more chats" button. It WAITS for the link rather
// than being dropped: the list refreshes every minute and a fetch takes tens
// of seconds, so a press almost always lands while something holds the tunnel.
// Disabling or silently swallowing it leaves the button the user needs most
// dead most of the time, with nothing to say why.
async function telLoadMoreNow() {
  if (telState.morePending) return;
  telState.morePending = true;
  telRender();
  try {
    // A few goes: the link may be taken again between the wait ending and the
    // call starting. Bounded, so a tunnel that never frees up gives the
    // button back instead of spinning for ever.
    for (var i = 0; i < TEL_MORE_TRIES; i++) {
      await telWhenIdle();
      var added = await telLoadMoreDialogs(false);
      if (added !== null) return;
    }
  } finally {
    telState.morePending = false;
    telRender();
  }
}
window.telLoadMoreNow = telLoadMoreNow;

// telApplyPage merges a page in; replace only on an explicit reload, or the
// list shrinks back to one page on every refresh. first says it is the list's
// FIRST page, which settles the pins (see below); a later page says nothing
// about them.
function telApplyPage(page, replace, first) {
  if (!page) return 0;
  if (page.gone && page.gone.length) telDiscardDialogs(page.gone);
  var rows = page.dialogs || [];
  if (replace) telState.dialogs = [];
  var byKey = {};
  telState.dialogs.forEach(function (d, i) { byKey[telPeerKey(d.peer)] = i; });
  var added = 0;
  rows.forEach(function (d) {
    var k = telPeerKey(d.peer);
    if (byKey[k] === undefined) {
      byKey[k] = telState.dialogs.length;
      telState.dialogs.push(d);
      added++;
    } else {
      // Keep the cached row's object identity but take the fresh values.
      var cur = telState.dialogs[byKey[k]];
      // The account lists it, so it was joined (here or elsewhere).
      if (cur.visiting) { cur.visiting = false; cur.visitedAt = 0; }
      cur.peer = d.peer;             // a renamed chat / rotated access hash
      cur.unread = d.unread;
      cur.topMsg = d.topMsg;
      cur.when = d.when;             // the list's stamp, or it freezes
      cur.readOutbox = d.readOutbox; // how far the other side has read
      cur.readInbox = d.readInbox;   // how far WE have, on any device
      cur.pinned = d.pinned;
      cur.pinOrder = d.pinOrder;     // the user's order among the pins
      // Muted was missing from this list, and a row that already existed
      // therefore kept whatever it was first fetched with FOR EVER. Telegram
      // sent the right value, the backend stored the right value, and the row
      // the user is looking at ignored it -- so a channel silenced on the
      // phone went on ringing here however many times the list was refreshed.
      cur.muted = d.muted;
      // Whether that mute value is an answer or a placeholder. The backend
      // repairs such rows from Telegram; carrying the flag keeps the row here
      // faithful to the one there.
      cur.notifyUnknown = d.notifyUnknown;
      cur.previewMedia = d.previewMedia || '';
      cur.preview = d.preview || '';
    }
  });
  // Every pin is on the first page, so a row pinned here but not pinned on it
  // was unpinned elsewhere. Merging never touched it once it aged off the
  // page, and it stayed pinned at the top for ever.
  if (first) {
    var pins = {};
    rows.forEach(function (d) { if (d.pinned) pins[telPeerKey(d.peer)] = true; });
    telState.dialogs.forEach(function (d) {
      if (d.pinned && !pins[telPeerKey(d.peer)]) { d.pinned = false; d.pinOrder = 0; }
    });
  }
  telSortDialogs();
  telState.more = !!page.more && telState.dialogs.length < TEL_DIALOG_MAX;
  telState.total = page.totalKnown || telState.total;
  telState.cursor = page.more
    ? { date: page.nextDate || 0, id: page.nextId || 0, peer: page.nextPeer || null }
    : null;
  telRender();
  return added;
}

// telSortDialogs puts the list in Telegram's order: pinned first, in the
// user's pin order, then by the time of the newest message. Not by its id:
// private chats, bots and basic groups share one id counter and each channel
// has its own, so a busy channel's ids buried a private chat written to a
// minute ago.
function telSortDialogs() {
  telState.dialogs.sort(function (a, b) {
    if (!!a.pinned !== !!b.pinned) return a.pinned ? -1 : 1;
    if (a.pinned) {
      // A pin with no known order goes after those with one.
      var pa = a.pinOrder || 1e9, pb = b.pinOrder || 1e9;
      if (pa !== pb) return pa - pb;
    }
    // Opened by name or link, not joined: the row is there to come back to,
    // so it stays under the pins, newest visit first -- by time, one with no
    // messages went to the very bottom.
    if (!!a.visiting !== !!b.visiting) return a.visiting ? -1 : 1;
    if (a.visiting) return (b.visitedAt || 0) - (a.visitedAt || 0);
    return ((b.when || 0) - (a.when || 0)) || ((b.topMsg || 0) - (a.topMsg || 0));
  });
}

// telDialogPagesExpected is how many fetches the whole list will take, from
// what Telegram said the first page.
function telDialogPagesExpected() {
  var known = telState.total || telState.dialogs.length;
  var reach = Math.min(known, TEL_DIALOG_MAX);
  return Math.max(1, Math.ceil(reach / TEL_DIALOG_PAGE));
}

// The list is fetched ONE page at a time, and only when asked. Walking the
// rest in the background costs six or seven pages of DNS queries on a large
// account before the section settles, and it yields the link to whatever the
// user is doing, so it never finishes. One press, one page, cached like the
// first.

function telSetTab(key) {
  telState.tab = key;
  telRender();
}
window.telSetTab = telSetTab;

// telToggleSearch opens or closes the search box for one surface: 'list' or
// 'thread'.
function telToggleSearch(where) {
  telState.searchIn = (telState.searchIn === where) ? '' : where;
  telState.search = '';
  telRender();
  var el = document.getElementById('telSearch');
  if (el) el.focus();
}
window.telToggleSearch = telToggleSearch;

function telOnSearch(v) {
  telState.search = v;
  telRender();
}
window.telOnSearch = telOnSearch;

// telSearchBarHTML draws the box on `where` only; two would share an id.
function telSearchBarHTML(where, placeholderKey) {
  if (telState.searchIn !== where) return '';
  return '<div class="tel-search-row">' +
    '<span class="tel-search-ic">' + icon('magnifier') + '</span>' +
    '<input id="telSearch" class="tel-input tel-search" type="search" dir="auto" ' +
    'placeholder="' + telAttrQ(telT(placeholderKey)) + '" value="' + telAttrQ(telState.search) + '" ' +
    'oninput="telOnSearch(this.value)">' +
    '<button class="tel-icon-btn" aria-label="' + telAttrQ(telT('tel_close')) +
    '" onclick="telToggleSearch(\'' + where + '\')">' + icon('close') + '</button></div>';
}

function telSearchBtnHTML(where) {
  return '<button class="tel-icon-btn' + (telState.searchIn === where ? ' active' : '') +
    '" title="' + telAttrQ(telT('tel_search')) + '" aria-label="' + telAttrQ(telT('tel_search')) +
    '" onclick="telToggleSearch(\'' + where + '\')">' + icon('magnifier') + '</button>';
}

// telSearchFor is the query in force on one surface, empty elsewhere.
function telSearchFor(where) {
  return telState.searchIn === where ? telState.search.trim().toLowerCase() : '';
}

function telTabDef(key) {
  for (var i = 0; i < TEL_TABS.length; i++) if (TEL_TABS[i].key === key) return TEL_TABS[i];
  return TEL_TABS[0];
}

// telTabRows is the list for one tab, narrowed by the search box.
function telTabRows(key) {
  var def = telTabDef(key);
  var q = telSearchFor('list');
  return telState.dialogs.filter(function (d) {
    if (def.kinds && def.kinds.indexOf(d.peer.kind) < 0) return false;
    if (!q) return true;
    return telPeerTitle(d.peer).toLowerCase().indexOf(q) >= 0 ||
      (d.peer.username || '').toLowerCase().indexOf(q) >= 0 ||
      (d.preview || '').toLowerCase().indexOf(q) >= 0;
  });
}

// telUnreadTotal separates "something arrived" from "the list changed".
function telUnreadTotal() {
  var n = 0;
  telState.dialogs.forEach(function (d) { n += d.unread || 0; });
  return n;
}

// telTabUnread counts unread conversations in a tab; its dot.
function telTabUnread(key) {
  var n = 0;
  telTabRows(key).forEach(function (d) { if (d.unread > 0) n++; });
  return n;
}

// -------------------------------------------------------------- thread -------

function telThread(key) {
  // fetched records that a history request has COMPLETED for this thread.
  // Without it an untouched thread is indistinguishable from an empty one, and
  // the moment before its first fetch starts reads as "no messages".
  if (!telState.threads[key]) telState.threads[key] = { msgs: [], more: true, fetched: false };
  return telState.threads[key];
}

function telDialogFor(key) {
  for (var i = 0; i < telState.dialogs.length; i++) {
    if (telPeerKey(telState.dialogs[i].peer) === key) return telState.dialogs[i];
  }
  return null;
}

// telEnterThread switches the UI into a conversation: state, history layer and
// the mobile pane swap. Fetching is the caller's.
function telEnterThread(key, peer) {
  if (key !== telPeerKey(telState.peer)) { telClearAttachments(); telClearUpload(); }
  var th = telThread(key);
  th.peer = peer;
  telState.peer = peer;
  telState.draft = '';
  telState.reply = null;
  telState.search = '';
  telState.searchIn = '';
  // Each conversation opens at its newest message, whatever the last one did.
  telState.jumpToBottom = true;
  if (!telThreadPushed) {
    try { history.pushState({ view: 'telThread' }, ''); telThreadPushed = true; } catch (e) { }
  }
  if (typeof mobileQuery !== 'undefined' && mobileQuery.matches) {
    var app = document.getElementById('app'); if (app) app.classList.add('chat-open');
  }
  document.documentElement.classList.add('tel-thread');
  telRender();
  return th;
}

// telOpenPeer renders the cached messages at once and fetches only the delta.
async function telOpenPeer(key) {
  var d = telDialogFor(key);
  var peer = d ? d.peer : (telState.threads[key] && telState.threads[key].peer);
  if (!peer) return;
  telCloseSheet();
  // Whatever the previous conversation was still fetching, nobody is waiting
  // for it any more -- and it is holding the only link.
  if (telPeerKey(telState.peer) !== key) telHistAbort();
  // Read before anything clears the badge: once unread is zeroed at the end of
  // this, there is nothing left that knows where the unread run began.
  var unreadAt = d ? (d.unread || 0) : 0;
  if (unreadAt > 0) telSepPin(key, d.readInbox || 0);
  var th = telEnterThread(key, peer);
  telLoadMembers();
  telScheduleNext();
  // Show what we already have before asking for more. A page of history costs
  // about half a minute over DNS, and spending it in front of a blank pane is
  // what made an opened channel look like it had no posts.
  if (!th.msgs.length) await telPrimeThreadFromCache(key, peer);
  // Second chance for a row cached before the read mark was carried: counting
  // back needs the messages, which have only just arrived.
  if (unreadAt > 0) telSepPin(key, telSepFromUnread(th, unreadAt));
  // Wait for the tunnel; a stale open (the user moved on) does nothing.
  await telWhenIdle();
  if (telPeerKey(telState.peer) !== key) return;
  // The messages, then each counter: views and reactions are separate
  // Telegram methods, so a channel is three round trips and a private chat
  // (which has no views) is two.
  // One step planned: the messages. The counter refresh widens this itself
  // (telStepsMore) only if it actually has something to ask about -- messages
  // that just arrived carry current counts, so usually it has nothing, and
  // promising three steps up front would have been a promise of two round
  // trips that never happen.
  telSteps(1, peer.title);
  if (!th.msgs.length) await telThreadFetchOlder();
  else await telThreadFetchNew();
  // Counters last, and only for a conversation still open: the messages
  // matter more than the numbers on them, so they get the link first.
  if (telPeerKey(telState.peer) === key) await telRefreshStats(key, peer);
  // The member count, where it is missing: one more step, once a day.
  if (telPeerKey(telState.peer) === key) await telFetchMembers(key, peer);
  telStepsDone();
  // Last chance: on a cold open the history fetch above is what brought the
  // messages, so neither attempt earlier had anything to count back through.
  if (unreadAt > 0 && telPeerKey(telState.peer) === key) {
    telSepPin(key, telSepFromUnread(th, unreadAt));
  }
  // Clear the unread badge once the messages are actually on screen.
  if (d && d.unread > 0) {
    d.unread = 0;
    telRender();
    telMarkRead(peer, telNewestRealID(th) || d.topMsg || 0);
  }
  if (telPeerKey(telState.peer) === key) telLoadAds(key, peer);
}
window.telOpenPeer = telOpenPeer;

function telShowList() {
  telClearAttachments();
  telCloseSheet();
  telClearUpload();
  telState.peer = null;
  telState.search = '';
  telState.searchIn = '';
  document.documentElement.classList.remove('tel-thread');
  var app = document.getElementById('app'); if (app) app.classList.remove('chat-open');
  telScheduleNext();
  telRender();
}

// telBackToList routes through history, like the hardware back key.
function telBackToList() {
  if (telThreadPushed) { try { history.back(); } catch (e) { } return; }
  telShowList();
}
window.telBackToList = telBackToList;

// telThreadFetchNew asks only for what is newer than the newest message held.
async function telThreadFetchNew(background) {
  var peer = telState.peer;
  if (!peer) return;
  var key = telPeerKey(peer);
  var th = telThread(key);
  // Cursor from the newest ACKNOWLEDGED id: a placeholder's synthetic id
  // would ask for messages newer than one that does not exist.
  var was = telFetchCursor(th);
  var recent = th.msgs.filter(function (m) { return m.id <= was; }).slice(-TEL_HISTORY_PAGE);
  var minId = was;
  if (!background && recent.some(telNeedsAlbumMetadata)) minId = Math.max(0, recent[0].id - 1);
  var run = async function () {
    telHistCtl = new AbortController();
    // Telegram answers with the NEWEST page above the cursor, so when more
    // than a page arrived, the rest sits between the cursor and that page.
    // Walk down to the cursor; bounded, as each page is a round trip.
    var msgs = [], offset = 0, live = true;
    var dropped = 0;
    for (var page = 0; page < TEL_NEW_MAX_PAGES; page++) {
      var hq = telHistoryQuery(peer, { limit: TEL_HISTORY_PAGE, minId: minId, offsetId: offset });
      // A manual refresh also re-reads the blocklist now, not on its interval.
      if (!background && page === 0) hq += '&fresh=1';
      var r = background ? await telCallQuiet(hq, undefined, telHistCtl.signal)
        : await telCall(hq, undefined, undefined, telHistCtl.signal);
      if (!r) { if (!msgs.length) return; break; }
      if (r.gone) { telDiscardDialogs([key]); return; }
      dropped += telDropDeleted(th, r.deleted);
      var got = r.messages || [];
      msgs = got.concat(msgs);
      if (r.cached) { live = false; break; }
      if (got.length < TEL_HISTORY_PAGE) break;
      var lowest = got.reduce(function (lo, m) { return Math.min(lo, m.id); }, Infinity);
      if (!(lowest > minId + 1)) break;
      offset = lowest;
    }
    // Answered, so "no messages" is now a fact about the thread rather than
    // about how far we have got.
    th.fetched = true;
    var added = telMergeMessages(th, msgs, live);
    // Edits reach the backend's cache through its own check for changes,
    // which this poll sets off; reading the cache costs no round trip. Only
    // messages already on screen: the cache also holds older pages.
    var cached = await telCallQuiet(telHistoryQuery(peer, {}) + '&cacheOnly=1');
    if (cached && cached.messages) {
      var held = {};
      th.msgs.forEach(function (m) { held[m.id] = true; });
      telMergeMessages(th, cached.messages.filter(function (m) { return held[m.id]; }), false);
    }
    dropped += cached ? telDropDeleted(th, cached.deleted) : 0;
    if (added || th.edited || dropped) {
      th.edited = 0;
      telTouchPreview(key, th);
      // Only what the other side sent is news; our own echo is not.
      var incoming = msgs.filter(function (m) { return m.id > was && !m.out && !m.service; }).length;
      // Posts that landed while the conversation was open get the line too.
      // The boundary is where we were before this fetch, so it reads as "from
      // here down is what arrived while you were looking at this".
      if (incoming && was) telSepPin(key, was);
      if (background && incoming) telNotifyNew(incoming, peer.title);
      // No forced scroll: telRender holds the reader's place.
      telRender();
    }
  };
  if (background) await telBgOp('tel_checking_new', run);
  else await telOp('tel_refreshing', run);
}
window.telThreadFetchNew = telThreadFetchNew;

// telThreadFetchOlder pages BACKWARDS from the oldest message held.
async function telThreadFetchOlder() {
  var peer = telState.peer;
  if (!peer) return;
  var key = telPeerKey(peer);
  var th = telThread(key);
  var offsetID = th.msgs.length ? th.msgs[0].id : 0;
  var firstPage = !th.fetched && offsetID === 0;
  await telOp('tel_loading_messages', async function () {
    telHistCtl = new AbortController();
    var r = await telCall(telHistoryQuery(peer, { limit: TEL_HISTORY_PAGE, offsetId: offsetID }),
      undefined, undefined, telHistCtl.signal);
    if (!r) return;
    if (r.gone) { telDiscardDialogs([key]); return; }
    telDropDeleted(th, r.deleted);
    if (firstPage && !th.fetched && telPeerKey(telState.peer) === key) telState.jumpToBottom = true;
    th.fetched = true;
    var msgs = r.messages || [];
    var added = telMergeMessages(th, msgs, !r.cached);
    // A short answer is the start of the conversation: stop offering "older".
    th.more = msgs.length >= TEL_HISTORY_PAGE && added > 0;
    // Prepended: the next render anchors from the bottom.
    if (added && offsetID) telState.prepended = true;
    telTouchPreview(key, th);
  });
}
window.telThreadFetchOlder = telThreadFetchOlder;

function telHistoryQuery(peer, opts) {
  var q = '/api/tel/history?kind=' + encodeURIComponent(peer.kind) +
    '&id=' + encodeURIComponent(peer.id) +
    '&accessHash=' + encodeURIComponent(peer.accessHash || 0) +
    '&limit=' + (opts.limit || TEL_HISTORY_PAGE);
  if (opts.offsetId) q += '&offsetId=' + encodeURIComponent(opts.offsetId);
  if (opts.minId) q += '&minId=' + encodeURIComponent(opts.minId);
  return q;
}

// telNewestRealID is the newest id Telegram has acknowledged.
function telNewestRealID(th) {
  for (var i = th.msgs.length - 1; i >= 0; i--) {
    if (th.msgs[i].id < TEL_PENDING_BASE) return th.msgs[i].id;
  }
  return 0;
}

// telFetchCursor is where "what is new" starts: the newest id a fetch brought
// back. Not the newest id held: a chat numbers both sides' messages in one
// sequence, so a message the other side sent just before ours has the lower
// number, and starting after ours would skip it for good.
function telFetchCursor(th) {
  for (var i = th.msgs.length - 1; i >= 0; i--) {
    var m = th.msgs[i];
    if (m.id < TEL_PENDING_BASE && !m.sent) return m.id;
  }
  return 0;
}

// telMergeMessages folds an answer in, oldest-first; returns how many were new.
// live says these came from Telegram just now, as opposed to off the disk.
//
// It decides whether their view and reaction counts may be treated as current.
// A message straight from Telegram carries the counts Telegram has for it
// RIGHT NOW, so asking again immediately is two round trips over DNS per
// conversation opened, for numbers that just arrived. The same messages read
// back from the cache carry whatever the counts were when they were stored --
// which may be days old, and is the whole reason the counter refresh exists.
// Getting this backwards means a post read in its first minute keeps its empty
// reaction row for ever.
function telMergeMessages(th, msgs, live) {
  var have = {};
  th.msgs.forEach(function (m) { have[m.id] = m; });
  var added = 0;
  var now = Date.now();
  if (!th.statsAt) th.statsAt = {};
  msgs.forEach(function (m) {
    if (th.deleted && th.deleted.has(m.id)) return;
    // Pre-spoiler history cannot establish that the cached bytes are safe to show.
    if (!live && m.mediaSpoiler == null && /^(photo|video|gif)$/.test(m.media)) m.mediaSpoiler = null;
    if (live) th.statsAt[m.id] = now;
    var old = have[m.id];
    if (old) {
      // A new restriction or media identity can arrive without a newer edit timestamp.
      // Background updates reach an open chat through the local cache too.
      // An older cached copy must never extend an existing expiry.
      var earlierExpiry = m.expires && (!old.expires || m.expires < old.expires);
      var restricted = (m.protected && !old.protected) || (m.timed && !old.timed) ||
        earlierExpiry || (live && m.expires && m.expires !== old.expires);
      var replaced = live && m.mediaId && m.mediaId !== old.mediaId &&
        (m.editDate || 0) >= (old.editDate || 0);
      if (restricted) {
        if (m.protected) old.protected = true;
        if (m.timed) old.timed = true;
        if (m.expires && (live || earlierExpiry)) old.expires = m.expires;
        th.edited = (th.edited || 0) + 1;
      }
      if (live && m.mediaId === old.mediaId && m.mediaWidth && m.mediaHeight &&
          (m.editDate || 0) >= (old.editDate || 0) &&
          (m.mediaWidth !== old.mediaWidth || m.mediaHeight !== old.mediaHeight)) {
        old.mediaWidth = m.mediaWidth;
        old.mediaHeight = m.mediaHeight;
        th.edited = (th.edited || 0) + 1;
      }
      if (typeof m.mediaSpoiler === 'boolean' && m.mediaId === old.mediaId &&
          (m.editDate || 0) >= (old.editDate || 0) && m.mediaSpoiler !== old.mediaSpoiler &&
          (live || m.mediaSpoiler || old.mediaSpoiler == null)) {
        old.mediaSpoiler = m.mediaSpoiler;
        th.edited = (th.edited || 0) + 1;
      }
      if (m.photoQualities && m.mediaId === old.mediaId && (m.editDate || 0) >= (old.editDate || 0) &&
          (live || !old.photoQualities) && JSON.stringify(m.photoQualities) !== JSON.stringify(old.photoQualities)) {
        old.photoQualities = m.photoQualities;
        th.edited = (th.edited || 0) + 1;
      }
      if ((m.editDate || 0) >= (old.editDate || 0) && m.albumId != null && (live || old.albumId == null)) {
        if (m.albumId !== old.albumId || JSON.stringify(m.slides) !== JSON.stringify(old.slides)) {
          old.albumId = m.albumId;
          if (m.slides) {
            old.slides = m.slides;
            old.text = m.text;
            old.entities = m.entities;
          } else delete old.slides;
          th.edited = (th.edited || 0) + 1;
        }
      }
      if (m.replyQuote && !old.replyQuote && (m.editDate || 0) >= (old.editDate || 0)) {
        old.replyQuote = m.replyQuote;
        if (m.replyTo) old.replyTo = m.replyTo;
        th.edited = (th.edited || 0) + 1;
      }
      if (m.replyExternal && !old.replyExternal) {
        old.replyExternal = true;
        th.edited = (th.edited || 0) + 1;
      }
      if (live && m.views > (old.views || 0)) {
        old.views = m.views;
        th.edited = (th.edited || 0) + 1;
      }
      if (live && !m.sent && JSON.stringify(m.reactions || []) !== JSON.stringify(old.reactions || [])) {
        old.reactions = m.reactions || [];
        th.edited = (th.edited || 0) + 1;
      }
      // An edit, or Telegram's copy of a message we only knew from our send.
      if (old.sent || replaced || (m.editDate || 0) > (old.editDate || 0)) {
        // Omitted fields on the replacement must not leave the previous attachment visible.
        ['media', 'mediaId', 'mediaName', 'mediaSize', 'mediaWidth', 'mediaHeight', 'mediaSpoiler', 'photoQualities', 'slides', 'albumId', 'entities'].forEach(function (field) {
          if (!(field in m)) delete old[field];
        });
        var views = old.views, reactions = old.reactions;
        Object.keys(m).forEach(function (k) { old[k] = m[k]; });
        delete old.sent;
        if (m.views == null && views != null) old.views = views;
        if (m.reactions == null && reactions != null) old.reactions = reactions;
        th.edited = (th.edited || 0) + 1;
      }
      return;
    }
    have[m.id] = m;
    th.msgs.push(m);
    added++;
  });
  if (added) th.msgs.sort(function (a, b) { return a.id - b.id; });
  return added;
}

// telTouchPreview keeps the list row in step without another dialogs fetch.
function telTouchPreview(key, th) {
  var d = telDialogFor(key);
  if (!d) return;
  if (th.deleted && th.deleted.has(d.topMsg)) {
    d.topMsg = telNewestRealID(th);
    d.preview = d.previewMedia = '';
  }
  if (!th.msgs.length) return;
  // A placeholder's id must never reach topMsg: it pages the history.
  var newest = telNewestRealID(th);
  if (newest) d.topMsg = Math.max(d.topMsg || 0, newest);
  // The preview and timestamp must come from the same acknowledged message.
  if (!newest || newest !== d.topMsg) return;
  var last = th.msgs.find(function (m) { return m.id === newest; });
  if (!last) return;
  d.preview = last.expires || last.timed ? '' : last.text || '';
  d.previewMedia = d.preview || last.expires || last.timed ? '' : telPreviewKind(last);
  var when = last.date || 0;
  if (when > (d.when || 0)) {
    d.when = when;
    // As in Telegram: the conversation moves up at once.
    telSortDialogs();
  }
}

async function telMarkRead(peer, maxID) {
  if (!maxID) return;
  // Best effort: an unread badge that lingers is not worth an error banner.
  try { await telFetch('/api/tel/read', telPost({ peer: peer, maxId: maxID })); } catch (e) { }
}

var telUploadDraft = null;

var telPendingUploads = new Map();

function telClearUpload() {
  telUploadDraft = null;
}

function telDropUpload(id) {
  var upload = telPendingUploads.get(id);
  if (!upload) return;
  telPendingUploads.delete(id);
  if (upload.controller) upload.controller.abort();
  if (upload.url) URL.revokeObjectURL(upload.url);
}

function telDropUploads() {
  telClearUpload();
  telPendingUploads.forEach(function (_, id) { telDropUpload(id); });
}

function telUploadProgressText(upload) {
  if (upload.unconfirmed) return telT('tel_upload_unconfirmed');
  if (upload.failed) return upload.reason || telT('tel_upload_failed');
  if (upload.uploaded === upload.file.size) return telT('tel_upload_finalizing');
  var relayed = telUploadShownBytes(upload);
  if (upload.retrying && !relayed) return telT('tel_upload_retrying');
  return telT(relayed > upload.uploaded ? 'tel_upload_relay_progress' : 'tel_upload_progress')
    .replace('{sent}', telFmtBytes(relayed))
    .replace('{total}', telFmtBytes(upload.file.size));
}

function telUploadShownBytes(upload) {
  return Math.max(upload.uploaded, upload.relayed || 0);
}

function telPaintUpload(upload) {
  var card = document.getElementById('tel-upload-' + upload.randomId);
  if (card) {
    card.querySelector('[data-upload-progress]').textContent = telUploadProgressText(upload);
    card.querySelector('progress').value = telUploadShownBytes(upload);
  }
  telPaintProgress();
}

async function telReadUpload(response, upload) {
  if (!(response.headers.get('Content-Type') || '').startsWith('application/x-ndjson')) return response.json();
  var reader = response.body.getReader(), decoder = new TextDecoder(), buffer = '';
  try {
    for (;;) {
      var chunk = await reader.read();
      buffer += decoder.decode(chunk.value, {stream: !chunk.done});
      var lines = buffer.split('\n');
      buffer = lines.pop();
      if (buffer.length > 4096) throw Error('invalid upload response');
      for (var line of lines) {
        var event = JSON.parse(line);
        if (typeof event.ok === 'boolean') return event;
        if (Number.isSafeInteger(event.relayed) && event.relayed > (upload.relayed || 0) && event.relayed < upload.file.size) {
          upload.relayed = event.relayed;
          telPaintUpload(upload);
        }
        if (Number.isSafeInteger(event.uploaded) && event.uploaded > upload.uploaded && event.uploaded <= upload.file.size) {
          upload.uploaded = event.uploaded;
          telPaintUpload(upload);
        }
      }
      if (chunk.done) throw Error('upload interrupted');
    }
  } finally { await reader.cancel().catch(function () {}); }
}

function telUploadBubble(upload) {
  var size = upload.file.size;
  var id = upload.randomId;
  var stopped = upload.failed || upload.unconfirmed;
  var cancel = '<button type="button" class="tel-btn" onclick="telDropUpload(\'' + id +
    '\');telRender()">' + telEsc(telT(stopped ? 'tel_upload_remove' : 'tel_cancel')) + '</button>';
  var retry = stopped ? '<button type="button" class="tel-btn" onclick="event.stopPropagation();telRunUpload(telPendingUploads.get(\'' + id +
    '\'))">' + telEsc(telT('chat_retry')) + '</button>' : '';
  return '<div class="tel-msg out tel-upload-bubble" id="tel-upload-' + id + '">' +
    (upload.url ? '<img alt="" src="' + telAttrQ(upload.url) + '">' : '') +
    '<div class="tel-upload-file-info"><span dir="auto">' + telEsc(telSafeText(upload.file.name)) + '</span>' +
    '<span data-upload-progress>' + telEsc(telUploadProgressText(upload)) + '</span>' +
    '<progress aria-label="' + telAttrQ(telT('tel_upload_active')) + '" max="' + size + '" value="' +
    telUploadShownBytes(upload) + '"></progress><div>' + retry + cancel + '</div></div>' +
    (upload.caption ? '<span class="tel-msg-text" dir="auto">' + telEsc(upload.caption) + '</span>' : '') + '</div>';
}

function telPickUpload(input) {
  var file = input.files[0];
  input.value = '';
  if (!file || !telState.peer || (telUploadDraft && telUploadDraft.controller)) return;
  if (!file.size || file.size > 1048576 || new TextEncoder().encode(file.name).length > 255) {
    showToast(telT('tel_upload_size'));
    return;
  }
  var id = crypto.getRandomValues(new Uint32Array(2));
  telUploadDraft = {file: file, key: telPeerKey(telState.peer),
    randomId: ((BigInt(id[0] & 0x7fffffff) << 32n) + BigInt(id[1]) || 1n).toString()};
  telRender();
}

function telSendUpload(peer, reply, caption, upload) {
  if (Array.from(caption).length > 1024) {
    showToast(telT('tel_upload_caption'));
    return;
  }
  if (Array.from(telPendingUploads.values()).filter(function (item) { return item.controller; }).length >= 2) {
    showToast(telT('tel_upload_busy'));
    return;
  }
  upload.peer = peer;
  upload.caption = caption;
  upload.replyTo = reply ? reply.id : 0;
  if (/^image\/(jpeg|png|gif|webp|avif)$/.test(upload.file.type))
    upload.url = URL.createObjectURL(upload.file);
  telPendingUploads.set(upload.randomId, upload);
  telClearUpload();
  var box = document.getElementById('telInput');
  telState.draft = '';
  if (box) { box.value = ''; box.style.height = ''; }
  telState.reply = null;
  telState.jumpToBottom = true;
  return telRunUpload(upload);
}

async function telRunUpload(upload) {
  if (!upload || upload.controller) return;
  if (Array.from(telPendingUploads.values()).filter(function (item) { return item.controller; }).length >= 2) {
    showToast(telT('tel_upload_busy'));
    return;
  }
  if (telAboutCtl) telAboutCtl.abort();
  var ctl = upload.controller = new AbortController();
  upload.retrying = !!(upload.failed || upload.unconfirmed);
  if (upload.retrying) telHistAbort();
  upload.uploaded = 0;
  upload.relayed = 0;
  upload.failed = false;
  upload.reason = '';
  upload.unconfirmed = false;
  var form = new FormData();
  form.set('meta', JSON.stringify({peer: upload.peer, caption: upload.caption, replyTo: upload.replyTo, randomId: upload.randomId}));
  form.set('file', upload.file);
  telRender();
  try {
    var response = await telFetch('/api/tel/upload', {method: 'POST', headers: {Accept: 'application/x-ndjson'},
      body: form, signal: ctl.signal}, true);
    if (response.status === 429) {
      upload.failed = true;
      upload.reason = telT('tel_upload_busy');
      return;
    }
    if (!response.ok) throw Error('upload failed');
    var result = await telReadUpload(response, upload);
    if (!result.ok) {
      upload.unconfirmed = result.unconfirmed === true;
      upload.failed = !upload.unconfirmed;
      if (upload.failed && result.reason && result.reason !== 'tel_err_generic') {
        upload.reason = telReason({reason: result.reason}, 'tel_upload_failed');
      }
      return;
    }
    if (telPendingUploads.get(upload.randomId) !== upload) return;
    if (result.msgId) {
      var th = telThread(upload.key);
      if (!th.msgs.some(function (msg) { return msg.id === result.msgId; })) {
        telMergeMessages(th, [{id:result.msgId, date:result.date || Math.floor(Date.now()/1000), out:true,
          sent:true, media:'file', mediaName:upload.file.name, mediaSize:upload.file.size,
          text:upload.caption, replyTo:upload.replyTo}], true);
      }
    }
    upload.controller = null;
    telDropUpload(upload.randomId);
    if (!result.msgId && telPeerKey(telState.peer) === upload.key) telThreadFetchNew(true);
  } catch (e) {
    if (!ctl.signal.aborted) {
      upload.unconfirmed = upload.uploaded === upload.file.size;
      upload.failed = !upload.unconfirmed;
      ctl.abort();
    }
  } finally {
    upload.controller = null;
    telRender();
  }
}

function telUploadPreview(peer) {
  var upload = telUploadDraft;
  if (!upload || upload.key !== telPeerKey(peer)) return '';
  var label = telT(upload.controller ? 'tel_cancel' : 'tel_upload_remove');
  return '<div class="tel-upload-draft"><span dir="auto">' + telEsc(telSafeText(upload.file.name)) + '</span>' +
    '<span>' + telEsc(telFmtBytes(upload.file.size)) + '</span>' +
    (upload.controller ? '<span role="status">' + telEsc(telT('tel_sending')) + '</span>' : '') +
    '<button type="button" class="tel-btn" onclick="telClearUpload();telRender()">' + telEsc(label) + '</button></div>';
}

async function telSend() {
  var box = document.getElementById('telInput');
  // The draft in state survives a render that rebuilt the box.
  var text = ((box && box.value) || telState.draft || '').trim();
  if (!telState.peer || telState.peer.readOnly || telIsBlocked(telState.peer)) return;
  var peer = telState.peer;
  var key = telPeerKey(peer);
  var th = telThread(key);
  var rp = telReplyFor(peer);
  if (telUploadDraft && telUploadDraft.key === key && !(rp && rp.edit))
    return telSendUpload(peer, rp, text, telUploadDraft);
  if (!text) return;
  telState.reply = null;
  if (rp && rp.edit) {
    telState.draft = '';
    if (box) { box.value = ''; box.style.height = ''; }
    telRender();
    await telSendEdit(peer, rp, text);
    return;
  }
  var replyTo = rp ? rp.id : 0;

  // Shown at once with a clock: a send takes seconds to minutes here.
  var pending = {
    id: TEL_PENDING_BASE + (++telPendingSeq),
    date: Math.floor(Date.now() / 1000), text: text, out: true, pending: true
  };
  if (replyTo) pending.replyTo = replyTo;
  th.msgs.push(pending);
  telState.draft = '';
  // The box grew with the text; it never leaves the page, so shrink it here.
  if (box) { box.value = ''; box.style.height = ''; }
  telState.jumpToBottom = true;
  telRender();

  // Wait for the tunnel rather than letting telOp refuse the send.
  await telWhenIdle();
  // Two round trips: the send, then the read mark. A third is added below if
  // Telegram does not name the message in its answer.
  telSteps(2, peer.title);
  var ran = await telOp('tel_sending', async function () {
    var body = { peer: peer, text: text };
    if (replyTo) body.replyTo = replyTo;
    var r = await telCall('/api/tel/send', body, 'tel_err_send');
    if (!r) {
      // Kept on screen, marked, so the text is not lost.
      pending.pending = false;
      pending.failed = true;
      // Refused because of a block made elsewhere: the backend recorded it.
      if (telState.errorKey === 'tel_err_you_blocked') telLoadBlocked();
      return;
    }
    telThread(telPeerKey(peer)).fetched = true;
    if (r.msgId) {
      // Telegram told us the id in the send's own answer, so the placeholder
      // simply becomes the real message. Reading it back cost a second round
      // trip -- about half the wait -- to learn something already known.
      pending.id = r.msgId;
      // Telegram's time for it, not this device's: the list is ordered by
      // it, and a phone's clock is often far off.
      if (r.date) pending.date = r.date;
      pending.pending = false;
      // Known from our own answer, not fetched: see telFetchCursor.
      pending.sent = true;
      // A placeholder sorts last on its synthetic id, so if anything the other
      // side sent arrived while this one was in flight, that message is now
      // sitting after ours. Nothing was ADDED here, so the merge's own sort
      // never runs: order it explicitly or the two stay swapped until the next
      // fetch happens to add something.
      th.msgs.sort(function (a, b) { return a.id - b.id; });
      telTouchPreview(key, th);
      return true;
    }
    // It did not say (some chats answer with a bare update), so fall back to
    // the delta -- one more round trip.
    telStepsMore(3);
    telStepAdvance();
    var h = await telCall(telHistoryQuery(peer, { limit: 10, minId: telFetchCursor(th) }));
    if (h) {
      telMergeMessages(th, h.messages || [], !h.cached);
      telDropPending(th, pending);
      telTouchPreview(key, th);
    }
    return true;
  });
  // Refused anyway: mark it, rather than leave a clock that never resolves.
  if (!ran) {
    pending.pending = false;
    pending.failed = true;
    telState.error = telT('tel_err_busy');
  }
  telState.jumpToBottom = true;
  telRender();
  await telRefreshTicks();
  telStepsDone();
}
window.telSend = telSend;

// telDropDeleted removes what Telegram deleted -- for everyone, or by a
// self-destruct timer. Our own unsent placeholders are never among them.
function telDropDeleted(th, ids) {
  if (!ids || !ids.length) return 0;
  if (!th.deleted) th.deleted = new Set();
  ids.forEach(function (id) { th.deleted.add(id); });
  while (th.deleted.size > 300) th.deleted.delete(th.deleted.values().next().value);
  var before = th.msgs.length;
  th.msgs = th.msgs.filter(function (m) { return m.pending || m.failed || !th.deleted.has(m.id); });
  return before - th.msgs.length;
}

function telDiscardDialogs(keys) {
  if (!keys || !keys.length) return;
  var gone = new Set(keys);
  telState.dialogs = telState.dialogs.filter(function (d) { return !gone.has(telPeerKey(d.peer)); });
  keys.forEach(function (key) { delete telState.threads[key]; });
  telPendingUploads.forEach(function (upload, id) {
    if (gone.has(upload.key)) telDropUpload(id);
  });
  if (gone.has(telPeerKey(telState.peer))) {
    telHistAbort();
    telShowList();
  } else telRender();
}

async function telOnRemoval(event) {
  if (event.account !== (telPageAccount || 'primary')) return;
  if (event.gone) {
    telDiscardDialogs(event.gone);
    return;
  }
  var peer = telState.peer;
  if (!peer) return;
  var key = telPeerKey(peer);
  var cached = await telCallQuiet(telHistoryQuery(peer, {}) + '&cacheOnly=1');
  if (telPeerKey(telState.peer) !== key || !cached) return;
  var th = telThread(key);
  if (telDropDeleted(th, cached.deleted)) {
    telTouchPreview(key, th);
    telRender();
  }
}

function telDropPending(th, pending) {
  th.msgs = th.msgs.filter(function (m) { return m !== pending; });
}

// telRetrySend re-sends a message that failed, reusing its placeholder.
async function telRetrySend(id) {
  var th = telThread(telPeerKey(telState.peer));
  var msg = th.msgs.filter(function (m) { return m.id === id; })[0];
  if (!msg) return;
  telDropPending(th, msg);
  telState.draft = msg.text;
  telState.reply = msg.replyTo ? { key: telPeerKey(telState.peer), id: msg.replyTo, who: '', text: '' } : null;
  var box = document.getElementById('telInput');
  if (box) box.value = msg.text;
  await telSend();
}
window.telRetrySend = telRetrySend;

// telRefreshTicks re-reads this conversation's row for the read mark, only
// while a sent message is still waiting for its second tick.
async function telRefreshTicks(background) {
  var peer = telState.peer;
  if (!peer) return;
  var key = telPeerKey(peer);
  if (!telTicksPending(key)) return;
  var run = async function () {
    var r = await telCall('/api/tel/peer?kind=' + encodeURIComponent(peer.kind) +
      '&id=' + encodeURIComponent(peer.id) +
      '&accessHash=' + encodeURIComponent(peer.accessHash || 0));
    if (!r || !r.dialog) return;
    var d = telDialogFor(key);
    if (d) {
      d.readOutbox = r.dialog.readOutbox;
      d.unread = r.dialog.unread;
    } else {
      telState.dialogs.unshift(r.dialog);
    }
    telRender();
  };
  if (background) await telBgOp('tel_checking_ticks', run);
  else await telOp('tel_checking_ticks', run);
}

// telTicksPending reports a sent message the other side has not read yet.
function telTicksPending(key) {
  var th = telState.threads[key];
  if (!th) return false;
  var d = telDialogFor(key);
  var read = (d && d.readOutbox) || 0;
  for (var i = th.msgs.length - 1; i >= 0; i--) {
    var m = th.msgs[i];
    if (!m.out || m.pending || m.failed) continue;
    return m.id > read;
  }
  return false;
}
// As in the messenger: on a desktop keyboard Enter sends and Shift+Enter is a
// new line; on a phone Enter is always a new line and the button sends.
function telInputKey(e) {
  if (e.key === 'Enter' && !e.shiftKey && !(typeof chatIsMobile === 'function' && chatIsMobile())) {
    e.preventDefault();
    telSend();
  } else if (e.key === 'Escape' && telState.reply) telCancelReply();
}
window.telInputKey = telInputKey;

// telGrowInput grows the composer with the message; CSS caps the height.
function telGrowInput(el) {
  el.style.height = 'auto';
  el.style.height = el.scrollHeight + 'px';
  telUpdateScrollDown();
}
window.telGrowInput = telGrowInput;

// telDeleteChat offers what deleting means for this conversation, as Telegram
// does; picking one of them is the confirmation.
function telDeleteChat(key) {
  telCloseSheet();
  var d = telDialogFor(key);
  if (!d) return;
  var p = d.peer;
  var q = '\'' + jsStr(key) + '\'';
  var items = '';
  if (p.direct) {
    // Nothing joined, and Telegram lets no one delete these: only our list.
    items += '<div class="tel-sheet-head" dir="auto">' + telEsc(telT('tel_direct_remove_note')) + '</div>' +
      telSheetItem('delete', telT('tel_direct_remove'), 'telDoDeleteChat(' + q + ',false)');
  } else if (p.kind === 'channel' || p.kind === 'forum') {
    items += telSheetItem('delete', telT('tel_leave'), 'telDoDeleteChat(' + q + ',false)');
  } else if (telChannelBased(p)) {
    items += telSheetItem('delete', telT('tel_leave_group'), 'telDoDeleteChat(' + q + ',false)');
  } else {
    items += telSheetItem('delete', telT('tel_delete_for_me'), 'telDoDeleteChat(' + q + ',false)');
    if (p.kind === 'user') {
      items += telSheetItem('delete', telT('tel_delete_for_both').replace('{name}', p.title || p.username || ''),
        'telDoDeleteChat(' + q + ',true)');
    }
  }
  telSheet(items);
}
window.telDeleteChat = telDeleteChat;

async function telDoDeleteChat(key, revoke) {
  telCloseSheet();
  var d = telDialogFor(key);
  if (!d) return;
  await telWhenIdle();
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/delete', { peer: d.peer, revoke: !!revoke });
    if (!r) return;
    telDiscardDialogs([key]);
    showToast(telT('tel_deleted'));
  });
}
window.telDoDeleteChat = telDoDeleteChat;

// telStartNewChat opens a conversation with an @username not in the list.
async function telStartNewChat() {
  var el = document.getElementById('telNewName');
  var name = (el ? el.value : '').trim();
  if (!name) return;
  telCloseSheet();
  // A private group or channel's invite link: preview it, join on a tap.
  if (telIsInvite(name)) { telOpenInvite(name); return; }
  var opened = null;
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/resolve', { username: name }, 'tel_err_username');
    if (!r || !r.peer) return;
    var key = telPeerKey(r.peer);
    opened = { key: key, peer: r.peer };
    var th = telThread(key);
    th.peer = r.peer;
    // A row to come back to. It takes its place by its newest message's
    // time once the history lands, like every other row.
    if (!telDialogFor(key)) {
      // visiting: opened by name or through a link, not subscribed to. The
      // join offer hangs off this, so it only appears where joining means
      // something.
      telState.dialogs.unshift({ peer: r.peer, unread: 0, topMsg: 0, preview: '', visiting: true, visitedAt: Date.now() });
    } else {
      var seen = telDialogFor(key);
      if (seen.visiting) seen.visitedAt = Date.now();
    }
    telSortDialogs();
    // Opened inline: telOpenPeer would wait for the tunnel this call holds.
    var th = telEnterThread(key, r.peer);
    var h = await telCall(telHistoryQuery(r.peer, { limit: TEL_HISTORY_PAGE }));
    telThread(telPeerKey(r.peer)).fetched = true;
    if (h) {
      telMergeMessages(th, h.messages || [], !h.cached);
      telTouchPreview(key, th);
    }
    telState.jumpToBottom = true;
    telRender();
  });
  // As in telOpenByUsername: the member-count step, once the link is free.
  if (opened && telPeerKey(telState.peer) === opened.key) await telFetchMembers(opened.key, opened.peer);
}
window.telStartNewChat = telStartNewChat;

// --------------------------------------------------------------- timers ------
// One ticker drives the countdown and the auto-refresh.

function telStartTimers() {
  telStopTimers();
  telState.ticker = setInterval(telTick, 1000);
  telScheduleNext();
}

function telStopTimers() {
  clearInterval(telState.ticker); telState.ticker = null;
  clearTimeout(telState.followTimer);
}

// telScreenKey is the part of info that decides WHICH screen is shown, so a
// change in it means the page has to be rebuilt rather than repainted.
function telScreenKey(info) {
  if (!info) return 'none';
  return [!!info.hasCredentials, !!info.connected, !!info.connecting,
    !!info.hasSession, info.resumeServer || '', info.server || ''].join('|');
}

function telPollInterval() {
  return TEL_POLL_MS;
}

function telScheduleNext() { telState.nextAt = Date.now() + telPollInterval(); }

function telTick() {
  if (!telState.open) return;
  telPaintCountdown();
  telPresenceTick();
  telExpireTick();
  // Here as well as after a refresh: the first retries are a second apart, and
  // only this loop runs that often.
  telAutoResume();
  telState.ticks = (telState.ticks || 0) + 1;
  // In flight: only the query counter is worth refreshing, every other tick.
  // An ad fetch moves the counter too, but does NOT hold the check back: ads
  // are the lowest priority, and the check's own operation cancels the ad.
  var inFlight = telState.busy || telState.bg || (telState.info && telState.info.connecting);
  if (inFlight || telState.adBusy) {
    if (telState.ticks % 2 === 0) {
      telFetch('/api/tel/info').then(function (info) {
        var before = telScreenKey(telState.info);
        telState.info = info;
        telPaintProgress();
        // The cheap paint above moves the counter but cannot move between
        // screens, and this is the one place info is replaced without a full
        // render. Asking "did the connecting flag just clear?" was too narrow:
        // when the FIRST fetch had failed, info went from absent to present
        // here, and the page stayed for ever on the screen chosen with no info
        // at all -- which asks for an api id and hash already stored.
        if (telScreenKey(info) !== before) telRender();
      }).catch(function () { });
    }
    if (inFlight) return;
  }
  if (!telReady() || document.hidden) return;
  if (Date.now() < telState.nextAt) return;
  telScheduleNext();
  if (telState.peer) {
    // One extra row only while a tick is outstanding.
    telThreadFetchNew(true).then(function () { telRefreshTicks(true); });
  } else {
    telRefreshDialogs(true);
  }
}

// telRefreshNow is the ⟳ button; it also restarts the countdown.
//
// `what` says WHICH ⟳ was pressed -- 'list' for the sidebar's, 'thread' for
// the open conversation's. It has to be told, not inferred from whether a
// conversation is open: on desktop both panes are on screen at once, so the
// sidebar's button was refreshing the open chat instead of the list, and a
// message arriving in any other conversation showed no count until the
// background pass came round a minute later. On mobile only one of the two is
// ever visible, which is why asking the state looked right.
// No argument (the ⋮ menu, which exists in every state) keeps that: refresh
// whatever is in front.
async function telRefreshNow(what) {
  telScheduleNext();
  if (!telReady()) { await telRefreshInfo(); return; }
  var thread = what ? what === 'thread' : !!telState.peer;
  if (thread && telState.peer) {
    var rk = telPeerKey(telState.peer), rp = telState.peer;
    telSteps(1, telState.peer.title); // the messages; the counters add their own
    await telThreadFetchNew();
    // Refreshing a conversation means its counts too, in a private chat as
    // much as a channel: reactions move on messages whose text never will.
    if (telPeerKey(telState.peer) === rk) await telRefreshStats(rk, rp);
    telStepsDone();
  } else await telRefreshDialogs();
}
window.telRefreshNow = telRefreshNow;

// --------------------------------------------------------------- render ------
// Sidebar: every pre-conversation state and the list. Pane: the open
// conversation. Mobile shows one at a time, desktop both.

function telRender() {
  if (!telState.open) return;
  // The floating search row in the conversation pane pushes the progress strip
  // and the messages down; CSS needs to know it is there.
  document.documentElement.classList.toggle('tel-search-open', telState.searchIn === 'thread');
  // innerHTML resets scroll and focus, so both are carried across.
  var focus = telCaptureFocus();
  var listScroll = telCaptureScroll('telBody');
  var msgScroll = telCaptureScroll('telMsgs');
  var sb = document.getElementById('telSidebar');
  if (sb) {
    sb.innerHTML = telRenderSidebar();
    hydrateIcons(sb);
  }
  var pane = document.getElementById('telPane');
  if (pane) {
    var players = Array.from(pane.querySelectorAll('.tel-inline-player > video, tel-sticker'));
    if (!telKeepComposer(pane, telRenderPane())) {
      pane.innerHTML = telRenderPane();
      hydrateIcons(pane);
    }
    // Keep the decoder, playhead and paused state across conversation refreshes.
    players.forEach(function (player) {
      var card = player.closest('[data-tel-attachment]');
      if (!card) return;
      if (player.localName === 'tel-sticker') {
        var next = pane.querySelector('#' + card.id + ' tel-sticker');
        if (next && next.getAttribute('aria-label') === player.getAttribute('aria-label') &&
            player.attachment && player.attachment === telAttachments.get(Number(player.dataset.id))) {
          next.replaceWith(player);
        }
      } else {
        var video = pane.querySelector('#' + card.id + ' .tel-inline-player > video');
        if (video && video.src === player.src) video.replaceWith(player);
      }
    });
    telSyncAttachments(pane);
    pane.setAttribute('data-peer', telState.peer ? telPeerKey(telState.peer) : '');
  }
  telRestoreScroll('telBody', listScroll, false);
  telRestoreScroll('telMsgs', msgScroll, true);
  telUpdateScrollDown();
  // A multi-line draft must not snap back to one line.
  var input = document.getElementById('telInput');
  if (input && telState.draft) telGrowInput(input);
  telRestoreFocus(focus);
  telPaintProgress();
  telPaintCountdown();
}

// TEL_KEEP_FOCUS goes on buttons pressed while typing (send, refresh). A
// press moves focus to the button, and on a phone losing focus closes the
// keyboard; cancelling mousedown keeps focus where it is and the click still
// fires.
var TEL_KEEP_FOCUS = ' onmousedown="event.preventDefault()"';

// telKeepComposer re-renders the pane for the same conversation without
// touching the composer: it never leaves the document, so the keyboard keeps
// the word it is composing and the caret stays where it was. Rebuilding it
// dropped that word whenever anything else on the page changed. Returns false
// when the pane has to be rebuilt whole.
function telKeepComposer(pane, html) {
  var live = pane.querySelector('.tel-compose');
  var key = telState.peer ? telPeerKey(telState.peer) : '';
  if (!live || live.parentNode !== pane || !key || pane.getAttribute('data-peer') !== key) return false;
  var tmp = document.createElement('div');
  tmp.innerHTML = html;
  var fresh = tmp.querySelector('.tel-compose');
  if (!fresh || fresh.parentNode !== tmp) return false;
  while (pane.firstChild && pane.firstChild !== live) pane.removeChild(pane.firstChild);
  while (live.nextSibling) pane.removeChild(live.nextSibling);
  var after = false;
  Array.prototype.slice.call(tmp.childNodes).forEach(function (n) {
    if (n === fresh) { after = true; return; }
    if (after) pane.appendChild(n); else pane.insertBefore(n, live);
  });
  Array.prototype.slice.call(pane.children).forEach(function (n) {
    if (n !== live) hydrateIcons(n);
  });
  return true;
}

// telEditedHTML marks a message whose text was changed after it was sent, the
// way Telegram does, with the time of the change on hover.
function telEditedHTML(m) {
  if (!m.editDate || m.service) return '';
  return '<span class="tel-msg-edited" title="' + telAttrQ(telFmtTime(m.editDate)) + '">' +
    telEsc(telT('telemirror_edited')) + '</span>';
}

// The jump-to-latest button shows once the reader is more than this far
// above the newest message.
var TEL_SCROLL_DOWN_PX = 240;

// telUpdateScrollDown shows the button only away from the bottom, and keeps
// it just above the composer, whose height changes as a message grows.
function telUpdateScrollDown() {
  var box = document.getElementById('telMsgs');
  var btn = document.getElementById('telScrollDown');
  if (!box) return;
  var far = box.scrollHeight - box.scrollTop - box.clientHeight > TEL_SCROLL_DOWN_PX;
  if (btn) btn.classList.toggle('hidden', !far);
  var comp = document.querySelector('#telPane .tel-compose');
  var h = comp ? comp.offsetHeight : 0;
  var upload = document.querySelector('#telPane .tel-upload-draft');
  if (upload) {
    upload.style.bottom = h + 'px';
    h += upload.offsetHeight;
  }
  var bar = document.getElementById('telReplyBar');
  if (bar) {
    bar.style.bottom = h + 'px';
    h += bar.offsetHeight;
  }
  box.style.setProperty('--tel-composer-extra', upload ? upload.offsetHeight + 'px' : '0px');
  if (btn) btn.style.bottom = (h + 14) + 'px';
}
window.telUpdateScrollDown = telUpdateScrollDown;

function telScrollToBottom() {
  var box = document.getElementById('telMsgs');
  if (box) box.scrollTo({ top: box.scrollHeight, behavior: 'smooth' });
}
window.telScrollToBottom = telScrollToBottom;

function telCaptureScroll(id) {
  var el = document.getElementById(id);
  if (!el) return null;
  var saved = {top: el.scrollTop, fromBottom: el.scrollHeight - el.scrollTop - el.clientHeight};
  if (id === 'telMsgs' && saved.fromBottom >= 40) {
    var top = el.getBoundingClientRect().top;
    var rows = el.querySelectorAll('.tel-msg[data-mid]');
    // Find the first visible message in the ordered list.
    var low = 0, high = rows.length;
    while (low < high) {
      var mid = (low + high) >>> 1;
      if (rows[mid].getBoundingClientRect().bottom <= top) low = mid + 1;
      else high = mid;
    }
    if (rows[low]) {
      saved.mid = rows[low].dataset.mid;
      saved.offset = rows[low].getBoundingClientRect().top - top;
    }
  }
  return saved;
}

// telRestoreScroll puts a pane back where it was: anchored from the top for
// appended messages, from the bottom for prepended history.
function telRestoreScroll(id, saved, isThread, attachmentPaint) {
  var el = document.getElementById(id);
  if (!el) return;
  // A pending jump wins over every other anchoring rule: it is the one the
  // user asked for by tapping a quote or a link to a post.
  if (isThread && !attachmentPaint && telState.jumpTo) {
    var want = telState.jumpTo;
    telState.jumpTo = 0;
    if (telScrollToMsg(want)) return;
  }
  // A freshly pinned "new messages" line is the next claim on the view, ahead
  // of opening at the bottom: landing on the newest post is exactly what hid
  // where the new ones started. Only ever once per line -- re-renders during
  // the sticky window must not keep yanking the reader back to it.
  if (isThread && !attachmentPaint && telState.sepScroll && telState.sepScroll === telPeerKey(telState.peer)) {
    if (telScrollToSep()) {
      telState.sepScroll = '';
      telState.jumpToBottom = false;
      return;
    }
    // Not on screen yet: the messages are still arriving. Keep the intent and
    // fall through to the ordinary anchoring for this render.
  }
  if (isThread && !attachmentPaint && telState.jumpToBottom) {
    telState.jumpToBottom = false;
    el.scrollTop = el.scrollHeight;
    return;
  }
  if (!saved) {
    // Nothing to restore: a conversation opens at its newest message.
    if (isThread) el.scrollTop = el.scrollHeight;
    return;
  }
  // Reading the newest message keeps following it as more arrive.
  if (isThread && saved.fromBottom < 40) {
    el.scrollTop = el.scrollHeight;
    return;
  }
  var prepended = isThread && !attachmentPaint && telState.prepended;
  if (isThread && !attachmentPaint) telState.prepended = false;
  var anchor = saved.mid && el.querySelector('.tel-msg[data-mid="' + Number(saved.mid) + '"]');
  if (anchor) {
    el.scrollTop += anchor.getBoundingClientRect().top - el.getBoundingClientRect().top - saved.offset;
    return;
  }
  if (prepended) {
    el.scrollTop = el.scrollHeight - el.clientHeight - saved.fromBottom;
    return;
  }
  el.scrollTop = saved.top;
}

function telCaptureFocus() {
  var el = document.activeElement;
  if (!el || !el.id || !/^(INPUT|TEXTAREA)$/.test(el.tagName)) return null;
  return { id: el.id, start: el.selectionStart, end: el.selectionEnd };
}

function telRestoreFocus(f) {
  if (!f) return;
  var el = document.getElementById(f.id);
  // Still the focused element: the render kept it. Setting the selection again
  // would end the keyboard's composition and drop the word being typed.
  if (!el || el === document.activeElement) return;
  el.focus({preventScroll: true});
  try { el.setSelectionRange(f.start, f.end); } catch (e) { /* type has no range */ }
}

function telRenderSidebar() {
  var info = telState.info || {};
  var html = telRenderTopbar();
  // Outside the scrolling body: inside, it would push every row down.
  html += telRenderProgress();
  html += '<div class="tel-body" id="telBody">';
  if (info.shared) html += telRenderSharedWarning();
  // A link that is already being rebuilt is not news: the red shield says it,
  // and a banner on top of it only makes a passing blip look like a failure
  // the user has to act on.
  var retrying = !info.connected && !!info.resumeServer;
  if (telState.error && !retrying) {
    html += '<div class="tel-banner tel-banner-warn" dir="auto">' + telEsc(telState.error) + '</div>';
  }
  // Nothing has been heard from the backend yet (a fresh page load). Every
  // branch below reads a field that is simply absent until then, so deciding
  // now shows the WRONG screen: an unset hasCredentials asked for the api id
  // and hash of someone who had already entered them.
  // Being signed in is a property of the stored session, NOT of a live
  // connection. A drop must leave the user exactly where they were -- the
  // shield turns red and the reconnect runs underneath. Sending them back to
  // the config picker, or worse to the phone-number screen, threw away the
  // open chat and read as having been signed out.
  var signedIn = telState.authorized || info.hasSession;
  if (telState.info === null) html += telRenderLoading();
  else if (telState.showIntro) html += telRenderIntro();
  else if (!info.hasCredentials || telState.editCreds) html += telRenderCredentials(info);
  // The picker is only for having nowhere to go back to at all.
  else if (!info.connected && !info.resumeServer && !signedIn) html += telRenderPickServer(info);
  else if (!signedIn) html += telRenderLogin();
  else html += telRenderDialogs();
  html += '</div>';
  if (telReady() && !telState.showIntro) {
    html += '<button type="button" class="tel-fab" onclick="telNewChatSheet()" aria-label="' +
      telAttrQ(telT('tel_new_chat')) + '" title="' + telAttrQ(telT('tel_new_chat')) + '">' +
      icon('pencil') + '</button>';
  }
  return html;
}

// The topbar is present in every state, so the ⋮ menu always reachable.
function telRenderTopbar() {
  var info = telState.info || {};
  var html = '<div class="tel-topbar">';
  html += '<button class="tel-back" onclick="closeTel()" aria-label="' +
    telAttrQ(telT('tel_close')) + '">' + icon('arrowLeft') + '</button>';
  html += '<div class="tel-topbar-title"><span class="tel-title" dir="auto">' +
    telEsc(telT('tel_title')) + '</span>' +
    '<span class="tel-badge">' + telEsc(telT('tel_badge')) + '</span></div>';
  if (telReady()) html += telSearchBtnHTML('list');
  html += telRefreshBtnHTML('list');
  // ALWAYS present, never conditional. The re-check lives inside the sheet it
  // opens, so hiding the shield when nothing looks usable removes the one
  // control that could make something usable again. Red says "nothing is
  // carrying this right now"; that is the only thing a drop changes, and the
  // user stays on whatever they were doing while the reconnect runs behind it.
  // Tri-state, not a boolean. Before /api/tel/info answers we do not KNOW the
  // link is down, and painting red on that guess made every page reload look
  // like a disconnection that had not happened.
  var down = !!telState.info && !info.connected;
  html += '<button class="tel-icon-btn tel-shield' + (down ? ' tel-shield-down' : '') + '" title="' +
    telAttrQ(telT(down ? 'tel_reconnecting' : 'tel_change_server')) +
    '" aria-label="' + telAttrQ(telT(down ? 'tel_reconnecting' : 'tel_change_server')) +
    '" onclick="telServerSheet()">' + icon('shield') + '</button>';
  html += '<button class="tel-icon-btn" title="' + telAttrQ(telT('tel_menu')) +
    '" aria-label="' + telAttrQ(telT('tel_menu')) + '" onclick="telMenu()">' + icon('more') + '</button>';
  html += '</div>';
  return html;
}

// telServerChoices is the configs whose server carries the tunnel.
function telServerChoices() {
  var all = (telState.info || {}).servers || [];
  return all.filter(function (s) { return s.tunnel; });
}

// telServerSheet lists those configs, the way Telegram's shield lists proxies.
// Which config carries the session decides everything about it, so it gets a
// button of its own; the menu keeps its entry too.
function telServerSheet() {
  var info = telState.info || {};
  var items = '';
  // Everything known to carry the tunnel; if nothing is confirmed yet (a fresh
  // backend has not asked), fall back to every config rather than an empty
  // sheet, and let the per-row mark say which are unconfirmed.
  var choices = telServerChoices();
  if (!choices.length) choices = (info.servers || []);
  choices.forEach(function (s) {
    var on = s.key === info.server;
    items += '<button class="tel-sheet-item' + (on ? ' tel-sheet-on' : '') + '" onclick="telCloseSheet();telPickServer(' +
      telAttrQ(JSON.stringify(s.key)) + ')">' +
      icon(on ? 'success' : 'shield') + ' <span dir="auto">' +
      telEsc(s.name || s.domain || s.key) +
      // Stale means the capability bit has not been confirmed lately, not that
      // the server said no: still pickable, just marked.
      (s.verified ? '' : ' <span class="tel-sheet-note">' + telEsc(telT('tel_unconfirmed')) + '</span>') +
      '</span></button>';
  });
  items += telSheetItem('refresh', telT('tel_recheck'), 'telCloseSheet();telRecheck()');
  telSheet(items);
}
window.telServerSheet = telServerSheet;

// telPickServer switches to another config, or reconnects to this one when the
// connection has dropped.
async function telPickServer(key) {
  var info = telState.info || {};
  // A dropped connection clears info.server, so fall back to the config we
  // would resume. Without this, picking the config you are ALREADY on counted
  // as a switch and threw away the loaded chats.
  var current = info.server || info.resumeServer || '';
  if (key === current && info.connected) return;

  // Only a half-finished login is bound to the connection that started it:
  // Telegram ties phone_code_hash to it, so carrying one across is rejected as
  // an invalid code. The chats are NOT -- they belong to the Telegram account,
  // and the config is only the transport carrying it. Clearing them made a
  // switch look like being signed out, and cost a full reload on a link where
  // that is minutes.
  if (key !== current) {
    telState.codeHash = '';
    telState.codeVia = '';
    telState.codeEmail = '';
    telState.emailSent = '';
    telState.needPassword = false;
  }
  // A switch away from a live link: the backend drops that link itself, so
  // the switch does not wait behind whatever is running on it.
  if (key !== current && (info.connected || info.connecting)) {
    await telSwitchServer(key);
    return;
  }
  if (telState.busy) return;
  await telConnect(key);
}
window.telPickServer = telPickServer;

async function telSwitchServer(key) {
  telHistAbort();
  telState.cancelled = false;
  telState.cancelling = false;
  telState.server = key;
  telState.attempt = 1;
  var r = await telCall('/api/tel/connect', { server: key, lang: (typeof lang === 'string' ? lang : '') }, 'tel_err_connect');
  if (r) {
    await telRefreshInfo();
    telFollowConnect();
  }
  telRender();
}

// telRefreshBtnHTML is the countdown to the next automatic check, and the
// button that does it now. The seconds stay centered inside the refresh arrow.
function telRefreshBtnHTML(what) {
  var spin = telState.busy || telState.bg;
  return '<button class="tel-icon-btn tel-refresh-btn tel-timer-btn' + (spin ? ' spinning' : '') + '"' +
    (telState.busy ? ' disabled' : '') + ' title="' + telAttrQ(telT('tel_refresh')) +
    '" aria-label="' + telAttrQ(telT('tel_refresh')) + '"' + TEL_KEEP_FOCUS +
    ' onclick="telRefreshNow(\'' + what + '\')">' + icon('refresh') +
    '<span class="tel-timer-num" aria-hidden="true"></span></button>';
}

function telPaintCountdown() {
  var secs = Math.max(0, Math.ceil((telState.nextAt - Date.now()) / 1000));
  var text = telT('tel_next_check').replace('{n}', secs);
  document.querySelectorAll('.tel-timer-btn').forEach(function (btn) {
    btn.title = telT('tel_refresh') + ' — ' + text;
    var num = btn.querySelector('.tel-timer-num');
    if (num) num.textContent = secs;
  });
}

// telRenderCodeVia says which way Telegram sent the code. Telegram usually
// delivers it INSIDE an app the user is already signed in to rather than by
// SMS, and without saying so a delivered code looks like a missing one.
function telRenderCodeVia() {
  if (!telState.codeVia) return '';
  var k = 'tel_code_via_' + telState.codeVia;
  if (telState.codeVia === 'email' && telState.codeEmail) k = 'tel_code_via_email_to';
  var txt = telT(k);
  if (txt === k) return '';
  return '<div class="tel-hint" dir="auto">' +
    telEsc(txt).replace('{email}', function () { return telLTR(telEsc(telState.codeEmail)); }) + '</div>';
}

// telResume rebuilds the connection on the config we already had. Reading the
// key here rather than baking it into the markup keeps it out of an onclick
// string, where a server key would have to be escaped correctly every time.
function telResume() {
  var key = (telState.info || {}).resumeServer;
  if (key) telConnect(key);
}

window.telResume = telResume;

// telRenderLoading holds the first paint until the backend has answered.
function telRenderLoading() {
  return '<div class="tel-step"><div class="tel-step-head" dir="auto">' +
    telEsc(telT('tel_loading')) + '</div></div>';
}

// telCheckedServers reports whether the backend has actually looked at the
// configs yet, as opposed to simply not knowing.
function telCheckedServers() {
  if (telAutoChecked) return true;
  var all = ((telState.info || {}).servers) || [];
  return all.some(function (s) { return s.verified; });
}

// telAutoCheckServers looks once, by itself, the first time the section opens
// with nothing confirmed. Finding out costs a handful of queries and is what
// the user would press anyway.
var telAutoChecked = false;
function telAutoCheckServers() {
  if (telAutoChecked || telState.busy) return;
  var info = telState.info || {};
  if (info.connected || info.connecting) return;
  if (!(info.servers || []).length) return;        // nothing to check
  if (telCheckedServers()) { telAutoChecked = true; return; }
  telAutoChecked = true;
  telRecheck();
}

// telRenderProgress is the strip reporting the running operation and its live
// query count.
function telRenderProgress() {
  // No id: rendered on both surfaces, updated by class.
  return '<div class="tel-prog-wrap" dir="' + telUIDir() + '">' +
    '<button type="button" class="tel-prog-toggle" aria-expanded="false" aria-label="' +
    telEsc(telT('tel_progress_details')) + '" onclick="telToggleProgress()"></button>' +
    '<div class="tel-prog"><div class="tel-prog-fill"></div></div>' +
    // dir="auto", like every other line of text here: the strip sits inside
    // panes that are pinned to ltr for bubble sides, and without this the
    // Persian label inherited that and sat against the wrong edge.
    '<span class="tel-prog-label" dir="auto"></span></div>';
}

// telPhaseLabel names the step a connect is on. The first steps carry no
// message, so there is no total to count against and a bare number would say
// nothing about which part is slow.
function telPhaseLabel(phase) {
  if (!phase) return telT('tel_connecting');
  var txt = telT('tel_phase_' + phase);
  return txt === 'tel_phase_' + phase ? telT('tel_connecting') : txt;
}

function telFileTransfer() {
  var uploads = Array.from(telPendingUploads.values()).filter(function (item) { return item.controller; });
  if (uploads.length > 1) return {label: telT('tel_upload_multiple').replace('{n}', uploads.length), pct: 0};
  var upload = uploads[0];
  if (upload) return {label: telUploadProgressText(upload), pct: 100 * telUploadShownBytes(upload) / upload.file.size};
  for (var entry of telAttachments.values()) {
    if (entry.phase === 'loading' || entry.phase === 'retrying') {
      return {label: telT(entry.phase === 'retrying' ? 'tel_attachment_retrying' : 'tel_download_active') +
        (entry.total ? ' · ' + telAttachmentProgressText(entry) : ''), pct: telAttachmentPercent(entry)};
    }
  }
  return null;
}

// telPaintProgress updates the strip in place, never via a full render.
function telPaintProgress() {
  var info = telState.info || {};
  // Connecting counts: it runs on the backend, with no call in flight here.
  var connecting = !!info.connecting;
  // An ad fetch too: it is outside telOp so it never holds anyone up, but it
  // spends queries like any other round trip and must say so.
  var running = telState.busy || telState.bg || connecting || !!telState.adBusy;
  var label = '';
  if (telState.busy) label = telT(telState.busyLabel || 'tel_working');
  else if (telState.bg) label = telT(telState.bgLabel || 'tel_checking_new');
  else if (connecting) label = telPhaseLabel(info.phase);
  else if (telState.adBusy) label = telT('tel_loading_ad');
  // Which conversation this is for. Switching channels mid-fetch is otherwise
  // invisible: every step reads the same, so there is no way to tell that the
  // tap landed and the old fetch was dropped.
  // Which round trip of the action this is. A send is two or three; opening a
  // conversation is two; walking the conversation list is one per page.
  // Without it each bar reads as a fresh, unexplained wait.
  if (running && telState.stepTotal > 1) {
    label += ' · ' + telT('tel_step')
      .replace('{n}', Math.min(telState.stepNo, telState.stepTotal))
      .replace('{total}', telState.stepTotal);
    // No retry count here. The cell counters are PER MTPROTO MESSAGE, not per
    // step: one step sends several messages (the request, acks, gotd's own
    // traffic) and each restarts the count. Reading that as "the step started
    // over" labelled ordinary progress as a failed attempt. A real retry is
    // something only the backend knows -- it is the one that rebuilds the
    // connection and re-runs the call -- so it has to be reported from there,
    // not guessed from a counter that legitimately restarts.
  }
  if (running && telState.opTitle) {
    // Telegram's string, dropped into a Persian sentence. Two things are
    // needed, not one: telSafeText strips the bidi overrides a channel could
    // put in its own name to scramble the rest of the line, and the isolate
    // keeps a Latin-script name from dragging the punctuation around it to
    // the wrong side. U+2068 is first-strong, so a name in either script
    // lands the right way round inside an RTL label.
    label += ' — ⁨' + telSafeText(telState.opTitle) + '⁩';
  }
  if (connecting && telState.attempt > 1) {
    label += ' — ' + telT('tel_attempt') + ' ' + telState.attempt;
  }
  // Prefer buffered response bytes when sending and receiving overlap.
  // Cell acknowledgements describe the outbound request only.
  var showTunnelCounters = !telAboutCtl && !info.fileTransfer;
  var sent = info.sentCells || 0, total = info.totalCells || 0;
  // One login request spans several MTProto messages. Per-message counts
  // would repeatedly reset the code request's progress bar.
  var requestingCode = telState.busy && telState.busyLabel === 'tel_sending_code';
  var refreshingThread = telState.busy && telState.busyLabel === 'tel_refreshing';
  var receiving = running && showTunnelCounters && !requestingCode && info.downLeft > 0;
  var uploading = running && showTunnelCounters && !requestingCode && !refreshingThread && !receiving && total > 0 && sent < total;
  var pct = uploading ? Math.min(100, Math.round(sent * 100 / total)) : 0;
  if (uploading) {
    label += ' · ' + telT('tel_of_queries').replace('{n}', sent).replace('{total}', total);
  } else if (receiving) {
    label += ' · ' + telT('tel_receiving').replace('{n}', telFmtBytes(info.downLeft));
  } else if (running) {
    label += ' · ' + telT('tel_awaiting_reply');
  }
  var transfer = telFileTransfer();
  if (transfer) {
    running = true;
    label = transfer.label;
    pct = transfer.pct;
  }
  // Repainted here rather than left to a full render: during a long fetch only
  // this cheap paint runs, so a shield drawn while the link was down stayed red
  // after it came back.
  // The refresh button's spinner, repainted here for the same reason as the
  // shield: a background pass never goes through a full render, so the class
  // was set by whatever render happened to be running and then never cleared.
  // The result was a button spinning for ever with no progress bar under it.
  document.querySelectorAll('.tel-icon-btn.spinning, .tel-refresh-btn').forEach(function (b) {
    if (b.querySelector('.icon')) b.classList.toggle('spinning', !!(telState.busy || telState.bg));
  });
  document.querySelectorAll('.tel-shield').forEach(function (b) {
    b.classList.toggle('tel-shield-down', !info.connected);
    var t = telT(info.connected ? 'tel_change_server' : 'tel_reconnecting');
    b.title = t;
    b.setAttribute('aria-label', t);
  });
  // A render can replace both strips during the gap between operations.
  if (running) telState.lastProgress = { label: label, pct: pct };
  else if (telState.lastProgress) {
    label = telState.lastProgress.label;
    pct = telState.lastProgress.pct;
  }
  telProgShow(!!running);
  document.querySelectorAll('.tel-prog-wrap').forEach(function (w) {
    w.classList.toggle('known', pct > 0);
    var fill = w.querySelector('.tel-prog-fill');
    if (fill) fill.style.width = pct > 0 ? pct + '%' : '';
    var lb = w.querySelector('.tel-prog-label');
    // Blank means "between operations", and the strip is still up then -- a
    // bar with no text under it reads as broken, so keep the last label.
    if (lb && label && lb.textContent !== label) lb.textContent = label;
  });
}

/* One user action is usually several round trips -- the messages, then views,
   then reactions -- and each is its own operation with its own bar. On a
   degraded link they are tens of seconds each, so the strip looks continuous.
   On a working one they are a couple of hundred milliseconds, and a strip
   bound to each one strobes.
   So visibility is held: it stays up across the gap between operations, and
   once up it stays long enough to be read. */
var TEL_PROG_LINGER_MS = 2000;
var TEL_PROG_MIN_MS = 450;
var telProgOn = false;
var telProgExpanded = false;
try { telProgExpanded = localStorage.getItem('telProgExpanded') === '1'; } catch (e) { }

function telToggleProgress() {
  telProgExpanded = !telProgExpanded;
  try { localStorage.setItem('telProgExpanded', telProgExpanded ? '1' : '0'); } catch (e) { }
  telProgApply();
}

var telProgSince = 0;
var telProgHideAt = null;

// telProgShow owns the strip's visibility. telProgOn is the truth, re-applied
// on every paint so a full render (which rebuilds the strip without the class)
// does not drop it.
function telProgShow(on) {
  if (on) {
    if (telProgHideAt) { clearTimeout(telProgHideAt); telProgHideAt = null; }
    if (!telProgOn) { telProgOn = true; telProgSince = Date.now(); }
  } else if (telProgOn && !telProgHideAt) {
    var shown = Date.now() - telProgSince;
    telProgHideAt = setTimeout(function () {
      telProgHideAt = null;
      telProgOn = false;
      telState.lastProgress = null;
      telProgApply();
    }, Math.max(TEL_PROG_LINGER_MS, TEL_PROG_MIN_MS - shown));
  }
  telProgApply();
}

function telProgApply() {
  document.documentElement.classList.toggle('tel-prog-on', telProgOn);
  document.querySelectorAll('.tel-prog-wrap').forEach(function (w) {
    w.classList.toggle('on', telProgOn);
    w.classList.toggle('expanded', telProgExpanded);
    var toggle = w.querySelector('.tel-prog-toggle');
    if (toggle) toggle.setAttribute('aria-expanded', String(telProgExpanded));
  });
}

// Shared backend: the session is stored on the machine running the client, so
// everyone pointing a browser here gets the same account.
function telRenderSharedWarning() {
  return '<div class="tel-banner tel-banner-danger" dir="auto">' +
    '<b>' + telEsc(telT('tel_shared_title')) + '</b><br>' +
    telEsc(telT('tel_shared_body')) + '</div>';
}

// The app credentials form is prefilled with what is stored.
function telRenderCredentials(info) {
  var html = '<div class="tel-step">' +
    '<div class="tel-step-head" dir="auto">' + telEsc(telT('tel_creds_intro')) + '</div>' +
    '<label class="tel-label" for="telApiId" dir="auto">' + telEsc(telT('tel_api_id')) + '</label>' +
    '<input id="telApiId" class="tel-input" type="text" inputmode="numeric" dir="ltr" value="' +
    telAttrQ(info.apiId || '') + '">' +
    '<label class="tel-label" for="telApiHash" dir="auto">' + telEsc(telT('tel_api_hash')) + '</label>' +
    '<input id="telApiHash" class="tel-input" type="text" dir="ltr" autocomplete="off" value="' +
    telAttrQ(info.apiHash || '') + '">' +
    // Only where there is something to lose: on first entry there is no
    // session, and warning about signing out of an account nobody is in yet
    // reads as a threat for no reason.
    (info.hasSession ? '<div class="tel-banner tel-banner-warn" dir="auto">' +
      telEsc(telT('tel_creds_signout_confirm')) + '</div>' : '') +
    '<button class="tel-btn tel-btn-primary" onclick="telSaveCredentials()"' +
    (telState.busy ? ' disabled' : '') + '>' + telEsc(telT('tel_save')) + '</button>';
  if (telState.editCreds) {
    html += '<button class="tel-btn" onclick="telCancelCreds()">' + telEsc(telT('tel_cancel')) + '</button>';
  }
  // Back to the built-in key: only when this build has one and it is not
  // already the one in use.
  if (info.defaultAvailable && !info.defaultCredentials) {
    html += '<button class="tel-btn" onclick="telUseDefaultCredentials()">' +
      telEsc(telT('tel_use_default_creds')) + '</button>';
  }
  html += '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_creds_hint')) + '</div></div>';
  return html;
}

// Config picker: only servers that advertise the tunnel in signed metadata.
function telRenderPickServer(info) {
  var servers = (info.servers || []).filter(function (s) { return s.tunnel; });
  var connecting = telState.busy || !!info.connecting;
  var html = '<div class="tel-step">';
  if (!servers.length) {
    // Not knowing is not knowing there is none. Which configs carry the
    // tunnel lives in backend memory, so a restart wipes it and every config
    // reads as incapable -- condemning them before anyone has looked.
    if (!telCheckedServers()) {
      html += '<div class="tel-banner" dir="auto">' + telEsc(telT('tel_checking_servers')) + '</div></div>';
      return html;
    }
    html += '<div class="tel-banner" dir="auto">' + telEsc(telT('tel_no_server')) + '</div>';
    if ((info.servers || []).length) {
      html += '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_no_server_hint')) + '</div>';
    }
    html += '<button class="tel-btn" onclick="telRecheck()"' + (connecting ? ' disabled' : '') + '>' +
      telEsc(telT(telState.busy ? 'tel_rechecking' : 'tel_recheck')) + '</button></div>';
    return html;
  }
  // While connecting, asking the user to pick a config contradicts the
  // progress strip right above it.
  if (connecting) {
    html += '<div class="tel-step-head" dir="auto">' +
      telEsc(telT('tel_connecting_to').replace('{name}', telServerName(telState.server))) +
      '</div>';
  } else {
    // "To start…" is wrong when only switching servers.
    html += '<div class="tel-step-head" dir="auto">' +
      telEsc(telT(info.hasSession ? 'tel_pick_config_again' : 'tel_pick_config')) + '</div>';
  }
  html += '<div class="tel-srv-list">';
  servers.forEach(function (s) {
    // Only the config being connected to is worth showing mid-attempt.
    if (connecting && s.key !== telState.server) return;
    html += '<button type="button" class="tel-srv" onclick="telConnect(\'' + jsStr(s.key) + '\')"' +
      (connecting ? ' disabled' : '') + '>' +
      '<span class="tel-srv-shield">' + icon('shield') + '</span>' +
      '<span class="tel-srv-main"><span class="tel-srv-name" dir="auto">' +
      telEsc(s.name || s.key) + '</span>' +
      '<span class="tel-srv-dom" dir="ltr">' + telEsc(s.domain) + '</span></span>' +
      '</button>';
  });
  html += '</div>';
  if (connecting) {
    html += '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_connect_slow')) + '</div>' +
      '<button class="tel-btn" onclick="telCancelConnect()"' +
      (telState.cancelling ? ' disabled' : '') + '>' +
      telEsc(telT(telState.cancelling ? 'tel_cancelling' : 'tel_cancel')) + '</button>';
  } else {
    html += '<button class="tel-btn" onclick="telRecheck()">' + telEsc(telT('tel_recheck')) + '</button>';
  }
  html += '</div>';
  return html;
}

function telOwnCredentialsButton(info) {
  if (!info || !info.defaultCredentials) return '';
  return '<button type="button" class="tel-btn" onclick="telEditCredentials()">' +
    telEsc(telT('tel_use_own_creds')) + '</button>';
}

function telRenderLogin() {
  var html = '<div class="tel-step">';
  if (telState.needPassword) {
    html += '<div class="tel-step-head" dir="auto">' + telEsc(telT('tel_password_intro')) + '</div>';
    // Telegram stores the user's own reminder for exactly this moment.
    if (telState.passwordHint) {
      html += '<div class="tel-hint" dir="auto">' +
        telEsc(telT('tel_2fa_hint').replace('{hint}', telState.passwordHint)) + '</div>';
    }
    html += '<label class="tel-label" for="telPassword" dir="auto">' + telEsc(telT('tel_password')) + '</label>' +
      '<input id="telPassword" class="tel-input" type="password" autocomplete="off" dir="ltr">' +
      '<button class="tel-btn tel-btn-primary" onclick="telSignInPassword()"' +
      (telState.busy ? ' disabled' : '') + '>' + telEsc(telT('tel_continue')) + '</button></div>';
    return html;
  }
  if (!telState.codeHash) {
    var typed = telState.phone || '';
    if (typed.indexOf(telDialCode()) === 0) typed = typed.slice(telDialCode().length);
    var sel = telDialSelectHTML();
    html += '<div class="tel-step-head" dir="auto">' + telEsc(telT('tel_login_intro')) + '</div>' +
      '<label class="tel-label" for="telPhone" dir="auto">' + telEsc(telT('tel_phone')) + '</label>' +
      '<div class="tel-phone-row" dir="ltr">' + sel +
      '<input id="telPhone" class="tel-input" type="tel" inputmode="tel" dir="ltr" value="' +
      telAttrQ(typed) + '"></div>' +
      '<button class="tel-btn tel-btn-primary" onclick="telSendCode()"' +
      (telState.busy ? ' disabled' : '') + '>' + telEsc(telT('tel_send_code')) + '</button>' +
      '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_login_hint')) + '</div>' +
      telOwnCredentialsButton(telState.info) + '</div>';
    return html;
  }
  if (telState.codeVia === 'setupemail') return html + telRenderEmailSetup() + '</div>';
  html += '<div class="tel-step-head" dir="auto">' +
    telEsc(telT('tel_code_sent').replace('{phone}', telLTR(telState.phone))) + '</div>' +
    telRenderCodeVia() +
    '<label class="tel-label" for="telCode" dir="auto">' + telEsc(telT('tel_code')) + '</label>' +
    '<input id="telCode" class="tel-input" type="text" inputmode="numeric" autocomplete="one-time-code" dir="ltr">' +
    '<button class="tel-btn tel-btn-primary" onclick="telSignIn()"' +
    (telState.busy ? ' disabled' : '') + '>' + telEsc(telT('tel_continue')) + '</button>' +
    '<button class="tel-btn" onclick="telResendCode()"' + (telState.busy ? ' disabled' : '') + '>' +
    telEsc(telT('tel_resend')) + '</button>' +
    '<button class="tel-btn" onclick="telEditPhone()"' + (telState.busy ? ' disabled' : '') + '>' +
    telEsc(telT('tel_edit_phone')) + '</button>' +
    // "It came in your own Telegram" is only true of an in-app code.
    (telState.codeVia === '' || telState.codeVia === 'app'
      ? '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_code_hint')) + '</div>' : '') + '</div>';
  return html;
}

// telRenderEmailSetup is the step Telegram asks for instead of sending a code:
// add a login email, then type the code sent to it.
function telRenderEmailSetup() {
  var dis = telState.busy ? ' disabled' : '';
  var back = '<button class="tel-btn" onclick="telEditPhone()"' + dis + '>' +
    telEsc(telT('tel_edit_phone')) + '</button>';
  if (!telState.emailSent) {
    return '<div class="tel-step-head" dir="auto">' + telEsc(telT('tel_email_setup_intro')) + '</div>' +
      '<label class="tel-label" for="telEmail" dir="auto">' + telEsc(telT('tel_email')) + '</label>' +
      '<input id="telEmail" class="tel-input" type="email" inputmode="email" autocomplete="email" dir="ltr">' +
      '<button class="tel-btn tel-btn-primary" onclick="telSetupEmail()"' + dis + '>' +
      telEsc(telT('tel_send_code')) + '</button>' + back +
      '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_email_setup_hint')) + '</div>';
  }
  return '<div class="tel-step-head" dir="auto">' +
    telEsc(telT('tel_email_code_sent')).replace('{email}', function () { return telLTR(telEsc(telState.emailSent)); }) + '</div>' +
    '<label class="tel-label" for="telEmailCode" dir="auto">' + telEsc(telT('tel_code')) + '</label>' +
    '<input id="telEmailCode" class="tel-input" type="text" inputmode="numeric" autocomplete="one-time-code" dir="ltr">' +
    '<button class="tel-btn tel-btn-primary" onclick="telVerifyEmail()"' + dis + '>' +
    telEsc(telT('tel_continue')) + '</button>' +
    '<button class="tel-btn" onclick="telChangeEmail()"' + dis + '>' + telEsc(telT('tel_change_email')) + '</button>' +
    back;
}

// telThreadSub is the line under the open chat's name, as HTML: how many are
// in it -- or, with no count, what it is -- then the @username. One line cut
// with an ellipsis, so the end is what a phone loses: the count goes first.
// Each part is isolated so a Latin @id cannot reorder a Persian line.
function telThreadSub(peer) {
  if (peer.self) return '';
  if (peer.direct) return '<bdi>' + telEsc(telT('tel_direct_sub')) + '</bdi>';
  var n = telMembersLine(peer);
  var parts = ['<bdi>' + telEsc(n || telT('tel_kind_' + peer.kind)) + '</bdi>'];
  if (peer.username) parts.push('<bdi dir="ltr">@' + telEsc(peer.username) + '</bdi>');
  return parts.join(' · ');
}

// telUIDir is the interface's direction. The header line is in the UI's
// language; dir="auto" would take it from the @id's first letter instead.
function telUIDir() {
  return document.documentElement.dir === 'rtl' ? 'rtl' : 'ltr';
}

// telMembersLine is "12.3K subscribers" / "42 members", or '' when not known
// (or hidden). People and bots have none.
function telMembersLine(peer) {
  if (!peer || peer.direct || (peer.kind !== 'channel' && peer.kind !== 'group' && peer.kind !== 'forum')) return '';
  var n = peer.members || telState.members[telPeerKey(peer)] || 0;
  if (!n) return '';
  var sub = peer.kind === 'channel';
  if (n === 1) return telT(sub ? 'tel_subscribers_one' : 'tel_members_one');
  return telT(sub ? 'tel_subscribers_n' : 'tel_members_n').replace('{n}', telFmtCount(n));
}

// telHasFullInfo says whether a conversation has a full info to read -- a
// member count it may come without, and a description: channels and
// supergroups. Basic groups always come with their count; people, bots and
// direct messages have neither.
function telHasFullInfo(peer) {
  if (!peer || peer.direct) return false;
  if (peer.kind === 'channel' || peer.kind === 'forum') return true;
  return peer.kind === 'group' && !!peer.accessHash && String(peer.accessHash) !== '0';
}

// telNoteInfo keeps what an answer from /api/tel/members says: the count and
// the description. Whether anything on screen changed.
function telNoteInfo(key, r) {
  if (!r || !r.ok) return false;
  var was = JSON.stringify([telState.members[key], telState.about[key] || null]);
  // Not known any more: the count shown stays until the step replaces it,
  // but it is read again rather than trusted for the life of the page.
  telState.membersFresh[key] = !!r.known;
  if (r.known) telState.members[key] = r.members;
  // Never read (or the cache was cleared): nothing to show.
  if (r.aboutRead) telState.about[key] = { text: String(r.about || ''), fresh: !!r.aboutFresh };
  else delete telState.about[key];
  return JSON.stringify([telState.members[key], telState.about[key] || null]) !== was;
}

// telHasAbout says whether a conversation has a description to read: a
// channel's or group's (basic or super), or a person's or bot's bio. A
// channel's direct messages have none.
function telHasAbout(peer) {
  if (!peer || peer.direct) return false;
  return ['channel', 'forum', 'group', 'user', 'bot'].indexOf(peer.kind) >= 0;
}

// telAboutWord is the key of a description's words ('info', 'loading' or
// 'failed'): a person's is a bio.
function telAboutWord(key, what) {
  var kind = String(key).indexOf('user:') === 0 ? 'bio' : 'about';
  return what === 'failed' ? 'tel_' + kind + '_failed' : 'tel_' + what + '_' + kind;
}

function telInfoURL(peer) {
  return '/api/tel/members?kind=' + encodeURIComponent(peer.kind) +
    '&id=' + encodeURIComponent(peer.id) + '&accessHash=' + encodeURIComponent(peer.accessHash || 0);
}

// telLoadMembers reads the open chat's member count and description from the
// backend's cache. Never the link: telFetchMembers is the step that asks
// Telegram.
async function telLoadMembers() {
  var peer = telState.peer;
  if (!peer || peer.direct || (peer.kind !== 'channel' && peer.kind !== 'group' && peer.kind !== 'forum')) return;
  var key = telPeerKey(peer);
  try {
    var r = await telFetch(telInfoURL(peer));
    if (telNoteInfo(key, r) && telPeerKey(telState.peer) === key) telRender();
  } catch (e) { }
}
window.telLoadMembers = telLoadMembers;

// telInfoFlight is the full-info read in flight per conversation, so the
// chat's step and its info sheet share one call.
var telInfoFlight = {};

function telAskInfo(key, peer, about, signal) {
  if (telInfoFlight[key]) return telInfoFlight[key];
  var p = telCallQuiet('/api/tel/members', about ? { peer: peer, about: true } : { peer: peer }, signal);
  telInfoFlight[key] = p;
  var done = function () { if (telInfoFlight[key] === p) delete telInfoFlight[key]; };
  p.then(done, done);
  return p;
}

// telFetchMembers asks Telegram for a channel's member count when neither the
// list row nor the day's cache has one: one round trip, drawn as a step of
// opening the chat. The description comes in the same answer.
async function telFetchMembers(key, peer) {
  if (!telHasFullInfo(peer)) return;
  await telLoadMembers();
  // Moved on to another chat meanwhile: nobody is looking at this count.
  if (telPeerKey(telState.peer) !== key) return;
  if (peer.members || telState.membersFresh[key]) return;
  telStepsMore(telState.stepNo + 1);
  var r = await telBgOp('tel_loading_members', function () { return telAskInfo(key, peer, false); });
  if (telNoteInfo(key, r)) {
    if (telPeerKey(telState.peer) === key) telRender();
    telPaintAbout(key);
  }
}

// telAboutHTML is the description (or bio) part of the info sheet: the text
// as last read -- an old one too, when a new read fails -- and whether it is
// being read.
function telAboutHTML(key) {
  var a = telState.about[key], h = '';
  if (a && a.text) {
    h += '<div class="tel-profile-field"><div class="tel-profile-label" dir="auto">' + telEsc(telT(telAboutWord(key, 'info'))) + '</div>' +
      '<div class="tel-profile-about" dir="auto">' + telEsc(telSafeText(a.text)) + '</div></div>';
  }
  if (telState.aboutBusy[key]) {
    h += '<div class="tel-profile-note" dir="auto">' + telEsc(telT(telAboutWord(key, 'loading'))) + '</div>';
  } else if (telState.aboutFailed[key] && !a) {
    h += '<div class="tel-profile-note" dir="auto">' + telEsc(telT(telAboutWord(key, 'failed'))) + '</div>';
  }
  return h;
}

// telAboutShown says whether the info sheet open now is this conversation's.
function telAboutShown(key) {
  var el = document.getElementById('telProfileAbout');
  return !!el && el.getAttribute('data-key') === key;
}

function telPaintAbout(key) {
  if (!telAboutShown(key)) return;
  var el = document.getElementById('telProfileAbout');
  el.innerHTML = telAboutHTML(key);
}

// telAboutCtl cancels the description read in flight for an info sheet.
var telAboutCtl = null;

function telAboutAbort() {
  if (telAboutCtl) {
    try { telAboutCtl.abort(); } catch (e) { }
    telAboutCtl = null;
  }
}

// telProfileAbout brings the open info sheet's description or bio up to
// date: from the backend's cache, or -- when today's read has none -- one
// call to Telegram, which for a channel brings the member count with it. A failed read leaves the
// old text on screen. Closing the sheet before the call starts cancels it.
async function telProfileAbout(key, peer) {
  if (!telHasAbout(peer) || telState.aboutBusy[key]) return;
  try {
    if (telNoteInfo(key, await telFetch(telInfoURL(peer)))) {
      if (telPeerKey(telState.peer) === key) telRender();
      telPaintAbout(key);
    }
  } catch (e) { }
  var a = telState.about[key];
  if (a && a.fresh) return;
  if (!telAboutShown(key) || telFileTransfer()) return;
  telState.aboutBusy[key] = true;
  delete telState.aboutFailed[key];
  telPaintAbout(key);
  var r = null, skipped = false;
  try {
    // One tunnel: wait out whatever runs now. The chat's own step may be the
    // one running, and bring the description itself.
    for (var i = 0; i < 4; i++) {
      await telWhenIdle();
      if (!telAboutShown(key) || telFileTransfer()) { skipped = true; break; }
      a = telState.about[key];
      if (a && a.fresh) { skipped = true; break; }
      if (telState.busy || telState.bg) continue;
      var ctl = new AbortController();
      telAboutCtl = ctl;
      r = await telBgOp(telAboutWord(key, 'loading'), function () {
        return telAskInfo(key, peer, true, ctl.signal);
      });
      if (telAboutCtl === ctl) telAboutCtl = null;
      // Gave way to something the user did: not a failure.
      if (ctl.signal.aborted) skipped = true;
      break;
    }
  } finally {
    telState.aboutBusy[key] = false;
  }
  if (r) {
    if (telNoteInfo(key, r) && telPeerKey(telState.peer) === key) telRender();
  } else if (!skipped) {
    telState.aboutFailed[key] = true;
  }
  telPaintAbout(key);
}
window.telProfileAbout = telProfileAbout;

// ----- the conversation list -----

function telRenderDialogs() {
  var html = telSearchBarHTML('list', 'tel_search_chats') + telRenderTabs();
  var rows = telTabRows(telState.tab);
  if (!rows.length) {
    if (telState.busy || telState.bg) {
      html += '<div class="tel-empty" dir="auto">' + telEsc(telT('tel_loading')) + '</div>';
    } else if (telSearchFor('list')) {
      html += '<div class="tel-empty" dir="auto">' + telEsc(telT('tel_search_none')) + '</div>';
    } else if (telState.loadedOnce) {
      html += '<div class="tel-empty" dir="auto">' + telEsc(telT('tel_no_dialogs_tab')) + '</div>';
    } else {
      // Never a dead "loading…": the first fetch may have failed.
      html += '<div class="tel-empty" dir="auto">' + telEsc(telT('tel_no_dialogs')) + '</div>' +
        '<div class="tel-more"><button class="tel-btn tel-btn-primary" onclick="telLoadDialogs(true)">' +
        telEsc(telT('tel_reload_chats')) + '</button></div>';
    }
    return html;
  }
  html += '<div class="tel-list">';
  rows.forEach(function (d) {
    var key = telPeerKey(d.peer);
    var active = telPeerKey(telState.peer) === key;
    html += '<div class="tel-row' + (active ? ' active' : '') +
      '" onclick="telOpenPeer(\'' + jsStr(key) + '\')">' +
      telPeerAvatar(d.peer, 44) +
      '<span class="tel-row-main">' +
      '<span class="tel-row-top">' +
      (d.pinned ? '<span class="tel-pin">' + icon('pinned') + '</span>' : '') +
      '<span class="tel-row-title" dir="auto">' + telFlag(telEsc(telPeerTitle(d.peer) || key)) +
      (d.peer.direct ? ' · ' + telEsc(telT('tel_direct_short')) : '') + '</span>' +
      // Muted shows on the ROW, always -- not only as the unread badge's
      // colour. A silenced channel with nothing unread has no badge to tint,
      // so it read exactly like one that is still allowed to interrupt.
      (d.muted ? '<span class="tel-row-muted" title="' + telAttrQ(telT('tel_muted')) +
        '" aria-label="' + telAttrQ(telT('tel_muted')) + '">' + icon('bellOff') + '</span>' : '') +
      '</span>' +
      '<span class="tel-row-prev" dir="auto">' + (d.previewMedia && !d.preview ? telEsc(telMediaLabel({media:d.previewMedia})) : telFlag(telEsc(d.preview || ''))) + '</span>' +
      '</span>' +
      '<span class="tel-row-side">' +
      '<span class="tel-row-when">' + telEsc(telFmtWhen(d.when)) + '</span>' +
      (d.unread ? '<span class="tel-unread' + (d.muted ? ' muted' : '') + '">' +
        telEsc(d.unread > 99 ? '99+' : d.unread) + '</span>' : '') +
      '</span>' +
      '<button class="tel-icon-btn tel-row-menu" aria-label="' + telAttrQ(telT('tel_menu')) +
      '" onclick="event.stopPropagation();telRowMenu(\'' + jsStr(key) + '\')">' + icon('more') + '</button>' +
      '</div>';
  });
  html += '</div>';
  // Paging runs in the background; the button is for "now".
  if (telState.more) {
    html += '<div class="tel-more">' +
      '<button class="tel-btn" onclick="telLoadMoreNow()"' +
      (telState.morePending ? ' disabled' : '') + '>' +
      telEsc(telT(telState.morePending ? 'tel_loading_chats' : 'tel_load_more')) + '</button>' +
      '<span class="tel-hint" dir="auto">' + telEsc(telLoadedLine()) + '</span></div>';
  } else if (telState.dialogs.length) {
    html += '<div class="tel-more"><span class="tel-hint" dir="auto">' +
      telEsc(telLoadedLine()) + '</span></div>';
  }
  return html;
}

function telLoadedLine() {
  var n = telState.dialogs.length;
  // "of N" only while there is actually more to fetch. Telegram's count
  // includes conversations this client cannot show -- one whose entity never
  // arrives is dropped -- so the two numbers can differ by a few and never
  // meet. Saying "197 of 198" when 197 is everything there is reads as a
  // failure, and sent the user pressing a button that had nothing to get.
  if (telState.more && telState.total > n) {
    return telT('tel_loaded_of').replace('{n}', n).replace('{total}', telState.total);
  }
  return telT('tel_loaded_n').replace('{n}', n);
}

function telRenderTabs() {
  var html = '<div class="tel-tabs" data-no-swipe>';
  TEL_TABS.forEach(function (tb) {
    var n = telTabUnread(tb.key);
    var count = telTabRows(tb.key).length;
    html += '<button type="button" class="tel-tab' + (telState.tab === tb.key ? ' active' : '') +
      '" onclick="telSetTab(\'' + tb.key + '\')">' +
      telEsc(telT('tel_tab_' + tb.key)) +
      (count ? '<span class="tel-tab-n">' + telEsc(count) + '</span>' : '') +
      (n ? '<span class="tel-tab-dot" aria-hidden="true"></span>' : '') +
      '</button>';
  });
  html += '</div>';
  return html;
}

// ----- the open conversation -----

// telExpireTick takes self-destructed messages off the open conversation at
// their time, without waiting for anything else to redraw it.
function telExpireTick() {
  var peer = telState.peer;
  var th = peer && telState.threads[telPeerKey(peer)];
  if (!th) return;
  var now = Date.now() / 1000;
  var expired = function (m) { return m.expires && now >= m.expires; };
  if (!th.msgs.some(expired)) return;
  th.msgs = th.msgs.filter(function (m) { return !expired(m); });
  telRender();
}

// telVisibleMessages drops service messages (cached for the cursor, no bubble)
// and applies the search.
function telVisibleMessages(th) {
  var q = telSearchFor('thread');
  // Reset even when the new query has no slides to render.
  if (th.slideQuery !== q) {
    th.slideQuery = q;
    th.searchSlides = q ? new Map() : null;
  }
  var now = Date.now() / 1000;
  var live = th.msgs.filter(function (m) {
    return !m.service && !(m.expires && now >= m.expires);
  });
  if (!q) return live;
  var matches = new Set(), albums = new Set();
  live.forEach(function (m) {
    if ((m.text || '').toLowerCase().includes(q) || (m.from || '').toLowerCase().includes(q) ||
        (m.slides || []).some(function (slide) { return (slide.text || '').toLowerCase().includes(q); })) {
      matches.add(m.id);
      if (m.albumId && m.albumId !== '0') albums.add(m.albumId);
    }
  });
  return live.filter(function (m) { return matches.has(m.id) || albums.has(m.albumId); });
}

// telLinkClick intercepts a tap on a link inside a message, its buttons
// included.
//
// Going straight out to the browser is wrong twice over: it leaves the app on
// a link the user may only have wanted to read, and a Telegram link is
// something this section can open ITSELF. So it asks first -- copy, open
// outside, or open the channel here -- which is what the feed and the Mirror
// already do, through the same shared sheet.
function telLinkClick(e) {
  var a = e.target && e.target.closest ? e.target.closest('.tel-msg-text a, .tel-reply a, .tel-btns a') : null;
  if (!a) return;
  var url = a.getAttribute('href') || '';
  if (!url) return;
  e.preventDefault();
  e.stopPropagation();

  var extra = null;
  var tg = (typeof parseTgLink === 'function') ? parseTgLink(url) : null;
  if (telIsInvite(url)) {
    // Shows what the link leads to. Joining is a separate tap on that page.
    extra = { label: telT('tel_invite_show'), action: function () { telOpenInvite(url); } };
  } else if (tg && tg.user) {
    // A link to a post in the conversation already open is just a jump. Going
    // through resolve would spend a round trip to arrive where we are.
    var here = telState.peer && telState.peer.username &&
      telState.peer.username.toLowerCase() === String(tg.user).toLowerCase();
    if (here && tg.msgId) {
      telJumpToMsg(tg.msgId);
      return;
    }
    extra = {
      label: telT('tel_open_channel').replace('{u}', tg.user),
      // Opens it, and ONLY opens it. Reading a channel is not joining one,
      // and a tap on a link must never sign the user up to anything. Joining
      // is offered separately, once the user can see what they would join.
      action: function () { telOpenByUsername(tg.user, tg.msgId); },
    };
  }
  if (typeof showLinkSheet === 'function') showLinkSheet(url, extra);
  else if (typeof openExternal === 'function') openExternal(url);
}
window.telLinkClick = telLinkClick;

// ----------------------------------------------------- private invites -------

// telIsInvite mirrors the backend's reading of an invite link (t.me/+HASH,
// t.me/joinchat/HASH, tg://join?invite=HASH); the backend checks again.
function telIsInvite(s) {
  s = String(s || '').trim();
  // t.me/+NUMBER is a phone-number contact link, not an invite.
  var h = (/(?:\+|joinchat\/|invite=)([A-Za-z0-9_-]+)\/?$/.exec(s) || [])[1] || '';
  if (/^[0-9]+$/.test(h)) return false;
  return /^\+[A-Za-z0-9_-]{8,64}$/.test(s) ||
    /^(https?:\/\/)?(www\.)?(t\.me|telegram\.me|telegram\.dog)\/(\+|joinchat\/)[A-Za-z0-9_-]{8,64}\/?$/i.test(s) ||
    /^tg:\/\/join\?invite=[A-Za-z0-9_-]{8,64}$/i.test(s);
}

var telInvite = null; // {link, inv} of the preview on screen

// telOpenInvite reads where an invite link leads (one query) and shows it.
// Nothing is joined here.
async function telOpenInvite(link) {
  telCloseSheet();
  await telWhenIdle();
  var r = null;
  await telOp('tel_working', async function () {
    r = await telCall('/api/tel/invite', { link: link, action: 'check' }, 'tel_err_invite_invalid');
  });
  if (!r || !r.invite) { telRender(); return; }
  telInvite = { link: link, inv: r.invite };
  var inv = r.invite;
  var kind = telT(inv.channel ? 'tel_invite_channel' : 'tel_invite_group');
  var sub = [kind];
  if (inv.members) sub.push(telT('tel_invite_members').replace('{n}', inv.members));
  var h = '<div class="tel-invite">' + telAvatar(inv.title, 64, inv.thumb) +
    '<div class="tel-invite-title" dir="auto">' + telEsc(telSafeText(inv.title || '')) + '</div>' +
    '<div class="tel-invite-sub" dir="auto">' + sub.map(function (x) { return '<bdi>' + telEsc(x) + '</bdi>'; }).join(' · ') + '</div>' +
    (inv.about ? '<div class="tel-invite-about" dir="auto">' + telEsc(telSafeText(inv.about)) + '</div>' : '');
  if (inv.member && !inv.peek) {
    h += '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_invite_already')) + '</div>' +
      '<button class="tel-btn tel-btn-primary" onclick="telInviteOpenMember()">' + telEsc(telT('tel_open')) + '</button>';
  } else if (inv.peek) {
    // Telegram lets it be read for a while before deciding: both, Join first.
    h += '<button class="tel-btn tel-btn-primary" onclick="telJoinInvite()">' + telEsc(telT('tel_invite_join')) + '</button>' +
      '<button class="tel-btn" onclick="telInviteOpenMember()">' + telEsc(telT('tel_invite_peek')) + '</button>';
  } else {
    h += '<button class="tel-btn tel-btn-primary" onclick="telJoinInvite()">' +
      telEsc(telT(inv.needsRequest ? 'tel_invite_request' : 'tel_invite_join')) + '</button>';
  }
  telSheet(h + '</div>');
}
window.telOpenInvite = telOpenInvite;

function telInviteShow(peer) {
  var key = telPeerKey(peer);
  telThread(key).peer = peer;
  if (!telDialogFor(key)) telState.dialogs.unshift({ peer: peer, unread: 0, topMsg: 0, preview: '' });
  telOpenPeer(key);
}

function telInviteOpenMember() {
  telCloseSheet();
  if (telInvite && telInvite.inv && telInvite.inv.member) telInviteShow(telInvite.inv.member);
}
window.telInviteOpenMember = telInviteOpenMember;

// telJoinInvite joins through the previewed link (one query), on the user's
// tap only. A link that needs approval sends the request instead.
async function telJoinInvite() {
  if (!telInvite) return;
  var link = telInvite.link;
  telCloseSheet();
  await telWhenIdle();
  var r = null;
  await telOp('tel_working', async function () {
    r = await telCall('/api/tel/invite', { link: link, action: 'join' }, 'tel_err_generic');
  });
  telInvite = null;
  if (!r) { telRender(); return; }
  if (r.requested) {
    if (typeof showToast === 'function') showToast(telT('tel_invite_requested'));
    return;
  }
  if (r.peer) telInviteShow(r.peer);
}
window.telJoinInvite = telJoinInvite;

// telOpenByUsername resolves @name and opens that conversation here.
async function telOpenByUsername(user, msgId) {
  var opened = null;
  await telWhenIdle();
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/resolve', { username: user }, 'tel_err_username');
    if (!r || !r.peer) return;
    var key = telPeerKey(r.peer);
    opened = { key: key, peer: r.peer };
    if (!telDialogFor(key)) {
      // A row to come back to, placed by its newest message's time once the
      // history lands. Not a subscription: the list is ours, and
      // Telegram is not told anything by this.
      // visiting: opened by name or through a link, not subscribed to. The
      // join offer hangs off this, so it only appears where joining means
      // something.
      telState.dialogs.unshift({ peer: r.peer, unread: 0, topMsg: 0, preview: '', visiting: true, visitedAt: Date.now() });
    } else {
      var seen = telDialogFor(key);
      if (seen.visiting) seen.visitedAt = Date.now();
    }
    telSortDialogs();
    var th = telEnterThread(key, r.peer);
    var h = await telCall(telHistoryQuery(r.peer, { limit: TEL_HISTORY_PAGE }));
    th.fetched = true;
    if (h) {
      telMergeMessages(th, h.messages || [], !h.cached);
      telTouchPreview(key, th);
    }
    if (msgId) telState.jumpTo = msgId;
  });
  telRender();
  // Opened inline, so the member-count step of telOpenPeer runs here: after
  // the operation, which holds the link it needs.
  if (opened && telPeerKey(telState.peer) === opened.key) await telFetchMembers(opened.key, opened.peer);
}
window.telOpenByUsername = telOpenByUsername;

// telReadOnlyBarHTML is the bottom bar of a conversation we cannot write in,
// as in Telegram: mute or unmute it, and message the channel's admins when the
// channel takes direct messages.
function telReadOnlyBarHTML(peer) {
  var key = telPeerKey(peer);
  var d = telDialogFor(key);
  var html = '<div class="tel-ro-bar">';
  if (d) {
    html += '<button class="tel-ro-btn" onclick="telToggleMute(\'' + jsStr(key) + '\')">' +
      icon(d.muted ? 'bell' : 'bellOff') + '<span>' + telEsc(telT(d.muted ? 'tel_unmute' : 'tel_mute')) + '</span></button>';
  }
  if (peer.directId) {
    // Opening shows at once, on the button pressed, and can be cancelled.
    if (telDirectCtl) {
      html += '<button class="tel-ro-btn tel-ro-busy" onclick="telCancelDirect()">' + icon('loading') +
        '<span>' + telEsc(telT('tel_direct_opening')) + '</span><span class="tel-ro-cancel">' +
        telEsc(telT('tel_cancel')) + '</span></button>';
    } else {
      html += '<button class="tel-ro-btn" onclick="telOpenDirect()">' + icon('messenger') +
        '<span>' + telEsc(telT('tel_direct')) + '</span></button>';
    }
  }
  return html + '</div>';
}

var telDirectCtl = null;

function telCancelDirect() {
  if (telDirectCtl) telDirectCtl.abort();
}
window.telCancelDirect = telCancelDirect;

// telOpenDirect opens the conversation for writing to this channel's admins.
// One call the first time (then cached); a channel that charges Stars is
// explained instead, as this client does not pay.
async function telOpenDirect() {
  var ch = telState.peer;
  if (!ch || !ch.directId || telDirectCtl) return;
  var ctl = new AbortController();
  telDirectCtl = ctl;
  telRender();
  var direct = null;
  try {
    await telWhenIdle();
    if (ctl.signal.aborted) return;
    await telOp('tel_direct_opening', async function () {
      var r = await telCall('/api/tel/direct', { peer: ch }, 'tel_err_no_direct', ctl.signal);
      if (r && r.peer) direct = r.peer;
    });
  } finally {
    telDirectCtl = null;
    telRender();
  }
  if (!direct || ctl.signal.aborted) return;
  if (direct.paidStars > 0) {
    if (typeof showInfoDialog === 'function') showInfoDialog(telT('tel_direct_paid').replace('{n}', direct.paidStars));
    return;
  }
  var key = telPeerKey(direct);
  // No "visiting": that offers joining, and this is written to without it.
  if (!telDialogFor(key)) telState.dialogs.unshift({ peer: direct, unread: 0, topMsg: 0, preview: '' });
  await telOpenPeer(key);
}
window.telOpenDirect = telOpenDirect;

// telReplyHTML draws what a message is answering, the way every Telegram
// client does: a quoted strip above it.
//
// The data was already arriving and simply never shown, so channel posts that
// answer another post looked like they stood alone. Telegram sends the quoted
// text with the message when it has one; otherwise the original is looked up
// among the messages already loaded, and failing both the strip still says
// "this is a reply" rather than silently dropping the fact.
function telReplyHTML(m, th) {
  if (!m.replyTo && !m.replyQuote) return '';
  var text = m.replyQuote || '';
  var who = '';
  if (!text && th && !m.replyExternal && !(th.deleted && th.deleted.has(m.replyTo))) {
    var target = th.msgs.find(function (item) { return item.id === m.replyTo; });
    if (target) {
      text = target.text || telMediaLabel(target);
      who = target.from || '';
    }
  }
  var body = text ? telFlag(telEsc(telSafeText(text))) : telEsc(telT('tel_reply_to'));
  var jump = m.replyTo && !m.replyExternal ? ' role="button" tabindex="0"' +
    ' onclick="event.stopPropagation();telJumpToMsg(' + (m.replyTo | 0) + ')"' : '';
  return '<span class="tel-reply" dir="auto"' + jump +
    ' title="' + telAttrQ(telT('tel_reply_to')) + '">' +
    (who ? '<span class="tel-reply-who">' + telEsc(telSafeText(who)) + '</span>' : '') +
    '<span class="tel-reply-text">' + body + '</span></span>';
}

// telFwdHTML is the "Forwarded from" line Telegram puts on a forward.
function telFwdHTML(m) {
  if (!m.forwarded) return '';
  var label = m.fwd ? telT('tel_forwarded_from').replace('{name}', telSafeText(m.fwd)) : telT('tel_forwarded_msg');
  return '<span class="tel-fwd" dir="auto">' + icon('forward') + '<span>' + telEsc(label) + '</span></span>';
}

// telMediaLabel names an attachment in words, for a reply strip quoting a
// message that has no text of its own.
function telPreviewKind(m) {
  if (!m) return '';
  if ((m.albumId && m.albumId !== '0') || (m.slides && m.slides.length > 1)) return 'album';
  return m.slides && m.slides.length ? 'photo' : m.media || '';
}

function telMediaLabel(m) {
  var kind = telPreviewKind(m);
  if (!kind) return '';
  var k = telT('tel_media_' + kind);
  return k === 'tel_media_' + kind ? telT('tel_media_other') : k;
}

// telStatsHTML is a channel post's views and reactions, the way the feed shows
// them: a count with an eye, then each emoji with its own count.
function telStatsHTML(m) {
  var html = '';
  if (m.views) {
    html += '<span class="tel-views">' + icon('views') + telEsc(telFmtCount(m.views)) + '</span>';
  }
  return html;
}

// telReactionsHTML is a row of its own, under the message and above the time.
//
// Not part of the meta row: beside the timestamp a reaction on a short message
// like "hi" ended up alongside the text instead of under it, which is not
// where any Telegram client puts it.
function telReactionsHTML(m) {
  var html = '';
  if (m.reactions && m.reactions.length) {
    html += '<div class="tel-reacts">';
    m.reactions.forEach(function (r) {
      // A button, not a label: tapping sets this reaction, and tapping the one
      // already chosen takes it back -- the emoji is passed through telAttrQ
      // because it is Telegram's string, not ours.
      html += '<button type="button" class="tel-react' + (r.chosen ? ' chosen' : '') +
        '" onclick="event.stopPropagation();telReact(' + (m.id | 0) + ',\'' +
        jsStr(r.emoji) + '\')">' + telEsc(telSafeText(r.emoji)) +
        '<span class="tel-react-n">' + telEsc(telFmtCount(r.count)) + '</span></button>';
    });
    html += '</div>';
  }
  return html;
}

// telReact sets or clears this account's reaction on one message.
//
// Drawn before it is sent, like the message ticks: a reaction that waits half
// a minute for a DNS round trip before showing anything feels broken. Telegram
// then answers with the real counts and those replace the guess -- including
// when it refuses, so a reaction the channel does not allow springs back
// instead of lingering as a count that is not there.
async function telReact(msgID, emoji) {
  var peer = telState.peer;
  if (!peer) return;
  var th = telThread(telPeerKey(peer));
  var m = null;
  for (var i = 0; i < th.msgs.length; i++) {
    if (th.msgs[i].id === msgID) { m = th.msgs[i]; break; }
  }
  if (!m) return;
  var before = (m.reactions || []).map(function (r) { return { emoji: r.emoji, count: r.count, chosen: r.chosen }; });
  var mine = before.filter(function (r) { return r.chosen; })[0];
  var want = (mine && mine.emoji === emoji) ? '' : emoji; // tapping your own takes it back
  m.reactions = telGuessReactions(before, emoji, want !== '');
  telRender();

  var r = await telCall('/api/tel/react', { peer: peer, msgId: msgID, emoji: want }, 'tel_err_generic');
  if (!r) {
    m.reactions = before; // refused, or the link went: undo the guess
    telRender();
    return;
  }
  if (Array.isArray(r.reactions)) m.reactions = r.reactions;
  telRender();
}
window.telReact = telReact;

// telGuessReactions is the optimistic count: one off the old choice, one onto
// the new, and a reaction that falls to zero disappears.
function telGuessReactions(list, emoji, adding) {
  var out = [];
  var found = false;
  list.forEach(function (r) {
    var c = r.count, chosen = false;
    if (r.chosen) c -= 1;              // whatever was picked before is released
    if (r.emoji === emoji) {
      found = true;
      if (adding) { c += 1; chosen = true; }
    }
    if (c > 0) out.push({ emoji: r.emoji, count: c, chosen: chosen });
  });
  if (adding && !found) out.push({ emoji: emoji, count: 1, chosen: true });
  return out;
}

// telFmtCount shortens the big numbers a channel carries.
function telFmtCount(n) {
  n = Number(n) || 0;
  if (n >= 1000000) return (n / 1000000).toFixed(n % 1000000 === 0 ? 0 : 1) + 'M';
  if (n >= 1000) return (n / 1000).toFixed(n % 1000 === 0 ? 0 : 1) + 'K';
  return String(n);
}

function telMediaHTML(m, peer) {
  if (!m.media) return '';
  if (peer && telCanGetAttachment(peer, m)) return telAttachmentHTML(m, peer);
  var label = telT('tel_media_' + m.media);
  if (label === 'tel_media_' + m.media) label = telT('tel_media_other');
  if (m.mediaName) label += ': ' + telSafeText(m.mediaName);
  if (m.mediaSize) label += ' · ' + telFmtBytes(m.mediaSize);
  // Still viewable in Telegram, once, for a time; expired kinds say so already.
  if (m.timed && !/_expired$/.test(m.media)) label += ' · ' + telT('tel_media_timed');
  return '<span class="tel-media-chip">' + icon(TEL_MEDIA_ICON[m.media] || 'paperclip') +
    '<span dir="auto">' + telEsc(label) + '</span></span>';
}

function telCanGetAttachment(peer, m) {
  if (!telState.authorized || !peer || !m || peer.protected || m.protected || m.timed || m.expires ||
      !Number.isSafeInteger(m.id) || m.id <= 0 ||
      !/^(photo|file|video|videonote|voice|audio|sticker|gif)$/.test(m.media)) return false;
  var dialog = telDialogFor(telPeerKey(peer));
  return !(dialog && dialog.peer.protected);
}

// Entries belong to one open chat. Only the server persists downloaded bytes.
var telAttachments = new Map();
var telRestoreQueue = Promise.resolve();

function telAttachmentKey(m) {
  return m.slideId ? m.id + ':' + m.slideId : m.id;
}

function telAttachmentDOMID(key) {
  return 'tel-attachment-' + String(key).replace(':', '-');
}

function telAttachmentKeyOf(card) {
  var key = card.dataset.telAttachment;
  return key.includes(':') ? key : Number(key);
}

function telAttachmentArg(key) {
  return typeof key === 'number' ? key : "'" + key + "'";
}

function telSlideMessage(m, slide) {
  return Object.assign({}, m, slide, { media: 'photo', slideId: slide.mediaId,
    photoQualities: slide.photoQualities || [] });
}

function telFindAttachment(key, messages) {
  var parts = String(key).split(':');
  var id = Number(parts[0]);
  var m = messages ? messages.get(id) : telFindMsg(id);
  if (!m || parts.length === 1) return m;
  var slide = (m.slides || []).find(function (s) { return s.mediaId === parts[1]; });
  return slide ? telSlideMessage(m, slide) : null;
}

function telDropAttachment(id) {
  var entry = telAttachments.get(id);
  if (!entry) return;
  clearTimeout(entry.timer);
  telAttachments.delete(id);
  if (entry.controller) entry.controller.abort();
  if (entry.url) {
    var viewer = document.querySelector('#mediaLightbox [src]');
    if (viewer && viewer.src === entry.url) closeMediaLightbox();
    URL.revokeObjectURL(entry.url);
  }
}

function telClearAttachments() {
  telAttachments.forEach(function (_, id) { telDropAttachment(id); });
}

function telAttachmentMatches(entry, peer, m) {
  var resolvedSticker = entry && m && entry.media === 'sticker' && m.mediaId && entry.resolvedMediaId === m.mediaId;
  return entry && telCanGetAttachment(peer, m) && entry.account === telPageAccount &&
    entry.peer === telPeerKey(peer) && entry.media === m.media && entry.mediaSpoiler === m.mediaSpoiler &&
    (entry.mediaId === m.mediaId || resolvedSticker) &&
    (entry.editDate || 0) === (m.editDate || 0) &&
    (entry.filename === m.mediaName || resolvedSticker) &&
    (entry.size === m.mediaSize || !!(resolvedSticker && entry.blob && entry.blob.size === m.mediaSize));
}

function telAttachmentActive(entry) {
  return telAttachments.get(entry.id) === entry &&
    telAttachmentMatches(entry, telState.peer, telFindAttachment(entry.id));
}

function telSyncAttachments(pane) {
  if (!telState.peer) { telClearAttachments(); return; }
  var messages = new Map();
  telThread(telPeerKey(telState.peer)).msgs.forEach(function (m) { messages.set(m.id, m); });
  telAttachments.forEach(function (entry, id) {
    if (!telAttachmentMatches(entry, telState.peer, telFindAttachment(id, messages))) telDropAttachment(id);
  });
  pane.querySelectorAll('[data-tel-attachment]').forEach(function (card) {
    var id = telAttachmentKeyOf(card);
    var m = telFindAttachment(id, messages);
    if (telAttachments.has(id) || !telCanGetAttachment(telState.peer, m)) return;
    var entry = { id: id, msgId: m.id, slideId: m.slideId, peer: telPeerKey(telState.peer), account: telPageAccount,
      media: m.media, mediaSpoiler: m.mediaSpoiler, mediaId: m.mediaId, editDate: m.editDate, size: m.mediaSize, filename: m.mediaName, phase: 'checking' };
    var remembered = telThread(entry.peer).photoQuality;
    var choice = remembered && remembered.get(entry.id);
    var quality = choice && choice.mediaId === m.mediaId &&
      telPhotoQualities(m).find(function (q) { return q.id === choice.quality; });
    entry.explicitPhotoQuality = !!quality;
    entry.restorePhoto = m.media === 'photo' && !!m.mediaId && !quality;
    quality = quality || telDefaultPhotoQuality(entry, m);
    if (quality) {
      entry.quality = telPhotoQualityKey(m, quality);
      entry.requestSize = quality.size;
    }
    telAttachments.set(id, entry);
    // A long history should not open a connection per bubble at once.
    telRestoreQueue = telRestoreQueue.then(function () {
      if (telAttachmentActive(entry) && entry.phase === 'checking')
        return telAttachmentRequest(entry, 'statusOnly');
    });
  });
}

function telMediaCovered(entry) {
  return entry.phase === 'ready' && !entry.revealed &&
    (entry.mediaSpoiler === true || entry.mediaSpoiler === null);
}

// A covered photo contributes only four averaged colors. Never put its
// original URL in the DOM or run a full-size blur on every scroll frame.
var telSpoilerWork = Promise.resolve();
function telSpoilerColors(entry, m) {
  if (entry.media !== 'photo' || entry.spoilerSample === entry.url ||
      !entry.blob || entry.blob.type !== 'image/jpeg' || entry.blob.size > 2 * 1024 * 1024 ||
      !(m.mediaWidth * m.mediaHeight <= 4000000) || typeof createImageBitmap !== 'function') return;
  var blob = entry.blob;
  entry.spoilerSample = entry.url;
  entry.spoilerColors = '';
  telSpoilerWork = telSpoilerWork.then(async function () {
    if (!telAttachmentActive(entry) || !telMediaCovered(entry) || entry.blob !== blob) return;
    var bitmap = await createImageBitmap(blob, {resizeWidth:2, resizeHeight:2, resizeQuality:'high'});
    try {
      if (bitmap.width !== 2 || bitmap.height !== 2 || !telAttachmentActive(entry) ||
          !telMediaCovered(entry) || entry.blob !== blob) return;
      var canvas = document.createElement('canvas');
      canvas.width = canvas.height = 2;
      var ctx = canvas.getContext('2d');
      ctx.drawImage(bitmap, 0, 0);
      var rgba = ctx.getImageData(0, 0, 2, 2).data;
      var colors = '';
      for (var i = 0; i < 4; i++) {
        colors += '--veil' + i + ':rgb(' + rgba[i*4] + ',' + rgba[i*4+1] + ',' + rgba[i*4+2] + ');';
      }
      entry.spoilerColors = colors;
      var card = document.getElementById(telAttachmentDOMID(entry.id));
      var veil = card && card.querySelector('.tel-media-spoiler');
      if (veil) veil.style.cssText = colors;
    } finally { if (bitmap.close) bitmap.close(); }
  }).catch(function () { /* Keep the opaque fallback on older WebViews. */ });
}

function telAttachmentHTML(m, peer) {
  var key = telAttachmentKey(m);
  var entry = telAttachments.get(key);
  if (!telAttachmentMatches(entry, peer, m)) entry = null;
  var phase = entry ? entry.phase : 'idle';
  var previewKind = phase === 'ready' ? telAttachmentPreviewKind(entry) : '';
  var sizedPreview = /^(photo|video|gif)$/.test(m.media);
  var sizeClass = sizedPreview ? ' tel-sized-media' : '';
  var image = previewKind === 'image' || (phase !== 'ready' && m.media === 'photo');
  var loading = phase === 'loading' || phase === 'retrying';
  var card = '<div id="' + telAttachmentDOMID(key) + '" data-tel-attachment="' + key +
    '" class="tel-attachment media-card media-' + (image ? 'image' : 'file') + (m.media === 'sticker' ? ' tel-sticker-card' : '') + (loading ? ' downloading' : '') + '">';
  function button(action, label, glyph, css, content) {
    var title = telAttrQ(action === 'reveal' ? label : telT(label));
    return '<button type="button" class="' + css + '" aria-label="' + title + '" title="' + title +
      '" onclick="event.stopPropagation();telAttachmentAction(' + telAttachmentArg(key) + ',\'' + action + '\')">' +
      (content || icon(glyph)) + '</button>';
  }
  var name = telEsc(telSafeText((entry && entry.name) || m.mediaName || telT('tel_media_' + m.media)));
  var quality = entry && (phase === 'idle' ? telDefaultPhotoQuality(entry, m) : telCurrentPhotoQuality(entry, m));
  var size = quality ? quality.size : (entry && entry.requestSize || m.mediaSize);
  var detail = size ? telEsc(telFmtBytes(size)) : '';
  var actions;
  var bar = '';
  var videoBox = /^(video|gif|videonote)$/.test(m.media);
  var videoClass = 'tel-inline-player tel-video-preview' + sizeClass + (m.media === 'videonote' ? ' tel-video-note' : '');
  if (phase === 'ready') {
    actions = '';
    if (telMediaCovered(entry)) {
      var reveal = telIsFa() ? 'نمایش رسانه' : 'Reveal media';
      if (entry.media === 'photo' && typeof telSpoilerColors === 'function') telSpoilerColors(entry, m);
      var veil = '<span class="tel-veil-label">' + icon('eyeOff') + telEsc(reveal) + '</span>';
      var cover = button('reveal', reveal, '', 'tel-media-spoiler tel-sized-media', veil);
      if (entry.spoilerColors && entry.spoilerSample === entry.url)
        cover = cover.replace('<button ', '<button style="' + entry.spoilerColors + '" ');
      return card + cover + '</div>';
    }
    detail = telEsc(telFmtBytes(entry.blob.size));
    if (m.media === 'sticker' && typeof telStickerReadyHTML === 'function') {
      var sticker = telStickerReadyHTML(entry, m);
      if (sticker) return card + sticker + '</div>';
    }
    var src = telAttrQ(entry.url || '');
    if (previewKind === 'video') {
      var loop = m.media === 'gif';
      var player = '<video playsinline preload="metadata"' +
        (loop ? ' autoplay muted loop' : '') + ' src="' + src +
        '" aria-hidden="true" onerror="telAttachmentPreviewFailed(this)"></video>';
      return card + '<div class="' + videoClass + '">' + player +
        button('open', 'media_play', 'play', 'tel-video-play') + '</div></div>';
    }
    if (previewKind === 'audio' && entry.url)
      actions = button('open', 'media_play', 'play', 'media-action-icon');
    if (m.media === 'file' && telCanOpenDocument(entry)) {
      var file = '<span class="media-file-icon">' + icon(TEL_MEDIA_ICON.file) + '</span>' +
        '<span class="media-file-info"><span class="media-file-name" dir="auto">' + name +
        '</span><span class="media-file-size">' + detail + '</span></span>' + icon('link');
      return card + button('open', 'media_open', '', 'tel-file-open', file) + '</div>';
    }
  } else if (phase === 'cancelling') {
    actions = '<span role="status">' + telEsc(telT('tel_cancelling')) + '</span>';
    detail = '';
  } else if (!entry || phase === 'checking') {
    actions = '';
  } else if (loading) {
    detail = telEsc((phase === 'loading' ? '' : telT('tel_attachment_' + phase) + ' · ') + telAttachmentProgressText(entry));
    bar = '<div class="media-progress-bar media-progress-bar-thin"><div class="media-progress-fill" style="width:' +
      telAttachmentPercent(entry) + '%;' + (entry.received > 0 ? 'min-width:2px' : '') + '"></div></div>';
    if (entry.mutating) actions = '';
    else actions = button('cancel', 'tel_cancel', 'close', image ? 'media-cancel-btn' : 'media-file-btn media-file-btn-cancel');
  } else {
    actions = button('download', 'download', 'download', image ? 'media-action' : 'media-file-btn',
      image ? icon('download') + '<span class="media-meta">' + [name, detail].filter(Boolean).join(' · ') + '</span>' : '');
    if (!entry.mutating && /^(idle|paused)$/.test(phase) && telCanPickPhotoQuality(m)) {
      actions = '<div class="tel-photo-actions">' + actions +
        button('quality', 'tel_photo_quality', 'settings', 'media-action tel-photo-quality') + '</div>';
    }
  }
  if (m.media === 'sticker' && phase !== 'ready') {
    var emoji = m.mediaName && m.mediaName.length <= 24 ? telEsc(telSafeText(m.mediaName)) : icon('heart');
    return card + '<div class="tel-sticker-pending"><span aria-hidden="true">' + emoji +
      '</span><div class="tel-sticker-download">' + actions + '<small>' + detail + '</small></div>' + bar + '</div></div>';
  }
  if (videoBox && phase !== 'ready') {
    return card + '<div class="' + videoClass + ' tel-video-placeholder">' +
      '<div class="media-progress-text">' + detail + bar + '</div>' + actions + '</div></div>';
  }
  if (image) {
    var preview = actions;
    if (previewKind === 'image') preview = button('open', 'media_open', '', 'tel-photo-open',
      '<img class="media-image-loaded" alt="' + telAttrQ(entry.name || telT('tel_media_photo')) +
      '" src="' + telAttrQ(entry.url) + '" onerror="telAttachmentPreviewFailed(this)">');
    if (loading) preview = '<div class="media-progress-overlay">' + bar +
      '<span class="media-progress-text">' + detail + '</span><div class="media-file-actions">' + actions + '</div></div>';
    var previewClass = 'media-image-preview' + (sizedPreview ? ' tel-photo-box' + sizeClass : '');
    var sizeHint = !loading && phase !== 'ready' && size ? ' data-size="' + telAttrQ(telFmtBytes(size)) + '"' : '';
    return card + '<div class="' + previewClass + '"' + sizeHint + '>' + preview + '</div></div>';
  }
  return card + '<div class="media-file-icon">' + icon(TEL_MEDIA_ICON[m.media]) + '</div><div class="media-file-info">' +
    '<span class="media-file-name" dir="auto">' + name + '</span><span class="media-file-size" dir="auto">' + detail +
    '</span>' + bar + '</div><div class="media-file-actions">' + actions + '</div></div>';
}

function telCanOpenDocument(entry) {
  return entry.blob.type === 'application/pdf';
}

function telAttachmentPreviewKind(entry) {
  if (entry.previewFailed || entry.media === 'sticker') return '';
  var mime = entry.blob.type;
  if (/^image\/(jpeg|png|gif|webp|avif|bmp|x-icon)$/.test(mime)) return 'image';
  if (/^(video\/(mp4|webm|ogg|quicktime|x-m4v)|application\/ogg)$/.test(mime))
    return entry.media === 'voice' || entry.media === 'audio' ? 'audio' : 'video';
  if (/^audio\/(mpeg|mp4|ogg|opus|x-opus\+ogg|webm|wav|x-wav|flac|x-flac|aac|x-m4a|wave)$/.test(mime)) return 'audio';
  return '';
}

function telAttachmentPreviewFailed(element) {
  var card = element.closest('[data-tel-attachment]');
  var entry = card && telAttachments.get(telAttachmentKeyOf(card));
  if (!entry || !telAttachmentActive(entry) || element.src !== entry.url) return;
  entry.previewFailed = true;
  telPaintAttachment(entry);
}

function telAttachmentPercent(entry) {
  return entry.total ? Math.floor(100 * entry.received / entry.total) : 0;
}

function telAttachmentProgressText(entry) {
  if (entry.phase === 'loading' && !entry.received) {
    var stage = entry.stage;
    if (stage === 'queued') return telT('tel_attachment_queued');
    if (stage === 'receiving') return telT('tel_attachment_receiving');
    return telT('tel_attachment_preparing');
  }
  return entry.total ? telAttachmentPercent(entry) + '% · ' + telT('tel_attachment_progress')
    .replace('{received}', telFmtBytes(entry.received)).replace('{remaining}', telFmtBytes(entry.total - entry.received)) : telT('downloading');
}

function telPaintAttachment(entry) {
  var card = document.getElementById(telAttachmentDOMID(entry.id));
  if (!card || !telAttachmentActive(entry)) return;
  var saved = telCaptureScroll('telMsgs');
  card.outerHTML = telAttachmentHTML(telFindAttachment(entry.id), telState.peer);
  if (saved) telRestoreScroll('telMsgs', saved, true, true);
  telPaintProgress();
}

function telPhotoQualities(m) {
  if (!m || m.media !== 'photo' || !Array.isArray(m.photoQualities)) return [];
  return m.photoQualities.filter(function (q) {
    return q && /^[a-z]$/.test(q.id) && Number.isSafeInteger(q.size) && q.size > 0;
  });
}

function telCanPickPhotoQuality(m) {
  return m && m.media === 'photo' && (!Array.isArray(m.photoQualities) || telPhotoQualities(m).length > 1);
}

function telPhotoQualityKey(m, quality) {
  // The smallest variant shares the legacy cache key.
  var first = telPhotoQualities(m)[0];
  return first && first.id === quality.id ? '' : quality.id;
}

function telPhotoDimensions(q) {
  return q.width > 0 && q.height > 0 ? (Number(q.width) + ' × ' + Number(q.height)) : '';
}

var telPhotoPreference = null;
var telPhotoPreferenceWrites = Promise.resolve();

function telDefaultPhotoQuality(entry, m) {
  var options = telPhotoQualities(m);
  if (!options.length) return null;
  if (entry.explicitPhotoQuality) return telCurrentPhotoQuality(entry, m) || options[0];
  var preferred = telPhotoPreference || (telState.info && telState.info.photoQuality);
  if (!preferred) return options[0];
  var same = options.find(function (q) { return q.id === preferred.id; });
  if (same) return same;
  if (!Number.isFinite(preferred.edge) || preferred.edge <= 0) return options[0];
  return options.reduce(function (best, q) {
    var edge = Math.max(q.width, q.height);
    return edge > 0 && Math.abs(edge - preferred.edge) < Math.abs(Math.max(best.width, best.height) - preferred.edge) ? q : best;
  });
}

function telCurrentPhotoQuality(entry, m) {
  var options = telPhotoQualities(m);
  return entry.quality ? options.find(function (q) { return q.id === entry.quality; }) : options[0];
}

async function telPhotoQualityMenu(id, host) {
  var entry = telAttachments.get(id);
  var m = telFindAttachment(id);
  if (!entry || !telAttachmentActive(entry) || entry.mutating ||
      !/^(idle|paused|ready)$/.test(entry.phase) || !telCanPickPhotoQuality(m)) return;
  if (!Array.isArray(m.photoQualities)) {
    if (entry.loadingPhotoQualities) return;
    entry.loadingPhotoQualities = true;
    telCloseSheet();
    try {
      var peer = telState.peer;
      await telWhenIdle();
      if (!telAttachmentActive(entry) || (host && !host.isConnected)) return;
      if (!Array.isArray(telFindMsg(id).photoQualities)) {
        // Older caches predate photo sizes. Read only the requested message.
        var r = await telOp('tel_loading_messages', function () {
          telHistCtl = new AbortController();
          return telCall(telHistoryQuery(peer, { offsetId: id + 1, limit: 1 }), undefined, undefined, telHistCtl.signal);
        });
        if (!r || !telAttachmentActive(entry) || (host && !host.isConnected)) return;
        var fresh = (r.messages || []).find(function (item) { return item.id === id; });
        if (!fresh) { showToast(telT('tel_err_msg_not_found')); return; }
        telMergeMessages(telThread(entry.peer), [fresh], !r.cached);
        telRender();
      }
      if (!telAttachmentActive(entry) || document.getElementById('telSheet')) return;
      m = telFindMsg(id);
      var control = host && host.querySelector('.tel-lightbox-quality');
      if (telPhotoQualities(m).length < 2) {
        if (control) control.remove();
        showToast(telT('tel_photo_one_quality'));
        return;
      }
      if (control) control.textContent = telPhotoDimensions(telCurrentPhotoQuality(entry, m) || {}) || telT('tel_photo_quality');
    } finally { entry.loadingPhotoQualities = false; }
  }
  var qualities = telPhotoQualities(m);
  var current = entry.phase === 'idle' ? telDefaultPhotoQuality(entry, m) : telCurrentPhotoQuality(entry, m);
  telSheet('<div class="tel-sheet-head">' + telEsc(telT('tel_photo_quality')) + '</div>' + qualities.map(function (q, i) {
    var dimensions = telPhotoDimensions(q);
    var selected = current && q.id === current.id;
    return '<button type="button" class="tel-sheet-item tel-quality-choice' + (selected ? ' tel-sheet-on' : '') +
      '" aria-pressed="' + !!selected + '" onclick="telChoosePhotoQuality(' + telAttachmentArg(id) + ',' + i + ')">' +
      icon(selected ? 'success' : 'download') + '<span class="tel-quality-measurements">' +
      (dimensions ? '<bdi>' + telEsc(dimensions) + '</bdi> · ' : '') +
      '<bdi>' + telEsc(telFmtBytes(q.size)) + '</bdi></span></button>';
  }).join(''), host);
}

function telPreparePhotoDownload(entry, m, quality) {
  var chosen = telPhotoQualityKey(m, quality);
  if ((entry.quality || '') === chosen) return entry;
  telDropAttachment(entry.id);
  var next = { id: entry.id, msgId: entry.msgId, slideId: entry.slideId, peer: entry.peer, account: entry.account, media: entry.media,
    mediaSpoiler: entry.mediaSpoiler, revealed: entry.revealed,
    mediaId: entry.mediaId, editDate: entry.editDate, size: entry.size, filename: entry.filename,
    phase: 'idle', quality: chosen, requestSize: quality.size, explicitPhotoQuality: entry.explicitPhotoQuality };
  telAttachments.set(next.id, next);
  return next;
}

function telChoosePhotoQuality(id, i) {
  var entry = telAttachments.get(id);
  var m = telFindAttachment(id);
  var quality = telPhotoQualities(m)[i];
  if (!quality || !entry || !telAttachmentActive(entry) || entry.mutating ||
      !/^(idle|paused|ready)$/.test(entry.phase)) return;
  telPhotoPreference = { id: quality.id, edge: Math.max(quality.width, quality.height) };
  var thread = telThread(entry.peer);
  thread.photoQuality = thread.photoQuality || new Map();
  thread.photoQuality.set(id, { mediaId: m.mediaId, quality: quality.id });
  var body = Object.assign({}, telPhotoPreference, { peer: telState.peer, msgId: m.id, slideId: m.slideId,
    mediaId: m.mediaId, photoQuality: telPhotoQualityKey(m, quality) });
  telPhotoPreferenceWrites = telPhotoPreferenceWrites.then(async function () {
    try {
      var r = await telFetch('/api/tel/photo-quality', Object.assign(telPost(body), { keepalive: true }), true);
      if (!r.ok) showToast(telT('tel_err_generic'));
    } catch (e) { showToast(telT('tel_err_generic')); }
  });
  telCloseSheet();
  var previous = entry;
  entry = telPreparePhotoDownload(entry, m, quality);
  entry.explicitPhotoQuality = true;
  entry.restorePhoto = false;
  if (entry !== previous) entry.phase = 'checking';
  telRender();
  if (entry !== previous) return telAttachmentRequest(entry, 'statusOnly');
}

function telStartAttachmentDownload(entry) {
  telAbortStats();
  telAboutAbort();
  telAdAbort();
  return telAttachmentRequest(entry, 'background');
}

function telOpenAttachmentImage(entry) {
  var lightbox = showImageLightbox(entry.url, entry.name);
  var m = telFindAttachment(entry.id);
  if (!telCanPickPhotoQuality(m)) return;
  var control = document.createElement('button');
  control.type = 'button';
  control.className = 'media-lightbox-speed tel-lightbox-quality';
  control.setAttribute('aria-label', telT('tel_photo_quality'));
  control.textContent = telPhotoDimensions(telCurrentPhotoQuality(entry, m) || {}) || telT('tel_photo_quality');
  control.onclick = function () { telPhotoQualityMenu(entry.id, lightbox); };
  lightbox.appendChild(control);
}

function telAttachmentAction(id, action) {
  var entry = telAttachments.get(id);
  if (!entry || !telAttachmentActive(entry) || entry.mutating) return;
  if (telMediaCovered(entry)) {
    if (action === 'reveal') {
      entry.revealed = true;
      telPaintAttachment(entry);
    }
    return;
  }
  if (action === 'quality') {
    telPhotoQualityMenu(id);
  } else if (action === 'cancel') {
    telAttachmentRequest(entry, 'cancel');
  } else if (action === 'download' && entry.phase === 'cacheError') {
    telAttachmentRequest(entry, 'statusOnly');
  } else if (action === 'download' && (entry.phase === 'idle' || entry.phase === 'paused')) {
    var m = telFindAttachment(id);
    var quality = entry.phase === 'paused' ? telCurrentPhotoQuality(entry, m) : telDefaultPhotoQuality(entry, m);
    if (quality) entry = telPreparePhotoDownload(entry, m, quality);
    telStartAttachmentDownload(entry);
  } else if (entry.phase === 'ready') {
    if (action === 'open' && entry.url) {
      var kind = telAttachmentPreviewKind(entry);
      if (kind === 'image') {
        telOpenAttachmentImage(entry);
      } else if (entry.media === 'file' && telCanOpenDocument(entry)) {
        openMediaDocument(entry, entry.name);
      } else if (kind === 'audio') {
        showMediaPlayer(entry, '[AUDIO]');
      } else if (kind === 'video') {
        var video = document.querySelector('#' + telAttachmentDOMID(id) + ' video');
        if (video) {
          video.pause();
          showMediaPlayer(entry, '[VIDEO]', video);
        }
      }
    }
    if (action === 'save') {
      // Older Android versions write directly to Downloads using this name.
      var name = entry.name;
      if (entry.media === 'photo') {
        var q = telCurrentPhotoQuality(entry, telFindAttachment(id));
        if (q) name = name.replace(/\.jpe?g$/i, '-' + q.id + '$&');
      }
      triggerDownload(entry.blob, name);
    }
    if (action === 'share') shareMediaBlob(entry.blob, entry.name);
  }
}

// A partial browser copy is valid only for the exact cached representation.
async function telReadCachedAttachment(entry, body, signal) {
  var opts = telPost(Object.assign({}, body, {cachedOnly: true}));
  opts.signal = signal;
  opts.cache = 'no-store';
  var prefix = entry.prefix;
  if (prefix && prefix.length) {
    opts.headers.Range = 'bytes=' + prefix.length + '-';
    opts.headers['If-Range'] = prefix.etag;
  }
  var response = await telFetch('/api/tel/attachment', opts, true);
  if (!response.ok) return response;
  var length = response.headers.get('Content-Length');
  if (length === null || !/^\d+$/.test(length) || !Number.isSafeInteger(Number(length))) throw new Error('invalid length');
  var etag = response.headers.get('ETag');
  if (response.status === 206) {
    var range = /^bytes (\d+)-(\d+)\/(\d+)$/.exec(response.headers.get('Content-Range') || '');
    if (!prefix || !prefix.length || etag !== prefix.etag || !range || +range[1] !== prefix.length ||
        +range[3] !== prefix.total || +range[2] !== prefix.total - 1 || Number(length) !== prefix.total - prefix.length) {
      throw new Error('invalid range');
    }
  } else if (response.status === 200) {
    prefix = {etag: etag, total: Number(length), length: 0, parts: [],
      mediaId: response.headers.get('X-Attachment-Media-Id'),
      mime: response.headers.get('X-Attachment-Mime') || 'application/octet-stream',
      name: decodeURIComponent(response.headers.get('X-Attachment-Name') || '') || entry.filename || 'attachment'};
    entry.prefix = etag && /^"[^"]*"$/.test(etag) ? prefix : null;
  } else throw new Error('invalid response');
  if (!response.body || typeof response.body.getReader !== 'function') {
    var part = await response.blob();
    if (signal.aborted) return;
    if (part.size > Number(length)) throw new Error('invalid length');
    if (part.size < Number(length)) throw new TypeError('incomplete file');
    prefix.parts.push(part);
    prefix.length += part.size;
  } else {
    var reader = response.body.getReader();
    while (prefix.length < prefix.total) {
      var chunk = await reader.read();
      if (signal.aborted) return;
      if (chunk.done) break;
      prefix.length += chunk.value.byteLength;
      if (prefix.length > prefix.total) throw new Error('invalid length');
      prefix.parts.push(chunk.value);
    }
    reader.cancel().catch(function () {});
  }
  if (prefix.length !== prefix.total) throw new TypeError('incomplete file');
  if (entry.media === 'photo' && (!prefix.total || prefix.mime !== 'image/jpeg')) throw new Error('invalid photo');
  if (entry.slideId && entry.slideId !== prefix.mediaId) throw new Error('slide changed');
  if (entry.media === 'sticker' && prefix.mediaId) {
    if (entry.mediaId && entry.mediaId !== prefix.mediaId) throw new Error('sticker changed');
    entry.resolvedMediaId = prefix.mediaId;
  }
  entry.name = prefix.name;
  var blob = new Blob(prefix.parts, {type: prefix.mime});
  if (entry.media === 'sticker') blob = await telStickerBlob(blob);
  if (signal.aborted) return;
  entry.blob = blob;
  entry.mime = entry.blob.type;
  entry.prefix = null;
  entry.url = URL.createObjectURL(entry.blob);
  entry.previewFailed = false;
  entry.phase = 'ready';
  return response;
}

async function telAttachmentRequest(entry, mode) {
  clearTimeout(entry.timer);
  if (entry.controller) entry.controller.abort();
  var ctl = entry.controller = new AbortController();
  function active() { return !ctl.signal.aborted && telAttachmentActive(entry); }
  var body = {peer: telState.peer, msgId: entry.msgId || entry.id, slideId: entry.slideId};
  var restorePhoto = mode === 'statusOnly' && entry.restorePhoto;
  if (entry.quality) body.photoQuality = entry.quality;
  var previousPhase = entry.phase, previousStage = entry.stage, previousReceived = entry.received, previousTotal = entry.total;
  entry.mutating = mode !== 'statusOnly';
  if (mode === 'cancel') {
    entry.awaitingStart = false;
    entry.phase = 'cancelling';
  }
  if (mode === 'background') {
    entry.awaitingStart = true;
    entry.stage = 'preparing';
    entry.phase = 'loading';
    entry.received = entry.received || 0;
    entry.total = entry.total || entry.requestSize || entry.size || 0;
  }
  if (entry.mutating) telPaintAttachment(entry);
  var poll = false;
  try {
    var statusRequest = Object.assign({}, body, { [mode]: true });
    if (restorePhoto) {
      statusRequest.restorePhoto = true;
      statusRequest.mediaId = entry.mediaId;
    }
    var opts = telPost(statusRequest);
    // Navigation detaches observation. Let a user's mutation reach the server.
    if (entry.mutating) opts.keepalive = true;
    // Keep mutations alive across navigation but reconcile a lost HTTP
    // acknowledgement with statusOnly instead of hiding controls forever.
    var timeout = new AbortController();
    if (!entry.mutating) ctl.signal.addEventListener('abort', function () { timeout.abort(); }, { once: true });
    var limit = setTimeout(function () { timeout.abort(); }, 5000);
    opts.signal = timeout.signal;
    opts.cache = 'no-store';
    var response = await telFetch('/api/tel/attachment', opts, true);
    if (!active()) return;
    if (!response.ok) throw new Error('http ' + response.status);
    var job = await response.json();
    if (!active()) return;
    if (restorePhoto && typeof job.photoQuality === 'string') {
      entry.quality = body.photoQuality = job.photoQuality;
      entry.explicitPhotoQuality = !!job.explicitPhotoQuality;
      var selected = telCurrentPhotoQuality(entry, telFindAttachment(entry.id));
      entry.requestSize = selected ? selected.size : job.total;
    }
    if (entry.awaitingStart && job.state === 'idle') showToast(telT('media_failed'));
    entry.awaitingStart = false;
    clearTimeout(limit);
    entry.stage = job.stage;
    entry.received = job.received || 0;
    entry.total = job.total || entry.requestSize || entry.size || 0;
    if (job.state === 'ready') {
      if (entry.phase !== 'checking') {
        entry.phase = 'loading';
        telPaintAttachment(entry);
      }
      response = await telReadCachedAttachment(entry, body, ctl.signal);
      if (!active()) return;
      if (response.status === 404 && restorePhoto && !entry.explicitPhotoQuality && !entry.restoreRetried) {
        entry.restoreRetried = true;
        poll = true;
        entry.phase = 'checking';
        return;
      }
      if (!response.ok) throw new Error('http ' + response.status);
    } else {
      entry.phase = job.state;
      poll = job.state === 'loading' || job.state === 'retrying';
      if (!poll) entry.prefix = null;
    }
    entry.restorePhoto = false;
  } catch (err) {
    if (!active()) return;
    poll = (timeout && timeout.signal.aborted) || err instanceof TypeError || (response && response.status >= 500);
    if (poll) {
      if (entry.phase !== 'checking') entry.phase = 'retrying';
    } else {
      entry.phase = job && job.state === 'ready' ? 'cacheError' : 'idle';
      entry.awaitingStart = false;
      entry.prefix = null;
      if (mode !== 'statusOnly' || (response && response.ok))
        showToast(telT(response && response.status === 403 ? 'tel_attachment_unavailable' : 'media_failed'));
    }
  } finally {
    clearTimeout(limit);
    if (active()) {
      entry.mutating = false;
      entry.controller = null;
      if (mode !== 'statusOnly' || previousPhase !== entry.phase || previousStage !== entry.stage ||
          previousReceived !== entry.received || previousTotal !== entry.total) telPaintAttachment(entry);
      if (poll) entry.timer = setTimeout(function () {
        if (telAttachmentActive(entry)) telAttachmentRequest(entry, 'statusOnly');
      }, entry.phase === 'loading' ? 250 : 1000);
    }
    ctl.abort();
  }
}

window.addEventListener('pagehide', telClearAttachments);
window.addEventListener('pageshow', function (event) {
  if (event.persisted && telState.open) telRender();
});

var TEL_MEDIA_ICON = {
  photo: 'views', video: 'play', videonote: 'play', voice: 'voice', audio: 'music',
  sticker: 'heart', gif: 'play', file: 'document', geo: 'pin', contact: 'messenger',
  poll: 'stats', game: 'play', invoice: 'bank', dice: 'heart', story: 'views',
  photo_expired: 'clock', video_expired: 'clock'
};

// telLTR isolates a left-to-right run inside right-to-left text. A phone
// number is digits plus a leading '+', and '+' is a neutral character: at the
// edge of an RTL run the bidi algorithm gives it the surrounding direction and
// draws it on the WRONG side of the number. The isolate pins the whole run.
function telLTR(s) {
  return '\u2066' + s + '\u2069';   // LRI ... PDI
}

// telFmtBytes formats a size with a TRANSLATED unit. A Latin unit inside
// Persian text makes the bidi algorithm reorder the line, so the number and its
// unit end up on opposite sides of whatever follows.
function telFmtBytes(n) {
  var units = ['tel_unit_b', 'tel_unit_kb', 'tel_unit_mb', 'tel_unit_gb'];
  var i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return (i === 0 ? n : n.toFixed(1)) + ' ' + telT(units[i]);
}

// telButtonsHTML draws a bot's inline keyboard: URL buttons open, the rest are
// shown flat (pressing them needs a call back to the bot).
// telSafeText strips the characters that reorder what is drawn.
//
// U+202A..U+202E and U+2066..U+2069 override direction for everything after
// them, which is how a file called "...cod.exe" is displayed as "...exe.doc".
// Official clients neutralise them for the same reason. Applied to values that
// ARRIVE from Telegram -- never to our own strings, which use the isolates
// deliberately (see telLTR).
// telFlag swaps the Iranian flag for the lion and sun, exactly as the feed,
// the mirror and chat already do. Applied to text that is ALREADY escaped,
// because it inserts markup: running it on raw text would let a message
// containing the flag smuggle the <img> past the escaping.
function telFlag(html) {
  return String(html).replace(/\uD83C\uDDEE\uD83C\uDDF7/g,
    '<img src="/static/lion-sun.svg" alt="\u{1F981}\u2600\uFE0F" style="height:1.1em;vertical-align:middle">');
}

// telFormatText renders a message's text with Telegram's own formatting.
//
// Entities arrive with the message, so this costs nothing extra on the wire.
// Without it a post written with bold, quotes or spoilers reads as flat text,
// losing the structure its author put there.
//
// SAFETY: the text is escaped FIRST, then tags are placed around escaped
// pieces. Nothing from the message is ever interpolated as markup, and the
// only attribute written is an href whose scheme has already been checked
// server-side and is checked again here.
//
// Offsets are UTF-16 code units, which is exactly how JavaScript indexes a
// string -- so they are used as-is, with no conversion to get wrong.
function telFormatText(text, entities, opened) {
  opened = opened || {};
  var safe = telSafeText(text);
  if (!entities || !entities.length) return telFlag(linkify(safe));

  // Boundaries: every offset where formatting starts or ends. Between two
  // adjacent boundaries the set of active entities never changes, so each
  // slice can be wrapped once. Quotes and code blocks are blocks: each is
  // opened and closed once around its slices, not once per slice.
  var marks = { 0: true, };
  marks[safe.length] = true;
  var ents = [], blocks = [];
  for (var i = 0; i < entities.length; i++) {
    var e = entities[i];
    var a = Math.max(0, Math.min(safe.length, e.offset | 0));
    var b = Math.max(0, Math.min(safe.length, a + (e.length | 0)));
    if (b <= a) continue;
    var ent = { t: e.type, a: a, b: b, url: e.url, collapsed: !!e.collapsed, n: i };
    (e.type === 'blockquote' || e.type === 'pre' ? blocks : ents).push(ent);
    marks[a] = true;
    marks[b] = true;
  }
  if (!ents.length && !blocks.length) return telFlag(linkify(safe));
  var cuts = Object.keys(marks).map(Number).sort(function (x, y) { return x - y; });
  var span = function (e) { return e.b - e.a; };

  var out = '';
  for (var c = 0; c < cuts.length - 1; c++) {
    var from = cuts[c], to = cuts[c + 1];
    if (to <= from) continue;
    // Outermost first, so blocks nest.
    blocks.filter(function (e) { return e.a === from; })
      .sort(function (x, y) { return span(y) - span(x) || x.n - y.n; })
      .forEach(function (e) { out += telBlockOpen(e, opened); });

    var piece = safe.slice(from, to);
    var inside = function (e) { return e.a <= from && e.b >= to; };
    var active = ents.filter(inside);
    var codeish = blocks.some(function (e) { return e.t === 'pre' && inside(e); }) ||
      active.some(function (e) { return e.t === 'code'; });
    var href = null;
    active.forEach(function (e) { if (e.t === 'text_url') href = telSafeURL(e.url); });
    // Code is literal, and a link entity is a link already; anything else
    // gets the feed's linkifier, so bare URLs and @mentions work everywhere.
    var inner = (codeish || href) ? telEsc(piece) : telFlag(linkify(piece));
    // Innermost first, so nesting reads correctly.
    for (var k = active.length - 1; k >= 0; k--) {
      switch (active[k].t) {
        case 'bold': inner = '<b>' + inner + '</b>'; break;
        case 'italic': inner = '<i>' + inner + '</i>'; break;
        case 'underline': inner = '<u>' + inner + '</u>'; break;
        case 'strike': inner = '<s>' + inner + '</s>'; break;
        case 'code': inner = '<code class="tel-code">' + inner + '</code>'; break;
        case 'spoiler':
          inner = '<span class="tel-spoiler' + (opened.spoiler ? ' shown' : '') +
            '" onclick="telRevealSpoiler(this)">' + inner + '</span>';
          break;
      }
    }
    if (href) {
      inner = '<a href="' + telAttrQ(href) + '" target="_blank" rel="noopener noreferrer">' + inner + '</a>';
    }
    out += inner;

    // Innermost first, the mirror of the opening order.
    blocks.filter(function (e) { return e.b === to; })
      .sort(function (x, y) { return span(x) - span(y) || y.n - x.n; })
      .forEach(function (e) { out += e.t === 'pre' ? '</pre>' : '</blockquote>'; });
  }
  return out;
}

// telBlockOpen starts a quote or code block. An expandable quote is clamped
// until tapped, as in Telegram.
function telBlockOpen(e, opened) {
  if (e.t === 'pre') return '<pre class="tel-pre">';
  if (!e.collapsed) return '<blockquote class="tel-quote">';
  return '<blockquote class="tel-quote tel-quote-exp' + (opened.quote ? '' : ' tel-quote-collapsed') +
    '" onclick="telToggleQuote(event,this)">';
}

// Revealed spoilers and opened quotes are remembered per message, so a redraw
// -- every refresh, every poll -- does not hide them again.
function telOpenedKey(el) {
  var msg = el && el.closest ? el.closest('.tel-msg, [data-caption-mid]') : null;
  if (!msg || !telState.peer) return '';
  return telPeerKey(telState.peer) + ':' + (msg.getAttribute('data-mid') || msg.getAttribute('data-caption-mid'));
}

function telOpened(peer, m) {
  return (telState.opened || {})[telPeerKey(peer) + ':' + m.id] || null;
}

function telMarkOpened(el, what, on) {
  var key = telOpenedKey(el);
  if (!key) return;
  if (!telState.opened) telState.opened = {};
  var o = telState.opened[key] || (telState.opened[key] = {});
  o[what] = on;
}

// Like Telegram, one tap shows every spoiler in the message.
function telRevealSpoiler(el) {
  telMarkOpened(el, 'spoiler', true);
  var msg = el.closest('.tel-msg, [data-caption-mid]') || el;
  msg.querySelectorAll('.tel-spoiler').forEach(function (s) { s.classList.add('shown'); });
}
window.telRevealSpoiler = telRevealSpoiler;

function telToggleQuote(ev, el) {
  // A link inside the quote is a link, not a toggle.
  if (ev && ev.target && ev.target.closest && ev.target.closest('a')) return;
  var open = el.classList.contains('tel-quote-collapsed');
  telMarkOpened(el, 'quote', open);
  var msg = el.closest('.tel-msg, [data-caption-mid]') || el;
  msg.querySelectorAll('.tel-quote-exp').forEach(function (q) { q.classList.toggle('tel-quote-collapsed', !open); });
}
window.telToggleQuote = telToggleQuote;

function telSafeText(s) {
  return String(s == null ? '' : s).replace(/[\u202A-\u202E\u2066-\u2069]/g, '');
}

// telSafeURL returns a button's URL only when its scheme can do nothing but
// navigate.
//
// Whoever sent the message chose this value. Escaping it keeps it inside the
// attribute but says nothing about what it DOES: "javascript:..." in an href
// runs in our origin the moment the user taps a button a stranger sent them,
// which is a message turning into code execution. Only http, https and
// Telegram's own tg: links are allowed through; anything else is shown as an
// inert button, the same way a tap-to-act button is.
function telSafeURL(u) {
  var raw = String(u == null ? '' : u).trim();
  // The parser drops control characters BEFORE reading the scheme, so
  // "java\tscript:" is still javascript:. Test a stripped copy, return the
  // original.
  var probe = raw.replace(/[\u0000-\u0020]/g, '').toLowerCase();
  return /^(https?|tg):/.test(probe) ? raw : '';
}

function telButtonsHTML(m) {
  if (!m.buttons || !m.buttons.length) return '';
  var html = '<span class="tel-btns">';
  m.buttons.forEach(function (b) {
    var href = telSafeURL(b.url);
    if (href) {
      // The label is the bot's, the target is not: a label reading
      // "google.com" on a button that goes elsewhere is the oldest trick there
      // is. A tap goes through telLinkClick, whose sheet shows the real one.
      html += '<a class="tel-kbd tel-kbd-url" href="' + telAttrQ(href) +
        '" target="_blank" rel="noopener noreferrer" dir="auto" title="' +
        telAttrQ(href) + '">' + telEsc(telSafeText(b.text)) + '</a>';
    } else {
      html += '<span class="tel-kbd" dir="auto" title="' +
        telAttrQ(telT('tel_button_unsupported')) + '">' +
        telEsc(telSafeText(b.text)) + '</span>';
    }
  });
  return html + '</span>';
}

// telTickHTML is a sent message's state: waiting, failed, sent or read.
function telTickHTML(m, readOutbox) {
  if (!m.out) return '';
  if (m.failed) return '<span class="tel-tick tel-tick-failed">' + icon('fail') + '</span>';
  if (m.pending) return '<span class="tel-tick">' + icon('clock') + '</span>';
  if (readOutbox && m.id <= readOutbox) {
    return '<span class="tel-tick tel-tick-read">' + icon('tickDouble') + '</span>';
  }
  return '<span class="tel-tick">' + icon('tickSingle') + '</span>';
}

function telNeedsAlbumMetadata(m) {
  return (m.albumId == null || m.mediaSpoiler === null) && !m.pending && !m.sent && !m.service &&
    (/^(photo|video|gif|file|audio)$/.test(m.media) || (!m.text && !m.media));
}

function telAlbumRows(messages) {
  var grouped = new Map();
  messages.forEach(function (m) {
    if (!m.albumId || m.albumId === '0') return;
    if (!grouped.has(m.albumId)) grouped.set(m.albumId, []);
    grouped.get(m.albumId).push(m);
  });
  var rows = [];
  messages.forEach(function (m) {
    var group = grouped.get(m.albumId);
    if (!group || group.length === 1) {
      rows.push({ message: m });
      return;
    }
    if (m !== group[0]) return;
    var photos = group.every(function (item) { return /^(photo|video|gif)$/.test(item.media); });
    var captions = group.filter(function (item) { return item.text && item.text.trim(); });
    var shared = captions.length === 1 ? captions[0] : null;
    // Keep distinct per-file captions and replies attached to their own rows.
    var grid = photos && captions.length <= 1 && group.every(function (item) {
      return !item.slides && item.out === m.out && item.fromId === m.fromId &&
        item.fwd === m.fwd && item.forwarded === m.forwarded &&
        (!item.replyTo || item.replyTo === m.replyTo) && (!item.replyQuote || item.replyQuote === m.replyQuote);
    });
    group.forEach(function (item, index) {
      rows.push({ message: item, group: group, grid: grid, first: index === 0, last: index === group.length - 1, caption: shared });
    });
  });
  return rows;
}

function telMessageMeta(m, readOutbox) {
  return '<span class="tel-msg-meta">' + telStatsHTML(m) + telEditedHTML(m) + '<span class="tel-msg-time">' +
    telEsc(telFmtTime(m.date)) + '</span>' + telTickHTML(m, readOutbox) + '</span>';
}

function telAlbumFooter(row, peer, readOutbox) {
  var owner = row.caption || row.group[0];
  var html = '<div class="tel-caption tel-album-caption" dir="auto" data-caption-mid="' + owner.id +
    '" onclick="telMsgTap(event,' + (owner.id | 0) + ')">';
  if (row.caption) {
    html += '<span class="tel-msg-text">' + telFormatText(owner.text, owner.entities, telOpened(peer, owner)) + '</span>';
  }
  row.group.forEach(function (item) {
    html += telReactionsHTML(item) + telButtonsHTML(item);
  });
  return html + telMessageMeta(owner, readOutbox) + '</div>';
}

function telSlideIndex(th, m) {
  var q = telSearchFor('thread');
  if (q) {
    var selected = th.searchSlides && th.searchSlides.get(m.id);
    if (selected == null) selected = m.slides.findIndex(function (s) {
      return (s.text || '').toLowerCase().includes(q);
    });
    if (selected >= 0) return Math.min(selected, m.slides.length - 1);
  }
  return Math.min(th.slideIndex && th.slideIndex.get(m.id) || 0, m.slides.length - 1);
}

function telSlideControls(m, index) {
  var dir = telUIDir();
  var rtl = dir === 'rtl';
  var prev = telAttrQ(telT('tel_slide_previous'));
  var next = telAttrQ(telT('tel_slide_next'));
  return '<div class="tel-slide-controls" dir="' + dir + '">' +
    '<button type="button" aria-label="' + prev + '" onclick="telStepSlide(this,-1)"' +
    (index === 0 ? ' disabled' : '') + '><span dir="ltr" aria-hidden="true">' + (rtl ? '›' : '‹') + '</span></button>' +
    '<span dir="ltr" aria-live="polite">' + (index + 1) + ' / ' + m.slides.length + '</span>' +
    '<button type="button" aria-label="' + next + '" onclick="telStepSlide(this,1)"' +
    (index === m.slides.length - 1 ? ' disabled' : '') + '><span dir="ltr" aria-hidden="true">' + (rtl ? '‹' : '›') + '</span></button></div>';
}

function telStepSlide(control, step) {
  var row = control.closest('.tel-msg[data-slideshow]');
  var peer = telState.peer;
  var m = row && peer && telFindMsg(Number(row.dataset.mid));
  if (!m || !m.slides || m.slides.length < 2) return;
  var th = telThread(telPeerKey(peer));
  var index = telSlideIndex(th, m) + step;
  if (index < 0 || index >= m.slides.length) return;
  th.slideIndex = th.slideIndex || new Map();
  (telSearchFor('thread') ? th.searchSlides : th.slideIndex).set(m.id, index);
  var focusWasOnControl = document.activeElement === control;
  telRender();
  if (focusWasOnControl) {
    var buttons = document.querySelectorAll('.tel-msg[data-mid="' + m.id + '"] .tel-slide-controls button');
    var button = buttons[step < 0 ? 0 : 1];
    if (button && button.disabled) button = buttons[step < 0 ? 1 : 0];
    if (button) button.focus({ preventScroll: true });
  }
}

function telSlideTouchStart(event) {
  var point = event.touches.length === 1 && event.touches[0];
  if (event.target.closest('.tel-attachment') && point) {
    event.currentTarget.slideTouch = { x: point.clientX, y: point.clientY };
  }
}

function telSlideTouchEnd(event) {
  var row = event.currentTarget;
  var start = row.slideTouch;
  row.slideTouch = null;
  if (!start || !event.changedTouches.length) return;
  var point = event.changedTouches[0];
  var dx = point.clientX - start.x, dy = point.clientY - start.y;
  if (Math.abs(dx) < 40 || Math.abs(dx) < 1.5 * Math.abs(dy)) return;
  event.preventDefault();
  telStepSlide(row, (dx < 0) === (telUIDir() === 'ltr') ? 1 : -1);
}

function telRenderPane() {
  if (!telState.peer) {
    if (!telReady()) return '';
    return '<div class="tel-pane-empty" dir="auto">' + telEsc(telT('tel_pick_conversation')) + '</div>';
  }
  var peer = telState.peer;
  var th = telThread(telPeerKey(peer));
  var html = '<div class="tel-topbar tel-thread-bar">' +
    '<button class="tel-back" onclick="telBackToList()" aria-label="' +
    telAttrQ(telT('tel_back')) + '">' + icon('arrowLeft') + '</button>' +
    // Tap the name for its info, as in the messenger and in Telegram.
    '<div class="tel-topbar-title tel-topbar-tap" role="button" tabindex="0" aria-label="' +
    telAttrQ(telT('tel_info')) + '" onclick="telPeerProfile()">' + telPeerAvatar(peer, 34) +
    '<span class="tel-thread-meta"><span class="tel-title" dir="auto">' +
    telFlag(telEsc(telPeerTitle(peer))) + '</span>' +
    '<span class="tel-thread-sub" dir="' + telUIDir() + '">' + telThreadSub(peer) + '</span></span></div>' +
    // Search is in ⋮, and the countdown is the refresh button: on a phone
    // the line under the name needs the room.
    telRefreshBtnHTML('thread') +
    '<button class="tel-icon-btn" title="' + telAttrQ(telT('tel_menu')) +
    '" aria-label="' + telAttrQ(telT('tel_menu')) + '" onclick="telThreadMenu()">' +
    icon('more') + '</button></div>';
  // In a bot, Telegram's ad is a bar above the chat rather than a post. Drawn
  // just before the progress strip, which the CSS then moves below it.
  var adBar = peer.kind === 'bot' && !telSearchFor('thread') && th.ads && th.ads.length;
  if (adBar) html += telAdBarHTML(th.ads[0]);
  html += telRenderProgress();
  html += telSearchBarHTML('thread', 'tel_search_messages');

  // One listener on the container, not one per link: the list is rebuilt on
  // every render and per-link handlers would be re-bound each time.
  var rp = telReplyFor(peer);
  html += '<div class="tel-msgs' + (rp ? ' replying' : '') + (adBar ? ' with-adbar' : '') + '" id="telMsgs" onclick="telLinkClick(event)"' +
    ' onscroll="telStatsOnScroll();telUpdateScrollDown();telAdCheckView()">';
  if (peer.kind === 'forum') {
    html += '<div class="tel-banner" dir="auto">' + telEsc(telT('tel_forum_note')) + '</div>';
  }
  if (th.more && th.msgs.length && !telSearchFor('thread')) {
    html += '<div class="tel-older"><button class="tel-btn" onclick="telThreadFetchOlder()"' +
      (telState.busy ? ' disabled' : '') + '>' + telEsc(telT('tel_load_older')) + '</button></div>';
  }
  if (!th.msgs.length) {
    // Three different things, not one "no messages": still loading, loaded
    // and genuinely empty, and never loaded because the request failed --
    // without the third, a dropped connection reports a channel full of posts
    // as empty.
    var state = 'tel_loading';
    if (th.fetched && !telState.busy) state = 'tel_no_messages';
    else if (!th.fetched && !telState.busy && telState.error) state = 'tel_thread_unavailable';
    html += '<div class="tel-empty" dir="auto">' + telEsc(telT(state)) + '</div>';
  }
  var lastDate = '';
  var lastFrom = '';
  // Everything the other side has read carries a second tick.
  var d = telDialogFor(telPeerKey(peer));
  var readOutbox = (d && d.readOutbox) || 0;
  // Only a group needs sender names; a private conversation has exactly two.
  var showFrom = peer.kind === 'group' || peer.kind === 'forum' || peer.kind === 'channel';
  var shown = telVisibleMessages(th);
  if (!shown.length && th.msgs.length) {
    html += '<div class="tel-empty" dir="auto">' + telEsc(telT('tel_search_none')) + '</div>';
  }
  // Where the unread run starts. Suppressed while a search is on: the line
  // belongs to the conversation's order, and filtered results are not it.
  var sepAfter = telSearchFor('thread') ? 0 : telSepFor(telPeerKey(peer));
  var sepDrawn = false;
  telAlbumRows(shown).forEach(function (row) {
    var m = row.message;
    var slides = m.slides && m.slides.length;
    var index = slides ? telSlideIndex(th, m) : 0;
    var attachment = slides ? telSlideMessage(m, m.slides[index]) : m;
    var first = !row.group || row.first;
    var newest = row.group ? row.group[row.group.length - 1].id : m.id;
    // Our own message is never "new to you", so it cannot open the run --
    // sending a reply and coming back would otherwise put the line under it.
    if (sepAfter && !sepDrawn && first && !m.out && newest > sepAfter) {
      html += '<div class="tel-new-sep" id="telNewSep"><span dir="auto">' +
        telEsc(telT('new_messages')) + '</span></div>';
      sepDrawn = true;
    }
    var dateStr = telFmtDate(m.date);
    if (first && dateStr && dateStr !== lastDate) {
      html += '<div class="tel-date-sep"><span dir="auto">' + telEsc(dateStr) + '</span></div>';
      lastDate = dateStr;
      lastFrom = '';
    }
    var header = '';
    if (showFrom && !m.out && m.from && m.from !== lastFrom) {
      header = '<span class="tel-msg-from" dir="auto">' + telEsc(m.from) + '</span>';
    }
    lastFrom = m.out ? '' : (m.from || '');
    if (!row.grid || first) header += telFwdHTML(m) + telReplyHTML(m, th);
    if (row.first) {
      html += '<div class="tel-album-group ' + (m.out ? 'out' : 'in') + '">';
      if (row.grid && header) html += '<div class="tel-album-header">' + header + '</div>';
      html += '<div class="' + (row.grid ? 'tel-album-grid' : 'tel-album-files') + '">';
    }
    var mediaStyle = '';
    if (/^(photo|video|gif)$/.test(attachment.media)) {
      var photo = attachment.media === 'photo';
      var sizing = slides ? m.slides[0] : attachment;
      var aspect = Number.isSafeInteger(sizing.mediaWidth) && Number.isSafeInteger(sizing.mediaHeight) &&
        sizing.mediaWidth > 0 && sizing.mediaHeight > 0 ? sizing.mediaWidth / sizing.mediaHeight : (photo ? 4 / 3 : 16 / 9);
      mediaStyle = ' style="--tel-aspect:' + aspect + (photo ? ';--tel-preview-height:340px;--tel-preview-min-height:56px' : '') + '"';
    }
    html += '<div class="tel-msg ' + (m.out ? 'out' : 'in') +
      (m.failed ? ' failed' : '') + '" dir="auto" data-mid="' + (m.id | 0) + '"' + mediaStyle +
      (slides > 1 ? ' data-slideshow ontouchstart="telSlideTouchStart(event)" ontouchend="telSlideTouchEnd(event)"' : '') +
      (m.failed ? ' onclick="telRetrySend(' + m.id + ')" title="' +
        telAttrQ(telT('tel_retry')) + '"' :
        (!m.pending && !m.service ? ' onclick="telMsgTap(event,' + (m.id | 0) + ')"' : '')) + '>';
    if (!row.grid) html += header;
    var media = telMediaHTML(attachment, peer);
    if (media) html += media;
    if (slides > 1) html += telSlideControls(m, index);
    var text = row.caption ? '' : m.text;
    var slideText = slides && m.slides[index].text;
    var caption = media && (text && text.trim() || slideText) && (slides || telCanGetAttachment(peer, m));
    if (caption) html += '<div class="tel-caption">';
    if (slideText) html += '<span class="tel-msg-text">' + telFormatText(slideText, m.slides[index].entities, telOpened(peer, m)) + '</span>';
    if (text) {
      // linkify() is the feed's: markdown links, bare URLs with Persian
      // trailing punctuation trimmed, and @mentions. It escapes everything
      // else itself and only matches http(s), so no scheme can sneak through.
      html += '<span class="tel-msg-text">' + telFormatText(m.text, m.entities, telOpened(peer, m)) + '</span>';
    }
    if (!row.group) html += telReactionsHTML(m) + telButtonsHTML(m) + telMessageMeta(m, readOutbox);
    if (caption) html += '</div>';
    html += (!m.pending && !m.failed && !m.service && telHasMsgMenu(peer, m) ? '<button class="tel-msg-more" onclick="event.stopPropagation();telMsgMenu(' +
        (m.id | 0) + ')" aria-label="' + telAttrQ(telT('tel_msg_menu')) + '" title="' + telAttrQ(telT('tel_msg_menu')) + '">' +
        icon('more') + '</button>' : '') + '</div>';
    if (row.last) html += '</div>' + telAlbumFooter(row, peer, readOutbox) + '</div>';
  });
  if (!telSearchFor('thread')) {
    telPendingUploads.forEach(function (upload) {
      if (upload.key === telPeerKey(peer)) html += telUploadBubble(upload);
    });
  }
  if (!telSearchFor('thread') && peer.kind !== 'bot' && th.ads && th.ads.length) html += telAdHTML(th.ads[0]);
  html += '</div>';
  // The messenger's button, reused: the same look in both sections.
  html += '<button id="telScrollDown" class="chat-scroll-down hidden" onclick="telScrollToBottom()" aria-label="' +
    telAttrQ(telT('chat_scroll_bottom')) + '" title="' + telAttrQ(telT('chat_scroll_bottom')) + '">' +
    icon('arrowDown') + '</button>';

  // Telegram refuses a message here, so offering a composer would only
  // produce a failure the user cannot act on. No notice either: a channel you
  // only read is the normal case, and labelling it reads as something being
  // wrong. Leaving the composer out already says it.
  if (peer.readOnly) {
    return html + telReadOnlyBarHTML(peer);
  }
  // Blocked, as in Telegram: no composer, just the way back.
  if (telIsBlocked(peer)) {
    return html + '<div class="tel-ro-bar tel-blocked-bar"><span class="tel-blocked-note" dir="auto">' +
      telEsc(telT('tel_blocked_note')) + '</span><button class="tel-ro-btn" onclick="telToggleBlock()">' +
      icon('success') + '<span>' + telEsc(telT('tel_unblock')) + '</span></button></div>';
  }
  if (rp) html += telReplyBarHTML(rp);
  if (!(rp && rp.edit)) html += telUploadPreview(peer);
  html += '<div class="tel-compose">' +
    '<input type="file" id="telUploadInput" hidden onchange="telPickUpload(this)">' +
    '<button type="button" class="tel-send-btn tel-attach-btn" aria-label="' + telAttrQ(telT('tel_upload_attach')) +
    '" title="' + telAttrQ(telT('tel_upload_attach')) + '" onclick="document.getElementById(\'telUploadInput\').click()">' +
    icon('paperclip') + '</button>' +
    '<textarea id="telInput" class="tel-compose-input" rows="1" dir="auto" placeholder="' +
    telAttrQ(telT('tel_write')) + '" oninput="telState.draft=this.value;telGrowInput(this);telTypingTick()" ' +
    'onkeydown="telInputKey(event)">' + telEsc(telState.draft) + '</textarea>' +
    '<button class="tel-send-btn"' + TEL_KEEP_FOCUS + ' onclick="telSend()"' +
    ' aria-label="' + telAttrQ(telT('tel_send')) + '" title="' + telAttrQ(telT('tel_send')) + '">' +
    icon('send') + '</button></div>';
  return html;
}

// --------------------------------------------------------------- presence ----
// Online status and "typing…": Telegram's terms forbid hiding either. Lowest
// priority, like the ads: never through telOp, skipped while the link is busy.

var TEL_ONLINE_RENEW_MS = 4 * 60 * 1000;
var TEL_TYPING_EVERY_MS = 5000;
var telPresence = { online: false, at: 0 };
var telTypingAt = {};

function telPresencePost(url, body) {
  try { telFetch(url, telPost(body)).catch(function () { }); } catch (e) { }
}

// telPresenceTick keeps Telegram's view in step with the page: online while
// the section is open, visible and connected (renewed, as it lapses), offline
// the moment it is not.
function telPresenceTick() {
  var want = !!(telState.open && !document.hidden && telReady());
  if (want) {
    if (telState.busy || telState.bg) return;
    if (telPresence.online && Date.now() - telPresence.at < TEL_ONLINE_RENEW_MS) return;
    telPresence = { online: true, at: Date.now() };
    telPresencePost('/api/tel/status', { online: true });
  } else if (telPresence.online) {
    telPresence = { online: false, at: Date.now() };
    telPresencePost('/api/tel/status', { online: false });
  }
}
document.addEventListener('visibilitychange', telPresenceTick);

// telTypingTick runs on keystrokes only, and shows "typing…" at most every few
// seconds.
function telTypingTick() {
  var peer = telState.peer;
  if (!peer || peer.readOnly || telState.busy || telState.bg || !telReady()) return;
  if (!(telState.draft || '').trim()) return;
  // Editing an old message is not typing a new one.
  if (telState.reply && telState.reply.edit) return;
  var key = telPeerKey(peer);
  if (Date.now() - (telTypingAt[key] || 0) < TEL_TYPING_EVERY_MS) return;
  telTypingAt[key] = Date.now();
  telPresencePost('/api/tel/typing', { peer: peer });
}
window.telTypingTick = telTypingTick;

// ---------------------------------------------------------------- reply ------
// Tapping a message offers Reply and Copy, as in Telegram. The reply strip
// lives outside the composer, which telKeepComposer never redraws.

function telFindMsg(id) {
  if (!telState.peer) return null;
  var msgs = telThread(telPeerKey(telState.peer)).msgs;
  for (var i = 0; i < msgs.length; i++) if (msgs[i].id === id) return msgs[i];
  return null;
}

// telReplyFor is the reply being written in this conversation, if any.
function telReplyFor(peer) {
  var rp = telState.reply;
  return (rp && peer && rp.key === telPeerKey(peer)) ? rp : null;
}

// telMsgTap leaves alone a tap that has its own meaning -- a link, a button,
// a reaction, the quote, a spoiler -- or that ends a text selection.
function telMsgTap(e, id) {
  var el = e && e.target;
  if (el && el.closest && el.closest('a, button, .tel-reacts, .tel-reply, .tel-spoiler, .tel-quote-exp, .tel-kbd')) return;
  var sel = window.getSelection ? String(window.getSelection()) : '';
  if (sel) return;
  telMsgMenu(id);
}
window.telMsgTap = telMsgTap;

function telMsgMenu(id) {
  var m = telFindMsg(id);
  var peer = telState.peer;
  if (!m || !peer) return;
  var items = '';
  if (!peer.readOnly) items += telSheetItem('reply', telT('tel_reply'), 'telStartReply(' + (id | 0) + ')');
  // Content protection forbids both copying and forwarding, as in Telegram.
  var open = !telProtected(peer, m);
  if (m.text && open) items += telSheetItem('copy', telT('copy'), 'telCopyMsg(' + (id | 0) + ')');
  var attachmentMessage = m;
  var mediaKey = id;
  if (m.slides && m.slides.length) {
    var th = telThread(telPeerKey(peer));
    attachmentMessage = telSlideMessage(m, m.slides[telSlideIndex(th, m)]);
    mediaKey = telAttachmentKey(attachmentMessage);
  }
  var attachment = telAttachments.get(mediaKey);
  if (attachment && attachment.phase === 'ready' && !telMediaCovered(attachment) && !attachment.mutating &&
      telAttachmentMatches(attachment, peer, attachmentMessage) && telCanPickPhotoQuality(attachmentMessage)) {
    items += telSheetItem('download', telT('tel_photo_quality'), 'telPhotoQualityMenu(' + telAttachmentArg(mediaKey) + ')');
  }
  if (attachment && attachment.phase === 'ready' && !telMediaCovered(attachment) && telAttachmentMatches(attachment, peer, attachmentMessage)) {
    items += telSheetItem('share', telT('media_share'), "telCloseSheet();telAttachmentAction(" + telAttachmentArg(mediaKey) + ",'share')");
    items += telSheetItem('save', telT('media_save'), "telCloseSheet();telAttachmentAction(" + telAttachmentArg(mediaKey) + ",'save')");
  }
  if (open) items += telSheetItem('forward', telT('tel_forward'), 'telStartForward(' + (id | 0) + ')');
  if (m.out && m.text && !peer.readOnly) items += telSheetItem('pencil', telT('tel_edit'), 'telStartEdit(' + (id | 0) + ')');
  if (telCanDelete(peer, m)) items += telSheetItem('delete', telT('tel_delete_msg'), 'telAskDelete(' + (id | 0) + ')');
  if (!m.out) items += telSheetItem('fail', telT('tel_report'), 'telReportMsg(' + (id | 0) + ')');
  if (items) telSheet(items);
}
window.telMsgMenu = telMsgMenu;

// telHasMsgMenu says whether telMsgMenu has anything to offer, so a ⋮ that
// would open nothing is not drawn: Reply needs a chat we write to, Copy and
// Forward an unprotected message, and Edit implies Reply.
function telHasMsgMenu(peer, m) {
  return !peer.readOnly || !telProtected(peer, m) || telCanDelete(peer, m) || !m.out;
}

// telChannelBased mirrors the bridge: a channel or supergroup numbers its own
// messages, and a delete there is always for everyone.
function telChannelBased(p) {
  if (p.kind === 'channel' || p.kind === 'forum') return true;
  return p.kind === 'group' && !!p.accessHash && String(p.accessHash) !== '0';
}

// telCanDelete offers Delete where Telegram can do it: anything in the
// account's own box (at least for this account), only our own elsewhere.
function telCanDelete(peer, m) {
  return !telChannelBased(peer) || !!m.out;
}

function telAskDelete(id) {
  var peer = telState.peer;
  var m = telFindMsg(id);
  if (!peer || !m) return;
  var items = '';
  if (telChannelBased(peer)) {
    items += telSheetItem('delete', telT('tel_delete_for_all'), 'telDeleteMsg(' + (id | 0) + ',true)');
  } else {
    items += telSheetItem('delete', telT('tel_delete_for_me'), 'telDeleteMsg(' + (id | 0) + ',false)');
    items += telSheetItem('delete', telT('tel_delete_for_all'), 'telDeleteMsg(' + (id | 0) + ',true)');
  }
  telSheet(items);
}
window.telAskDelete = telAskDelete;

async function telDeleteMsg(id, revoke) {
  telCloseSheet();
  var peer = telState.peer;
  if (!peer) return;
  await telWhenIdle();
  var done = false;
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/delete-messages', { peer: peer, ids: [id], revoke: !!revoke }, 'tel_err_delete_msg');
    done = !!r;
  });
  if (done) {
    var key = telPeerKey(peer);
    var th = telThread(key);
    th.msgs = th.msgs.filter(function (m) { return m.id !== id; });
    telTouchPreview(key, th);
  }
  telRender();
}
window.telDeleteMsg = telDeleteMsg;

// ---------------------------------------------------------------- forward ----
// One call to Telegram whatever the options: they are flags on that call.

function telProtected(peer, m) {
  return !!((peer && peer.protected) || (m && m.protected));
}

// telForwardTargets lists where a forward can go: conversations that take
// messages and charge nothing for them.
function telForwardTargets(q) {
  q = (q || '').trim().toLowerCase();
  return telState.dialogs.filter(function (d) {
    var p = d.peer;
    if (!p || p.readOnly || p.paidStars > 0) return false;
    return !q || (p.title || '').toLowerCase().indexOf(q) >= 0;
  });
}

function telForwardListHTML(q) {
  var rows = telForwardTargets(q);
  if (!rows.length) return '<div class="tel-sheet-note tel-fwd-none">' + telEsc(telT('tel_forward_none')) + '</div>';
  return rows.map(function (d) {
    var key = telPeerKey(d.peer);
    return '<button class="tel-sheet-item tel-fwd-row" onclick="telDoForward(\'' + jsStr(key) + '\')">' +
      telPeerAvatar(d.peer, 32) + ' <span dir="auto">' + telEsc(telPeerTitle(d.peer)) + '</span></button>';
  }).join('');
}

function telFwdOption(name, label, on) {
  return '<label class="tel-sheet-item tel-fwd-opt"><input type="checkbox"' + (on ? ' checked' : '') +
    ' onchange="telForwardOption(\'' + name + '\',this.checked)"> <span dir="auto">' + telEsc(telT(label)) + '</span></label>';
}

function telStartForward(id) {
  telCloseSheet();
  var peer = telState.peer;
  var m = telFindMsg(id);
  if (!peer || !m || telProtected(peer, m)) return;
  telState.fwd = { from: peer, ids: [id], options: { hideSender: false, hideCaptions: false, silent: false } };
  var o = telState.fwd.options;
  var html = '<div class="tel-sheet-head">' + telEsc(telT('tel_forward_to')) + '</div>' +
    telFwdOption('hideSender', 'tel_forward_hide_sender', o.hideSender) +
    // Captions are the text under media; a plain text message has none.
    (m.media && m.text ? telFwdOption('hideCaptions', 'tel_forward_hide_captions', o.hideCaptions) : '') +
    telFwdOption('silent', 'tel_forward_silent', o.silent) +
    '<input id="telFwdSearch" class="tel-fwd-search" type="search" dir="auto" placeholder="' +
    telAttrQ(telT('tel_forward_search')) + '" oninput="telForwardFilter(this.value)">' +
    '<div id="telFwdList" class="tel-fwd-list">' + telForwardListHTML('') + '</div>';
  telSheet(html);
}
window.telStartForward = telStartForward;

// telForwardOption flips one option in place, so the search keeps its text.
function telForwardOption(name, on) {
  var f = telState.fwd;
  if (!f) return;
  f.options[name] = !!on;
  // Hiding captions hides the sender too, as in Telegram.
  if (name === 'hideCaptions' && on) f.options.hideSender = true;
  if (name === 'hideSender' && !on) f.options.hideCaptions = false;
  var sheet = document.getElementById('telSheet');
  if (!sheet) return;
  sheet.querySelectorAll('.tel-fwd-opt input').forEach(function (box) {
    var m = /telForwardOption\('(\w+)'/.exec(box.getAttribute('onchange') || '');
    if (m) box.checked = !!f.options[m[1]];
  });
}
window.telForwardOption = telForwardOption;

function telForwardFilter(q) {
  var list = document.getElementById('telFwdList');
  if (list) list.innerHTML = telForwardListHTML(q);
  hydrateIcons(list);
}
window.telForwardFilter = telForwardFilter;

async function telDoForward(key) {
  var f = telState.fwd;
  var d = telDialogFor(key);
  telCloseSheet();
  telState.fwd = null;
  if (!f || !d) return;
  var to = d.peer;
  await telWhenIdle();
  var r = null;
  await telOp('tel_sending', async function () {
    r = await telCall('/api/tel/forward', { from: f.from, ids: f.ids, to: to, options: f.options }, 'tel_err_forward');
  });
  if (!r) return;
  var th = telThread(key);
  if (th.fetched && r.messages && r.messages.length) {
    telMergeMessages(th, r.messages, true);
    telTouchPreview(key, th);
  }
  telRender();
  if (typeof showToast === 'function') showToast(telT('tel_forwarded').replace('{name}', to.title || ''));
}
window.telDoForward = telDoForward;

// telStartEdit puts one of our messages back in the composer to change it.
function telStartEdit(id) {
  telCloseSheet();
  var m = telFindMsg(id);
  if (!m || !telState.peer) return;
  telState.reply = { key: telPeerKey(telState.peer), id: id, edit: true, who: telT('tel_editing'), text: m.text };
  telState.draft = m.text;
  telRender();
  var box = document.getElementById('telInput');
  if (box) {
    box.value = m.text;
    telGrowInput(box);
    box.focus();
  }
}
window.telStartEdit = telStartEdit;

// telSendEdit sends the changed text. On failure the text goes back into the
// composer, so nothing typed is lost.
async function telSendEdit(peer, ed, text) {
  var m = telFindMsg(ed.id);
  if (!m || m.text === text) return;
  await telWhenIdle();
  var r = null;
  await telOp('tel_sending', async function () {
    r = await telCall('/api/tel/edit', { peer: peer, msgId: ed.id, text: text }, 'tel_err_edit');
  });
  if (r) {
    m.text = text;
    m.entities = [];
    m.editDate = r.editDate || Math.floor(Date.now() / 1000);
  } else if (telPeerKey(telState.peer) === ed.key) {
    telState.reply = ed;
    telState.draft = text;
    var box = document.getElementById('telInput');
    if (box) { box.value = text; telGrowInput(box); }
  }
  telRender();
}

function telStartReply(id) {
  telCloseSheet();
  var m = telFindMsg(id);
  if (!m || !telState.peer) return;
  telState.reply = {
    key: telPeerKey(telState.peer), id: id,
    who: m.out ? telT('tel_you') : (m.from || telState.peer.title || ''),
    text: m.text || telMediaLabel(m),
  };
  telRender();
  var box = document.getElementById('telInput');
  if (box) box.focus();
}
window.telStartReply = telStartReply;

function telCancelReply() {
  var wasEdit = telState.reply && telState.reply.edit;
  telState.reply = null;
  if (wasEdit) {
    telState.draft = '';
    var box = document.getElementById('telInput');
    if (box) { box.value = ''; box.style.height = ''; }
  }
  telRender();
}
window.telCancelReply = telCancelReply;

function telCopyMsg(id) {
  telCloseSheet();
  var m = telFindMsg(id);
  if (!m || !m.text) return;
  try {
    if (navigator.clipboard) navigator.clipboard.writeText(m.text).catch(function () { });
    else {
      var ta = document.createElement('textarea');
      ta.value = m.text;
      document.body.appendChild(ta);
      ta.select();
      document.execCommand('copy');
      ta.remove();
    }
  } catch (e) { }
  if (typeof showToast === 'function') showToast(telT('tel_copied'));
}
window.telCopyMsg = telCopyMsg;

function telReplyBarHTML(rp) {
  var who = rp.who ? '<span class="tel-reply-who" dir="auto">' + telEsc(telSafeText(rp.who)) + '</span>' : '';
  var text = rp.text ? telEsc(telSafeText(rp.text)) : telEsc(telT('tel_reply_to'));
  return '<div class="tel-compose-reply" id="telReplyBar">' + icon(rp.edit ? 'pencil' : 'reply') +
    '<span class="tel-compose-reply-body" onclick="telJumpToMsg(' + (rp.id | 0) + ')">' + who +
    '<span class="tel-reply-text" dir="auto">' + text + '</span></span>' +
    '<button class="tel-compose-reply-x"' + TEL_KEEP_FOCUS + ' onclick="telCancelReply()" aria-label="' +
    telAttrQ(telT('tel_reply_cancel')) + '" title="' + telAttrQ(telT('tel_reply_cancel')) + '">' +
    icon('x') + '</button></div>';
}

// ------------------------------------------------------------ sponsored -----
// Telegram's ads in channels and bots. The API terms require showing them, so
// they are fetched -- but last: after the messages and their counters, never through
// telOp (the link stays free), and any operation that starts cancels it.

var telAdCtl = null;
var telAdViewed = {};
var telAdReportOpts = null;

function telAdAbort() {
  if (telAdCtl) {
    try { telAdCtl.abort(); } catch (e) { }
    telAdCtl = null;
    telState.adBusy = false;
    telPaintProgress();
  }
}

async function telLoadAds(key, peer) {
  if (!peer || (peer.kind !== 'channel' && peer.kind !== 'bot') || telState.busy || telState.bg) return;
  telAdAbort();
  var ctl = new AbortController();
  telAdCtl = ctl;
  // Drawn on the strip like any round trip; telAdAbort takes it down.
  telState.adBusy = true;
  telPaintProgress();
  var r = null;
  try {
    r = await telFetch('/api/tel/sponsored', Object.assign(telPost({ peer: peer }), { signal: ctl.signal }));
  } catch (e) { r = null; }
  if (telAdCtl === ctl) {
    telAdCtl = null;
    telState.adBusy = false;
    telPaintProgress();
  }
  if (!r || !r.ok || telPeerKey(telState.peer) !== key) return;
  telThread(key).ads = r.ads || [];
  telRender();
  telAdCheckView();
}

// telAdAct reports a view or a click. Fire and forget: it never shows an error.
function telAdAct(action, ad) {
  try {
    telFetch('/api/tel/sponsored/act', telPost({ action: action, randomId: ad.randomId }))
      .catch(function () { });
  } catch (e) { }
}

function telAdAt(i) {
  if (!telState.peer) return null;
  var ads = telThread(telPeerKey(telState.peer)).ads || [];
  return ads[i] || null;
}

// telAdCheckView counts a view once the ad's whole text is on screen. A bot's
// bar is always in view while it is drawn.
function telAdCheckView() {
  var bar = document.querySelector('#telPane .tel-ad-bar');
  if (bar) {
    var barAd = telAdAt(0);
    if (barAd && !telAdViewed[barAd.randomId] && bar.getBoundingClientRect().height > 0) {
      telAdViewed[barAd.randomId] = true;
      telAdAct('view', barAd);
    }
    return;
  }
  var box = document.getElementById('telMsgs');
  var el = box && box.querySelector('.tel-ad');
  var ad = telAdAt(0);
  if (!el || !ad || telAdViewed[ad.randomId]) return;
  var body = el.querySelector('.tel-ad-text') || el;
  var r = body.getBoundingClientRect(), b = box.getBoundingClientRect();
  if (r.height <= 0 || r.top < b.top || r.bottom > b.bottom) return;
  telAdViewed[ad.randomId] = true;
  telAdAct('view', ad);
}

// telAdHTML draws one ad under the last post, marked as an ad from Telegram.
function telAdHTML(ad) {
  var html = '<div class="tel-msg in tel-ad" dir="auto">' +
    '<span class="tel-ad-head"><span class="tel-ad-badge" dir="auto">' +
    telEsc(telT(ad.recommended ? 'tel_ad_recommended' : 'tel_ad_label')) + '</span>' +
    '<button class="tel-ad-more" onclick="telAdMenu(0)" aria-label="' + telAttrQ(telT('tel_ad_menu')) +
    '" title="' + telAttrQ(telT('tel_ad_menu')) + '">' + icon('more') + '</button></span>' +
    '<span class="tel-ad-note" dir="auto">' + telEsc(telT('tel_ad_note')) + '</span>';
  if (ad.title) html += '<span class="tel-msg-from" dir="auto">' + telEsc(telSafeText(ad.title)) + '</span>';
  if (ad.text) html += '<span class="tel-msg-text tel-ad-text" dir="auto">' + telEsc(telSafeText(ad.text)) + '</span>';
  if (telSafeURL(ad.url)) {
    html += '<span class="tel-btns"><button class="tel-kbd tel-kbd-url" dir="auto" onclick="telAdOpen(0)">' +
      telEsc(telSafeText(ad.button || telT('tel_ad_open'))) + '</button></span>';
  }
  return html + '</div>';
}

// telAdBarHTML draws a bot's ad: a bar above the chat, badged and coloured as
// an ad, the whole of it opening the link as Telegram's apps do.
function telAdBarHTML(ad) {
  var html = '<div class="tel-ad-bar" dir="auto">' +
    '<div class="tel-ad-bar-main" role="button" tabindex="0" onclick="telAdOpen(0)">' +
    '<span class="tel-ad-bar-head"><span class="tel-ad-badge" dir="auto">' +
    telEsc(telT(ad.recommended ? 'tel_ad_recommended' : 'tel_ad_label')) + '</span>' +
    (ad.title ? '<span class="tel-ad-bar-title" dir="auto">' + telEsc(telSafeText(ad.title)) + '</span>' : '') +
    '</span>' +
    (ad.text ? '<span class="tel-ad-text tel-ad-bar-text" dir="auto">' + telEsc(telSafeText(ad.text)) + '</span>' : '') +
    '<span class="tel-ad-bar-note" dir="auto">' + telEsc(telT('tel_ad_note_bot')) + '</span>' +
    '</div>';
  if (telSafeURL(ad.url)) {
    html += '<button class="tel-ad-bar-btn" dir="auto" onclick="telAdOpen(0)">' +
      telEsc(telSafeText(ad.button || telT('tel_ad_open'))) + '</button>';
  }
  html += '<button class="tel-ad-more" onclick="telAdMenu(0)" aria-label="' + telAttrQ(telT('tel_ad_menu')) +
    '" title="' + telAttrQ(telT('tel_ad_menu')) + '">' + icon('more') + '</button>';
  return html + '</div>';
}

// telAdNote says who placed the ad: Telegram, not the channel or the bot.
function telAdNote() {
  return telT(telState.peer && telState.peer.kind === 'bot' ? 'tel_ad_note_bot' : 'tel_ad_note');
}

// telAdOpen counts the click and shows the address before anything opens it.
function telAdOpen(i) {
  var ad = telAdAt(i);
  var url = ad && telSafeURL(ad.url);
  if (!url) return;
  telAdAct('click', ad);
  var tg = (typeof parseTgLink === 'function') ? parseTgLink(url) : null;
  var extra = (tg && tg.user) ? {
    label: telT('tel_open_channel').replace('{u}', tg.user),
    action: function () { telOpenByUsername(tg.user, tg.msgId); },
  } : null;
  if (typeof showLinkSheet === 'function') showLinkSheet(url, extra);
}
window.telAdOpen = telAdOpen;

function telAdMenu(i) {
  var ad = telAdAt(i);
  if (!ad) return;
  var items = '<div class="tel-sheet-head" dir="auto">' + telEsc(telAdNote()) + '</div>';
  if (ad.sponsorInfo || ad.additionalInfo) {
    items += telSheetItem('info', telT('tel_ad_about'), 'telCloseSheet();telAdAbout(' + i + ')');
  }
  if (ad.canReport) items += telSheetItem('fail', telT('tel_ad_report'), 'telAdReport(' + i + ')');
  telSheet(items);
}
window.telAdMenu = telAdMenu;

function telAdAbout(i) {
  var ad = telAdAt(i);
  if (!ad || typeof showInfoDialog !== 'function') return;
  showInfoDialog([ad.sponsorInfo, ad.additionalInfo].filter(Boolean).map(telSafeText).join('\n\n'));
}
window.telAdAbout = telAdAbout;

// telAdReport walks Telegram's report dialogue: reasons to pick, then done.
// k is the picked reason; none on the first step.
async function telAdReport(i, k) {
  telCloseSheet();
  var ad = telAdAt(i);
  if (!ad) return;
  var option = (k !== undefined && telAdReportOpts && telAdReportOpts[k]) ? telAdReportOpts[k].option : '';
  await telWhenIdle();
  var rep = null;
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/sponsored/act', { action: 'report', randomId: ad.randomId, option: option });
    if (r) rep = r.report || {};
  });
  if (!rep) return;
  if (rep.options && rep.options.length) {
    telAdReportOpts = rep.options;
    var items = rep.title ? '<div class="tel-sheet-head" dir="auto">' + telEsc(telSafeText(rep.title)) + '</div>' : '';
    rep.options.forEach(function (o, n) {
      items += telSheetItem('fail', telSafeText(o.text), 'telAdReport(' + i + ',' + n + ')');
    });
    telSheet(items);
    return;
  }
  telAdReportOpts = null;
  if (!telState.peer) return;
  var th = telThread(telPeerKey(telState.peer));
  th.ads = (th.ads || []).filter(function (a) { return a !== ad; });
  telRender();
  if (typeof showToast === 'function') showToast(telT(rep.done === 'hidden' ? 'tel_ad_hidden' : 'tel_ad_reported'));
}
window.telAdReport = telAdReport;

// --------------------------------------------------------------- sheets ------
// One bottom sheet at a time, dismissed by the backdrop or Cancel.

function telCloseSheet() {
  var el = document.getElementById('telSheet');
  if (el) el.remove();
}
window.telCloseSheet = telCloseSheet;

function telSheet(itemsHTML, host) {
  telCloseSheet();
  var insideLightbox = !!host;
  host = host || document.getElementById('telModal');
  if (!host) return;
  var wrap = document.createElement('div');
  wrap.className = 'tel-sheet-overlay';
  wrap.id = 'telSheet';
  wrap.onclick = function (e) { if (e.target === wrap) telCloseSheet(); };
  wrap.innerHTML = '<div class="tel-sheet">' + itemsHTML +
    '<button class="tel-sheet-item tel-sheet-cancel" onclick="telCloseSheet()">' +
    telEsc(telT('tel_cancel')) + '</button></div>';
  host.appendChild(wrap);
  hydrateIcons(wrap);
  if (insideLightbox) {
    wrap.tabIndex = -1;
    wrap.focus();
    wrap.addEventListener('keydown', function (e) {
      if (e.key !== 'Escape') return;
      e.stopPropagation();
      telCloseSheet();
      host.querySelector('.tel-lightbox-quality').focus();
    });
  }
}

function telSheetItem(iconName, label, onclick) {
  return '<button class="tel-sheet-item" onclick="' + onclick + '">' +
    icon(iconName) + ' <span dir="auto">' + telEsc(label) + '</span></button>';
}

function telAccountText(label, identity) {
  var name = telSafeText((identity && identity.name) || '');
  var username = identity && identity.username ? telSafeText(identity.username) : '';
  return '<span class="tel-account-text"><strong dir="auto">' + telEsc(name || (username ? '@' + username : label)) + '</strong>' +
    (name && username ? '<span class="tel-account-handle" dir="ltr">@' + telEsc(username) + '</span>' : '') + '</span>';
}

async function telAccountsSheet() {
  try {
    var r = await telFetch('/api/tel/accounts');
    var current = telPageAccount || 'primary';
    var items = r.accounts.filter(function (account) { return account.authorized; }).map(function (account) {
      var label = telT(account.id === 'primary' ? 'tel_account_primary' : 'tel_account_generic');
      var selected = account.id === current;
      var identity = account.identity;
      if (selected && telState.user) {
        var user = telState.user;
        identity = { name: [user.firstName, user.lastName].filter(Boolean).join(' '), username: user.username };
      }
      var status = selected ? telT('tel_account_current') : '';
      return '<button type="button" class="tel-sheet-item tel-account-choice" data-account="' +
        telAttrQ(account.id) + '" onclick="telSwitchAccount(this.dataset.account)"' +
        (selected ? ' disabled aria-current="true"' : '') + '>' +
        '<span class="tel-account-tile">' + icon('messenger') + '</span>' +
        telAccountText(label, identity) +
        (status ? '<span class="tel-account-status">' + telEsc(status) + '</span>' : '') + '</button>';
    }).join('');
    telSheet('<div class="tel-sheet-head">' + telEsc(telT('tel_accounts')) + '</div>' +
      '<div class="tel-account-list">' + items + '</div>' +
      telMenuItem('add', telT('tel_account_add'), 'telAddAccount(this)', 'green'));
  } catch (e) {
    showToast(telT('tel_account_error'));
  }
}

function telSwitchAccount(id) {
  var url = new URL(location.href);
  url.searchParams.set('telAccount', id);
  location.replace(url.href);
}

async function telAddAccount(button) {
  if (button.disabled) return;
  button.disabled = true;
  try {
    var account = await telFetch('/api/tel/accounts', telPost({}));
    telSwitchAccount(account.id);
  } catch (e) {
    button.disabled = false;
    showToast(telT('tel_account_error'));
  }
}

function telMenuItem(iconName, label, action, color, danger) {
  return '<button type="button" class="tel-sheet-item' + (danger ? ' tel-sheet-danger' : '') +
    '" onclick="' + action + '"><span class="tel-menu-tile tel-menu-' + color + '">' +
    icon(iconName) + '</span><span dir="auto">' + telEsc(label) + '</span></button>';
}

function telQuerySizeMode(value) {
  return ['compact', 'standard', 'wide'].includes(value) ? value : 'auto';
}

function telQuerySizeSheet() {
  var selected = telQuerySizeMode((telState.info || {}).querySize);
  var html = '<div class="tel-sheet-head" dir="auto">' + telEsc(telT('chat_query_size')) + '</div>' +
    '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_query_scope')) + '</div>';
  ['auto', 'compact', 'standard', 'wide'].forEach(function (mode) {
    var on = mode === selected;
    html += '<button type="button" class="tel-sheet-item tel-size-item' + (on ? ' tel-sheet-on' : '') +
      '" data-size="' + mode + '" aria-pressed="' + on + '" onclick="telSetQuerySize(this.dataset.size)">' +
      icon(on ? 'success' : 'stats') + '<span dir="auto"><b>' + telEsc(telT('chat_size_' + mode)) +
      '</b><small>' + telEsc(telT('tel_query_' + mode)) + '</small></span></button>';
  });
  telSheet(html);
}

var telSizeSaving = false;
async function telSetQuerySize(mode) {
  if (telSizeSaving || mode !== telQuerySizeMode(mode)) return;
  telSizeSaving = true;
  try {
    var r = await telCall('/api/tel/query-size', { mode: mode });
    if (!r) { showToast(telState.error || telT('tel_err_generic')); return; }
    var info = telState.info || {};
    info.querySize = r.mode;
    telCloseSheet();
    showToast(telT(info.connected || info.connecting ? 'tel_query_next' : 'chat_query_size_saved'));
  } finally { telSizeSaving = false; }
}
window.telQuerySizeSheet = telQuerySizeSheet;
window.telSetQuerySize = telSetQuerySize;

// telMenu is the ⋮ available in EVERY state, so nothing can strand the user.
function telMenu() {
  var info = telState.info || {};
  var items = telMenuItem('messenger', telT('tel_accounts'), 'telAccountsSheet()', 'blue');
  items += telMenuItem('info', telT('tel_how_it_works'), 'telCloseSheet();telShowIntro()', 'violet');
  items += telMenuItem('refresh', telT('tel_refresh'), 'telCloseSheet();telRefreshNow()', 'green');
  // Alerts: the sound is this page's, the background check is the backend's.
  items += telMenuItem('music', telT(telSoundOff() ? 'tel_sound_off' : 'tel_sound_on'),
    'telToggleSound();telMenu()', 'pink');
  items += telMenuItem(info.watch ? 'success' : 'clock',
    telT(info.watch ? 'tel_watch_on' : 'tel_watch_off'), 'telToggleWatch()', 'amber');
  if (telState.authorized) items += telMenuItem('close', telT('tel_blocked_list'), 'telBlockedList()', 'red');
  if (telReady()) {
    items += telMenuItem('antenna', telT('tel_reload_chats'), 'telCloseSheet();telLoadDialogs(true)', 'blue');
  }
  items += telMenuItem('stats', telT('chat_query_size') + ' · ' +
    telT('chat_size_' + telQuerySizeMode(info.querySize)), 'telQuerySizeSheet()', 'green');
  items += telMenuItem('shield', telT('tel_change_server') +
    (info.server ? ' · ' + telServerName(info.server) : ''), 'telCloseSheet();telChangeServer()', 'teal');
  items += telMenuItem('edit', telT('tel_edit_creds'), 'telEditCredentials()', 'violet');
  items += telMenuItem('log', telT('tel_log'), 'telCloseSheet();telOpenLog()', 'blue');
  if (info.connected) {
    items += telMenuItem('close', telT('tel_disconnect'), 'telCloseSheet();telDisconnect()', 'amber');
  }
  if (info.hasSession || telState.authorized) {
    items += telMenuItem('delete', telT('tel_logout'), 'telLogout()', 'red', true);
  }
  telSheet(items);
}
window.telMenu = telMenu;

// telToggleWatch flips background checking; it spends queries, so it is opt-in.
async function telToggleWatch() {
  var on = !(telState.info && telState.info.watch);
  telCloseSheet();
  if (on) telRequestNotifyPermission();
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/watch', { on: on });
    if (!r) return;
    await telRefreshInfo();
    showToast(telT(on ? 'tel_watch_on_toast' : 'tel_watch_off_toast'));
  });
}
window.telToggleWatch = telToggleWatch;

function telServerName(key) {
  var list = (telState.info && telState.info.servers) || [];
  for (var i = 0; i < list.length; i++) {
    if (list[i].key === key) return list[i].name || list[i].domain || key;
  }
  return key;
}

// telOpenLog shows the app log, where every tunnel query is printed.
function telOpenLog() {
  if (typeof toggleLog === 'function') { closeTel(); toggleLog(); return; }
  showToast(telT('tel_err_generic'));
}
window.telOpenLog = telOpenLog;

// telToggleMute flips a conversation's notifications. The setting is
// Telegram's own, so it follows the account everywhere rather than being a
// local preference this app alone honours.
async function telToggleMute(key) {
  var d = telDialogFor(key);
  if (!d) return;
  var want = !d.muted;
  // Shown straight away: the round trip is seconds on this link, and a switch
  // that does not move when tapped reads as broken.
  d.muted = want;
  telRender();
  var r = await telCall('/api/tel/mute', { peer: d.peer, muted: want }, 'tel_err_generic');
  if (!r || !r.ok) {
    d.muted = !want; // put it back: Telegram did not take it
    telRender();
  }
}
window.telToggleMute = telToggleMute;

function telRowMenu(key) {
  var d = telDialogFor(key);
  if (!d) return;
  var isChannel = d.peer.kind === 'channel' || d.peer.kind === 'forum';
  var items = telSheetItem('messenger', telT('tel_open'), 'telCloseSheet();telOpenPeer(\'' + jsStr(key) + '\')');
  items += telSheetItem(d.muted ? 'bell' : 'bellOff',
    telT(d.muted ? 'tel_unmute' : 'tel_mute'),
    'telCloseSheet();telToggleMute(\'' + jsStr(key) + '\')');
  if (d.peer.username) {
    // Pass the key, not the value: an attribute decodes its escapes before
    // the JS is parsed.
    items += telSheetItem('copy', '@' + d.peer.username,
      'telCloseSheet();telCopyUsername(\'' + jsStr(key) + '\')');
  }
  items += '<button class="tel-sheet-item tel-sheet-danger" onclick="telDeleteChat(\'' + jsStr(key) + '\')">' +
    icon('delete') + ' <span dir="auto">' +
    telEsc(telT(isChannel ? 'tel_leave' : 'tel_delete')) + '</span></button>';
  telSheet(items);
}
window.telRowMenu = telRowMenu;

function telThreadMenu() {
  var peer = telState.peer;
  if (!peer) return;
  var key = telPeerKey(peer);
  var items = telSheetItem('refresh', telT('tel_refresh'), 'telCloseSheet();telThreadFetchNew()');
  // Search lives here rather than in the header, which a phone needs for the
  // name and the line under it.
  items += telSheetItem('magnifier', telT('tel_search'), 'telCloseSheet();telToggleSearch(\'thread\')');
  items += telSheetItem('clock', telT('tel_load_older'), 'telCloseSheet();telThreadFetchOlder()');
  // Mute belongs here as much as in the list: Telegram puts it in the open
  // conversation's own menu, which is where someone reading a noisy channel
  // actually reaches for it.
  var md = telDialogFor(key);
  if (md) {
    items += telSheetItem(md.muted ? 'bell' : 'bellOff',
      telT(md.muted ? 'tel_unmute' : 'tel_mute'),
      'telCloseSheet();telToggleMute(\'' + jsStr(key) + '\')');
  }
  if (peer.username) {
    items += telSheetItem('copy', '@' + peer.username,
      'telCloseSheet();telCopyUsername(\'' + jsStr(key) + '\')');
  }
  if (peer.kind === 'user' || peer.kind === 'bot') {
    var bl = telIsBlocked(peer);
    items += telSheetItem(bl ? 'success' : 'close',
      telT(bl ? 'tel_unblock' : 'tel_block'), 'telCloseSheet();telToggleBlock()');
  }
  items += telSheetItem('arrowLeft', telT('tel_back'), 'telCloseSheet();telBackToList()');
  var vd = telDialogFor(key);
  if (vd && vd.visiting && (peer.kind === 'channel' || peer.kind === 'forum')) {
    items += telSheetItem('success', telT('tel_join'),
      'telCloseSheet();telJoinChannel(\'' + jsStr(key) + '\')');
  }
  if (telDialogFor(key)) {
    var isChannel = peer.kind === 'channel' || peer.kind === 'forum';
    items += '<button class="tel-sheet-item tel-sheet-danger" onclick="telDeleteChat(\'' + jsStr(key) + '\')">' +
      icon('delete') + ' <span dir="auto">' +
      telEsc(telT(isChannel ? 'tel_leave' : 'tel_delete')) + '</span></button>';
  }
  telSheet(items);
}
window.telThreadMenu = telThreadMenu;

// telPeerProfile is the open chat's info: picture, name, what it is and how
// many are in it, every username it holds, a channel's description or a
// person's bio, and what can be done with it. Only the description may cost a
// call (telProfileAbout, at most once a day per chat); the rest came with the conversation. The ⋮
// menu keeps its items too.
function telPeerProfile() {
  var peer = telState.peer;
  if (!peer) return;
  var key = telPeerKey(peer);
  var d = telDialogFor(key);
  var what = peer.direct ? telT('tel_direct_sub') : (telMembersLine(peer) || telT('tel_kind_' + peer.kind));
  var h = '<div class="tel-invite tel-profile">' + telPeerAvatar(peer, 64) +
    '<div class="tel-invite-title" dir="auto">' + telEsc(telSafeText(telPeerTitle(peer))) + '</div>' +
    '<div class="tel-invite-sub" dir="auto">' + telEsc(what) + '</div></div>';
  if (peer.username) {
    // Each one copies on a tap. Left-to-right whatever the UI language.
    var un = function (u) {
      return '<button class="tel-profile-un" dir="ltr" onclick="telCopy(\'' + jsStr('@' + u) + '\')">@' + telEsc(u) + '</button>';
    };
    h += '<div class="tel-profile-field"><div class="tel-profile-label" dir="auto">' + telEsc(telT('tel_info_username')) + '</div>' +
      un(peer.username);
    if (peer.usernames && peer.usernames.length) {
      h += '<div class="tel-profile-also" dir="auto">' + telEsc(telT('tel_info_also')) + ' ' +
        peer.usernames.map(un).join('<span class="tel-profile-sep">' + (telUIDir() === 'rtl' ? '، ' : ', ') + '</span>') + '</div>';
    }
    h += '</div>';
  }
  if (telHasAbout(peer)) {
    h += '<div id="telProfileAbout" data-key="' + telAttrQ(key) + '">' + telAboutHTML(key) + '</div>';
  }
  if (d && d.visiting && (peer.kind === 'channel' || peer.kind === 'forum')) {
    h += telSheetItem('success', telT('tel_join'), 'telCloseSheet();telJoinChannel(\'' + jsStr(key) + '\')');
  }
  // Not a member yet: Join is all there is, as in Telegram.
  if (d && !d.visiting) {
    h += telSheetItem(d.muted ? 'bell' : 'bellOff', telT(d.muted ? 'tel_unmute' : 'tel_mute'),
      'telCloseSheet();telToggleMute(\'' + jsStr(key) + '\')');
  }
  if (peer.kind === 'user' || peer.kind === 'bot') {
    var bl = telIsBlocked(peer);
    h += telSheetItem(bl ? 'success' : 'close', telT(bl ? 'tel_unblock' : 'tel_block'), 'telCloseSheet();telToggleBlock()');
  }
  if (d && !d.visiting) {
    var isChannel = peer.kind === 'channel' || peer.kind === 'forum';
    h += '<button class="tel-sheet-item tel-sheet-danger" onclick="telDeleteChat(\'' + jsStr(key) + '\')">' +
      icon('delete') + ' <span dir="auto">' + telEsc(telT(isChannel ? 'tel_leave' : 'tel_delete')) + '</span></button>';
  }
  telSheet(h);
  if (telHasAbout(peer)) telProfileAbout(key, peer);
}
window.telPeerProfile = telPeerProfile;

// ----------------------------------------------------- report and block -----

// telIsBlocked says whether a person or bot is on the account's blocklist.
function telIsBlocked(peer) {
  return !!peer && (peer.kind === 'user' || peer.kind === 'bot') && !!telState.blocked[String(peer.id)];
}

function telSetBlockedList(list) {
  var m = {};
  (list || []).forEach(function (b) { if (b && b.peer) m[String(b.peer.id)] = b; });
  telState.blocked = m;
}

// telLoadBlocked reads the backend's copy of the blocklist. Loopback only: the
// backend keeps it current from the update stream it already polls, which is
// how a block lifted on another device shows up here.
async function telLoadBlocked() {
  try {
    var r = await telFetch('/api/tel/block');
    if (r && r.ok) {
      var before = JSON.stringify(Object.keys(telState.blocked).sort());
      telSetBlockedList(r.blocked);
      if (JSON.stringify(Object.keys(telState.blocked).sort()) !== before) telRender();
    }
  } catch (e) { }
}
window.telLoadBlocked = telLoadBlocked;

// telSetBlock blocks or unblocks one person or bot. Telegram keeps the list,
// so it holds on every device of the account.
async function telSetBlock(peer, want) {
  if (!peer) return false;
  if (want && !(await showConfirmDialog(telT('tel_block_confirm'), telT('tel_block'), telT('cancel')))) return false;
  await telWhenIdle();
  var ok = false;
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/block', { peer: peer, blocked: want }, 'tel_err_generic');
    ok = !!(r && r.ok);
  });
  if (!ok) return false;
  if (want) telState.blocked[String(peer.id)] = { peer: peer, date: Math.floor(Date.now() / 1000) };
  else delete telState.blocked[String(peer.id)];
  telRender();
  if (typeof showToast === 'function') showToast(telT(want ? 'tel_blocked_done' : 'tel_unblocked_done'));
  return true;
}

async function telToggleBlock() {
  var peer = telState.peer;
  if (peer) await telSetBlock(peer, !telIsBlocked(peer));
}
window.telToggleBlock = telToggleBlock;

// telBlockedList shows the blocklist with Unblock on each row. Opening it
// reads Telegram's own list once (one query); the local copy shows meanwhile.
// state: undefined on opening, then 'done', 'failed' or 'offline'.
async function telBlockedList(state) {
  var rows = Object.keys(telState.blocked).map(function (k) { return telState.blocked[k]; });
  // Most recently blocked first, as Telegram lists them.
  rows.sort(function (a, b) { return (b.date || 0) - (a.date || 0); });
  var offline = !telReady();
  var items = '<div class="tel-sheet-head" dir="auto">' + telEsc(telT('tel_blocked_list')) +
    (rows.length ? ' <span class="tel-blocked-count">' + rows.length + '</span>' : '') + '</div>';
  // Never a bare "loading" that cannot end, and never "nobody" for a list
  // that was not read.
  if (offline || state === 'failed') {
    items += '<div class="tel-hint" dir="auto">' + telEsc(telT(offline ? 'tel_blocked_offline' : 'tel_blocked_failed')) + '</div>';
  } else if (!rows.length) {
    items += '<div class="tel-empty" dir="auto">' + telEsc(telT(state === 'done' ? 'tel_blocked_none' : 'tel_loading')) + '</div>';
  }
  rows.forEach(function (b) {
    var p = b.peer;
    var name = b.deleted ? telT('tel_deleted_account') : (p.title || (p.username ? '@' + p.username : String(p.id)));
    var sub = [];
    if (p.username && !b.deleted) sub.push('@' + p.username);
    if (p.kind === 'bot') sub.push(telT('tel_kind_bot'));
    if (b.date) sub.push(telT('tel_blocked_since').replace('{d}', telFmtDate(b.date)));
    items += '<div class="tel-blocked-row">' + telAvatar(name, 40, b.deleted ? '' : p.thumb) +
      '<span class="tel-blocked-text"><span class="tel-blocked-name" dir="auto">' + telEsc(telSafeText(name)) + '</span>' +
      // Each part isolated: an LTR @username beside an RTL date otherwise
      // reorders the whole line.
      (sub.length ? '<span class="tel-blocked-sub" dir="auto">' + sub.map(function (x) { return '<bdi>' + telEsc(x) + '</bdi>'; }).join(' · ') + '</span>' : '') + '</span>' +
      '<button class="tel-btn tel-blocked-unblock" onclick="telUnblockFromList(\'' + jsStr(String(p.id)) + '\')"' +
      (offline ? ' disabled' : '') + '>' + telEsc(telT('tel_unblock')) + '</button></div>';
  });
  telSheet(items);
  if (state || offline) return;
  await telWhenIdle();
  var r = null;
  await telOp('tel_loading', async function () {
    r = await telCall('/api/tel/block?refresh=1', undefined, 'tel_err_generic');
  });
  if (r && r.ok) telSetBlockedList(r.blocked);
  // Only redrawn if the sheet is still the one the user opened.
  if (document.querySelector('#telSheet .tel-blocked-row, #telSheet .tel-empty, #telSheet .tel-hint')) {
    telBlockedList(r && r.ok ? 'done' : 'failed');
  }
}
window.telBlockedList = telBlockedList;

async function telUnblockFromList(id) {
  var b = telState.blocked[String(id)];
  if (!b) return;
  if (await telSetBlock(b.peer, false)) telBlockedList('done');
}
window.telUnblockFromList = telUnblockFromList;

// telReportMsg walks Telegram's report dialogue for one message: reasons to
// pick, sometimes a comment, then done. opt is the step's option; none first.
var telReportOpts = null;
async function telReportMsg(id, k, opt, comment) {
  telCloseSheet();
  var peer = telState.peer;
  if (!peer) return;
  var option = opt || ((k !== undefined && telReportOpts && telReportOpts[k]) ? telReportOpts[k].option : '');
  await telWhenIdle();
  var rep = null;
  await telOp('tel_working', async function () {
    var r = await telCall('/api/tel/report',
      { peer: peer, ids: [id | 0], option: option, comment: comment || '' }, 'tel_err_generic');
    if (r) rep = r.report || {};
  });
  if (!rep) return;
  if (rep.options && rep.options.length) {
    telReportOpts = rep.options;
    var items = rep.title ? '<div class="tel-sheet-head" dir="auto">' + telEsc(telSafeText(rep.title)) + '</div>' : '';
    rep.options.forEach(function (o, n) {
      items += telSheetItem('fail', telSafeText(o.text), 'telReportMsg(' + (id | 0) + ',' + n + ')');
    });
    telSheet(items);
    return;
  }
  telReportOpts = null;
  if (rep.askComment) {
    var text = await showInputDialog({
      title: telT('tel_report'),
      placeholder: telT(rep.commentOptional ? 'tel_report_comment_opt' : 'tel_report_comment'),
      maxLength: 512,
      allowEmpty: !!rep.commentOptional
    });
    // Cancel always abandons the report. An optional comment may be left
    // empty; a required one may not (showInputDialog answers null for it).
    if (text === null) return;
    return telReportMsg(id, undefined, rep.option, text);
  }
  if (typeof showToast === 'function') showToast(telT('tel_reported'));
}
window.telReportMsg = telReportMsg;

function telNewChatSheet() {
  telSheet('<div class="tel-sheet-head" dir="auto">' + telEsc(telT('tel_new_chat')) + '</div>' +
    '<div class="tel-sheet-form">' +
    '<input id="telNewName" class="tel-input" type="text" dir="ltr" placeholder="@username / t.me/+…" autocomplete="off">' +
    '<button class="tel-btn tel-btn-primary" onclick="telStartNewChat()">' +
    telEsc(telT('tel_open')) + '</button></div>' +
    '<div class="tel-hint" dir="auto">' + telEsc(telT('tel_new_chat_hint')) + '</div>');
  var el = document.getElementById('telNewName');
  if (el) el.focus();
}
window.telNewChatSheet = telNewChatSheet;

// telCopyUsername resolves the @name from the peer key, so no Telegram value
// is interpolated into an inline handler.
function telCopyUsername(key) {
  var d = telDialogFor(key);
  var peer = d ? d.peer : (telState.threads[key] && telState.threads[key].peer);
  if (!peer || !peer.username) return;
  telCopy('@' + peer.username);
}
window.telCopyUsername = telCopyUsername;

function telCopy(v) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(v).then(function () { showToast(telT('tel_copied')); },
      function () { showToast(v); });
    return;
  }
  showToast(v);
}
window.telCopy = telCopy;
