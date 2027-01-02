// The login page. It starts a login when asked, then shows whatever /api/status says the account is waiting for.
'use strict';

const $ = id => document.getElementById(id);
const hash = new URLSearchParams(location.hash.slice(1));
const key = hash.get('key') || '';
const names = { whatsapp: 'WhatsApp', telegram: 'Telegram' };

let account = hash.get('account') || ''; // the account being linked ('' = still choosing)
let network = hash.get('network') === 'telegram' ? 'telegram' : 'whatsapp';
let phone = '';        // the number a code was asked for
let before = null;     // devices that were linked before this login
let seen = false;      // the server has listed `account`
let missing = 0;       // polls since it stopped listing it
let finished = false;
let busy = false;      // a request that changes things is running: a poll's answer may be out of date
let shownQR = '';
let asking = '';       // 'code' or 'password': what the answer form asks for
let expired = false;

async function api(method, path, body) {
  const headers = {};
  if (key) headers.Authorization = 'Bearer ' + key;
  if (body) headers['Content-Type'] = 'application/json';
  let resp;
  try {
    resp = await fetch(path, { method, headers, body: body && JSON.stringify(body) });
  } catch {
    throw new Error("Wavelet isn't answering. Is it running?");
  }
  if (resp.status === 401) {
    expired = true;
    throw new Error('This page has expired. Run "wavelet login" again to open a new one.');
  }
  if (!resp.ok) {
    const e = await resp.json().catch(() => ({}));
    throw new Error(e.error || 'Wavelet answered with an error (' + resp.status + ').');
  }
  return resp;
}

const accountPath = what => '/api/accounts/' + encodeURIComponent(account) + '/' + what;
const device = a => a.account + ' ' + (a.device || '');
const show = (id, on) => { $(id).hidden = !on; };
// Written only when it changes, so screen readers don't repeat it at every poll.
const text = (id, s) => { if ($(id).textContent !== s) $(id).textContent = s; };

function setError(s) {
  text('error', s || '');
  show('error', !!s);
}

function title(s) {
  if ($('title').textContent === s) return;
  text('title', s);
  $('title').focus();
}

function steps(list) {
  if ($('steps').dataset.for !== list.join('|')) {
    $('steps').dataset.for = list.join('|');
    $('steps').replaceChildren(...list.map(s => Object.assign(document.createElement('li'), { textContent: s })));
  }
  show('steps', list.length > 0);
}

// Keeps what the page is doing in its address, so a reload carries on.
function remember() {
  const h = new URLSearchParams({ network });
  if (account) h.set('account', account);
  if (key) h.set('key', key);
  history.replaceState(null, '', '#' + h);
}

function section(id) {
  for (const s of ['choose', 'link', 'done']) show(s, s === id);
}

const picked = name => document.querySelector(`input[name=${name}]:checked`).value;
const pick = (name, value) => { document.querySelector(`input[name=${name}][value=${value}]`).checked = true; };

// ---------- choosing ----------

let telegramOn = true;

function choose() {
  account = '';
  finished = seen = false;
  missing = 0;
  remember();
  section('choose');
  title('Link an account');
  updateChoice();
}

function updateChoice() {
  network = picked('network');
  const code = picked('method') === 'code', off = network === 'telegram' && !telegramOn;
  show('tgoff', off);
  show('how', !off);
  show('phonebox', code);
  text('codehelp', network === 'telegram' ? 'Telegram sends you a login code, which you type here.'
    : 'You get a code here, which you type in WhatsApp on that phone.');
}

async function start() {
  const body = { network, method: phone ? 'code' : 'qr' };
  if (phone) body.phone = phone;
  await change(async () => {
    const s = await (await api('GET', '/api/status')).json();
    before = new Set(s.accounts.filter(a => a.linked).map(device));
    account = (await (await api('POST', '/api/accounts', body)).json()).account;
    seen = false;
    missing = 0;
    remember();
    waiting('Starting…');
  });
  poll();
}

// change runs f, which changes something on the server, with the buttons off.
async function change(f) {
  busy = true;
  setError('');
  const buttons = [...document.querySelectorAll('button')];
  buttons.forEach(b => { b.disabled = true; });
  try {
    await f();
    return true;
  } catch (e) {
    setError(e.message);
    return false;
  } finally {
    buttons.forEach(b => { b.disabled = false; });
    busy = false;
  }
}

// ---------- linking ----------

function waiting(note, parts = {}) {
  section('link');
  title(parts.title || 'Linking ' + names[network]);
  steps(parts.steps || []);
  show('qr', !!parts.qr);
  text('pair', parts.pair || '');
  show('pair', !!parts.pair);
  show('answer', !!parts.ask);
  show('again', !!parts.again);
  text('note', note);
}

async function showQR(code) {
  if (code === shownQR) return;
  const url = URL.createObjectURL(await (await api('GET', accountPath('qr'))).blob());
  shownQR = code;
  const old = $('qr').src;
  $('qr').src = url;
  if (old) URL.revokeObjectURL(old);
}

function ask(kind, label, hint) {
  if (asking !== kind) {
    asking = kind;
    $('value').value = '';
    $('value').type = kind === 'password' ? 'password' : 'text';
    $('value').inputMode = kind === 'password' ? 'text' : 'numeric';
    setTimeout(() => $('value').focus());
  }
  text('answerlabel', label);
  text('hint', hint);
  show('hint', !!hint);
}

function done(a) {
  finished = true;
  account = '';
  remember();
  section('done');
  title(names[network] + ' is linked');
  const who = a ? (a.push_name ? a.push_name + ' (' + a.account.replace('tg:', '') + ')' : a.account.replace('tg:', '')) : 'Your account';
  text('donetext', who + ' is connected to Wavelet. You can close this page.');
}

async function render(s) {
  const isNew = account === 'new' || account === 'tg:new'; // gets its real name once the phone has scanned the code
  const a = s.accounts.find(x => x.account === account);
  const linked = s.accounts.find(x => x.linked && x.network === network && (isNew ? !before.has(device(x)) : x.account === account));
  if (linked) {
    if (linked.connected) done(linked);
    else waiting('Linked. Connecting…');
    return;
  }
  if (!a) {
    if (!seen) return choose();
    if (++missing >= 4) done(null); // linked again under a name that was linked before
    return;
  }
  seen = true;
  missing = 0;
  if (!a.waiting_for_code && !a.waiting_for_password) asking = '';

  const qr = a.qr || a.login_url;
  if (qr) {
    const polled = account;
    await showQR(qr);
    if (busy || account !== polled) return; // cancelled meanwhile
    waiting('The code changes by itself every so often. Scan the one you see.', { qr: true, title: 'Scan with ' + names[network],
      steps: network === 'telegram' ? ['On your phone, open Telegram › Settings › Devices.', 'Tap Link Desktop Device.', 'Point the phone at this code.']
        : ['On your phone, open WhatsApp › Settings › Linked devices.', 'Tap Link a device.', 'Point the phone at this code.'] });
  } else if (a.pair_code) {
    waiting('If it runs out, a new one appears here.', { pair: a.pair_code, title: 'Type this code in WhatsApp',
      steps: ['On the phone with this number, open WhatsApp › Settings › Linked devices.', 'Tap Link a device, then Link with phone number instead.', 'Type this code.'] });
  } else if (a.pair_code_after) {
    const t = new Date(a.pair_code_after).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
    waiting('WhatsApp is limiting codes for this number. The next one comes after ' + t + '. A QR code works right away: cancel and choose it.');
  } else if (a.pair_paused) {
    phone = phone || a.account;
    waiting('No code was used, so Wavelet stopped asking for new ones.', { again: true });
  } else if (a.waiting_for_code) {
    ask('code', 'Login code', 'Telegram sent you this code' + (a.code_sent_via ? ' (by ' + a.code_sent_via + ').' : '.'));
    waiting('', { ask: true, title: 'Enter your Telegram code' });
  } else if (a.waiting_for_password) {
    ask('password', 'Two-step verification password', a.password_hint ? 'Hint: ' + a.password_hint : '');
    waiting('Wavelet uses it once and never stores it.', { ask: true, title: 'Enter your Telegram password' });
  } else if (!a.linking && a.error) {
    choose();
    setError(a.error);
  } else {
    waiting('Waiting for ' + names[network] + '…');
  }
}

let timer = 0, lost = false;

async function poll() {
  clearTimeout(timer);
  if (account && !busy && !finished && !expired) {
    const polled = account;
    try {
      const s = await (await api('GET', '/api/status')).json();
      if (!before) before = new Set(s.accounts.filter(a => a.linked).map(device));
      if (lost) { lost = false; setError(''); }
      if (polled === account && !busy && !finished) await render(s);
    } catch (e) {
      lost = true;
      setError(e.message);
    }
  }
  clearTimeout(timer);
  timer = setTimeout(poll, 1000);
}

// ---------- buttons ----------

$('choose').addEventListener('change', () => { setError(''); updateChoice(); });
$('choose').addEventListener('submit', e => {
  e.preventDefault();
  phone = picked('method') === 'code' ? $('phone').value.trim() : '';
  if (picked('method') === 'code' && !phone) {
    setError('Enter the phone number, with its country code.');
    $('phone').focus();
    return;
  }
  start();
});
$('answer').addEventListener('submit', async e => {
  e.preventDefault();
  const value = $('value').value.trim(), kind = asking;
  if (!value) return;
  const ok = await change(() => api('POST', accountPath(kind), { [kind]: value }));
  $('value').value = '';
  if (!ok) $('value').focus();
  poll();
});
$('again').addEventListener('click', start);
$('back').addEventListener('click', async () => {
  await change(async () => {
    // Nothing to stop if it is gone already; if it has just been linked, the server leaves it alone.
    await api('POST', accountPath('cancel'), {}).catch(() => {});
    choose();
  });
});
$('another').addEventListener('click', choose);

(async () => {
  pick('network', network);
  if (hash.get('method') === 'code') pick('method', 'code');
  try {
    telegramOn = (await (await api('GET', '/api/settings')).json()).telegram;
  } catch (e) {
    setError(e.message);
  }
  if (account) waiting('Starting…');
  else choose();
  poll();
})();
