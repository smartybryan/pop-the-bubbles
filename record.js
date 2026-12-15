/* --------------------------------------------------------------------------
 * The recording page. Walks through every phrase in phrases.js, records a
 * take of each, cleans it up, and saves the lot to the game's server in one go.
 *
 *   record   MediaRecorder, in whatever format this browser makes
 *   clean    decode, mix to mono at 44.1 kHz, trim the silence off both ends,
 *            level the volume, fade the edges (see cleanTake)
 *   encode   mp3 with lamejs, so every browser can play every clip
 *   keep     in IndexedDB as a draft, so a session can stop and pick up later
 *   send     one upload to the server, which saves the clips and updates
 *            voice/index.json (see sendToServer; the server is main.go)
 * ----------------------------------------------------------------------- */

'use strict';

const $ = id => document.getElementById(id);

const RATE = 44100;
const KBPS = 64;          // mono speech: ~8 KB a second, and sounds fine
const MAX_TAKE_MS = 12000;

const state = {
  current: 0,               // index into PHRASES
  drafts: new Map(),        // id -> { id, blob, duration }
  published: {},            // id -> version, from voice/index.json
  recording: null,          // { recorder, chunks, timer } while recording
  stream: null,             // the microphone, kept open between takes
  playing: null,
};

let audio = null;
const ctx = () => audio || (audio = Sound.unlock());


/* ------------------------------------------------------------------ drafts */

const db = (() => {
  let opened = null;
  const open = () => opened || (opened = new Promise((ok, fail) => {
    const req = indexedDB.open('popBubbles.recorder', 1);
    req.onupgradeneeded = () => req.result.createObjectStore('drafts', { keyPath: 'id' });
    req.onsuccess = () => ok(req.result);
    req.onerror = () => fail(req.error);
  }));
  const run = async (mode, fn) => {
    const d = await open();
    return new Promise((ok, fail) => {
      const tx = d.transaction('drafts', mode);
      const req = fn(tx.objectStore('drafts'));
      tx.oncomplete = () => ok(req && req.result);
      tx.onerror = () => fail(tx.error);
    });
  };
  return {
    all: () => run('readonly', s => s.getAll()),
    put: draft => run('readwrite', s => s.put(draft)),
    remove: id => run('readwrite', s => s.delete(id)),
  };
})();


/* -------------------------------------------------------------- recording */

async function microphone() {
  if (state.stream && state.stream.active) return state.stream;
  state.stream = await navigator.mediaDevices.getUserMedia({
    audio: { channelCount: 1, echoCancellation: false, noiseSuppression: true, autoGainControl: false },
  });
  // a level meter, so it's plain whether the mic is hearing anything
  const source = ctx().createMediaStreamSource(state.stream);
  const analyser = ctx().createAnalyser();
  analyser.fftSize = 1024;
  source.connect(analyser);
  const data = new Float32Array(analyser.fftSize);
  const tick = () => {
    if (state.recording) {
      analyser.getFloatTimeDomainData(data);
      const peak = data.reduce((m, v) => Math.max(m, Math.abs(v)), 0);
      $('meter-bar').style.width = `${Math.min(100, peak * 140)}%`;
    } else {
      $('meter-bar').style.width = '0';
    }
    requestAnimationFrame(tick);
  };
  tick();
  return state.stream;
}

async function startRecording() {
  stopPlaying();
  let stream;
  try {
    stream = await microphone();
  } catch (e) {
    setStudioState('The microphone is blocked. Allow it for this page and try again.', 'bad');
    return;
  }
  const recorder = new MediaRecorder(stream);
  const chunks = [];
  recorder.ondataavailable = e => { if (e.data.size) chunks.push(e.data); };
  recorder.onstop = () => finishTake(new Blob(chunks, { type: recorder.mimeType }));
  recorder.start();
  state.recording = { recorder, timer: setTimeout(stopRecording, MAX_TAKE_MS) };
  $('btn-record').classList.add('recording');
  $('record-label').textContent = 'Stop';
  setStudioState('Recording…');
}

function stopRecording() {
  const rec = state.recording;
  if (!rec) return;
  clearTimeout(rec.timer);
  state.recording = null;
  rec.recorder.stop();
  $('btn-record').classList.remove('recording');
  $('record-label').textContent = 'Record';
  setStudioState('Cleaning up…');
}

async function finishTake(raw) {
  const phrase = PHRASES[state.current];
  try {
    const samples = await cleanTake(raw);
    if (!samples) {
      setStudioState("That one came out silent. Check the mic and try again.", 'bad');
      return;
    }
    const draft = { id: phrase.id, blob: encodeMp3(samples), duration: samples.length / RATE };
    state.drafts.set(draft.id, draft);
    await db.put(draft);
    render();
    playDraft();
  } catch (e) {
    setStudioState(`Couldn't use that take: ${e.message}`, 'bad');
  }
}


/* --------------------------------------------------------------- clean-up */

const decode = data => new Promise((ok, fail) => ctx().decodeAudioData(data, ok, fail));

// Returns the cleaned-up take as mono samples at RATE, or null if it's silent.
async function cleanTake(blob) {
  const decoded = await decode(await blob.arrayBuffer());

  // mix down to mono at 44.1 kHz, whatever the mic gave us
  const Offline = window.OfflineAudioContext || window.webkitOfflineAudioContext;
  const offline = new Offline(1, Math.ceil(decoded.duration * RATE), RATE);
  const src = offline.createBufferSource();
  src.buffer = decoded;
  src.connect(offline.destination);
  src.start();
  const mono = (await offline.startRendering()).getChannelData(0);

  // loudness in 10 ms frames
  const FRAME = Math.round(RATE * 0.01);
  const frames = [];
  for (let i = 0; i < mono.length; i += FRAME) {
    let sum = 0;
    const end = Math.min(mono.length, i + FRAME);
    for (let j = i; j < end; j++) sum += mono[j] * mono[j];
    frames.push(Math.sqrt(sum / (end - i)));
  }
  const loudest = Math.max(...frames);
  if (loudest < 0.003) return null;

  // Trim: speech is wherever a frame gets above a fraction of the loudest.
  // Keep a little before (soft starts like "h") and more after (trailing "s").
  const threshold = Math.max(loudest * 0.06, 0.002);
  const first = frames.findIndex(f => f > threshold);
  let last = frames.length - 1;
  while (last > first && frames[last] <= threshold) last--;
  const start = Math.max(0, (first - 5) * FRAME);
  const end = Math.min(mono.length, (last + 12) * FRAME);
  const out = mono.slice(start, end);

  // Level: bring the speech (not the gaps) to the same loudness every time,
  // without letting the peaks clip.
  const voiced = frames.slice(first, last + 1).filter(f => f > threshold);
  const speechRms = Math.sqrt(voiced.reduce((s, f) => s + f * f, 0) / voiced.length);
  const peak = out.reduce((m, v) => Math.max(m, Math.abs(v)), 0);
  const gain = Math.min(0.12 / speechRms, 0.95 / peak);

  // fade the edges so a cut never clicks
  const fade = Math.round(RATE * 0.015);
  for (let i = 0; i < out.length; i++) {
    const edge = Math.min(1, i / fade, (out.length - 1 - i) / fade);
    out[i] *= gain * edge;
  }
  return out;
}

function encodeMp3(samples) {
  const encoder = new lamejs.Mp3Encoder(1, RATE, KBPS);
  const pcm = new Int16Array(samples.length);
  for (let i = 0; i < samples.length; i++) {
    pcm[i] = Math.max(-32768, Math.min(32767, Math.round(samples[i] * 32767)));
  }
  const parts = [];
  for (let i = 0; i < pcm.length; i += 1152) {
    const chunk = encoder.encodeBuffer(pcm.subarray(i, i + 1152));
    if (chunk.length) parts.push(chunk);
  }
  const tail = encoder.flush();
  if (tail.length) parts.push(tail);
  return new Blob(parts, { type: 'audio/mpeg' });
}


/* ---------------------------------------------------------------- playback */

function stopPlaying() {
  if (state.playing) {
    try { state.playing.stop(); } catch (e) {}
    state.playing = null;
  }
}

async function playBlob(blob) {
  stopPlaying();
  const buffer = await decode(await blob.arrayBuffer());
  const src = ctx().createBufferSource();
  src.buffer = buffer;
  src.connect(ctx().destination);
  src.start();
  state.playing = src;
}

async function playDraft() {
  const phrase = PHRASES[state.current];
  const draft = state.drafts.get(phrase.id);
  if (draft) {
    await playBlob(draft.blob);
    setStudioState(`New take, ${draft.duration.toFixed(1)} s, waiting to send.`);
    return;
  }
  const version = state.published[phrase.id];
  if (version) {
    try {
      const res = await fetch(`voice/${phrase.id}.mp3?v=${version}`);
      if (!res.ok) throw new Error(res.status);
      await playBlob(await res.blob());
      setStudioState('This is the saved one.');
    } catch (e) {
      setStudioState("Couldn't play the saved one. Check the connection and try again.", 'bad');
    }
  }
}


/* ----------------------------------------------------------------- server */

// What the server says about this device. server is false when the page
// isn't on the game's server (opened off disk, or an old static copy).
const session = { server: false, signedIn: false };

async function api(path, { method = 'GET', body, json } = {}) {
  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    cache: 'no-store',
    headers: { 'X-Pop': '1', ...(json ? { 'Content-Type': 'application/json' } : {}) },
    body: json ? JSON.stringify(json) : body,
  });
  const info = await res.json().catch(() => ({}));
  if (!res.ok) {
    const err = new Error(info.error || res.statusText || 'no answer');
    err.status = res.status;
    throw err;
  }
  return info;
}

function explain(e) {
  if (e.status === 401) return 'This device is signed out. Sign in (top of the page) and send again.';
  if (e.status === 413) return 'That was too much at once. Try sending fewer.';
  if (!e.status) return "Couldn't reach the server. Check the connection and try again.";
  return `The server said: ${e.message}`;
}

async function checkSession() {
  try {
    const me = await api('api/me');
    session.server = true;
    session.signedIn = !!me.signedIn;
  } catch (e) {
    session.server = false;
    session.signedIn = false;
  }
}

async function signIn() {
  const password = $('pw').value;
  if (!password) { showMessage('pw-message', 'Type the password first.'); return; }
  showMessage('pw-message', 'Checking…');
  try {
    await api('api/login', { method: 'POST', json: { password } });
    session.signedIn = true;
    $('pw').value = '';
    showMessage('pw-message', 'Signed in. This device can save recordings for a year.', 'good');
  } catch (e) {
    showMessage('pw-message', e.status ? e.message : explain(e), 'bad');
  }
  renderSetup();
  render();
}

async function signOut() {
  try { await api('api/logout', { method: 'POST' }); } catch (e) {}
  session.signedIn = false;
  showMessage('pw-message', 'Signed out on this device.');
  renderSetup();
  render();
}

/* Everything in one upload. The server saves each clip, gives it a version
 * (the start of a hash of its contents, so a new take gets past a
 * home-screen cache), and answers with the new voice/index.json. The game
 * uses the new takes the next time it's opened. */
async function sendToServer() {
  const drafts = [...state.drafts.values()];
  if (!drafts.length || !session.signedIn) return;
  setSending(true, `Sending ${drafts.length}…`);

  const form = new FormData();
  for (const draft of drafts) form.append(draft.id, draft.blob, `${draft.id}.mp3`);
  try {
    const result = await api('api/voice', { method: 'POST', body: form });
    state.published = result.index;
    for (const draft of drafts) {
      state.drafts.delete(draft.id);
      await db.remove(draft.id);
    }
    render();
    setSending(false, `Saved ${drafts.length}. The game uses them the next time it's opened.`, 'good');
  } catch (e) {
    if (e.status === 401) { session.signedIn = false; renderSetup(); }
    setSending(false, explain(e), 'bad');
  }
}

function setSending(busy, text, kind = '') {
  $('send').disabled = busy || !state.drafts.size || !session.signedIn;
  $('send').textContent = busy ? 'Sending…' : 'Save to the server';
  showMessage('send-message', text, kind);
}


/* ---------------------------------------------------------------- render */

function showMessage(id, text, kind = '') {
  const el = $(id);
  el.textContent = text || '';
  el.className = `rec-message ${kind}`;
}

function setStudioState(text, kind = '') {
  $('studio-state').textContent = text;
  $('studio-state').className = `studio-state ${kind === 'bad' ? 'rec-message bad' : ''}`;
}

function renderSetup() {
  $('setup-status').textContent = !session.server
    ? "Saving: this copy of the game can't save recordings"
    : session.signedIn ? 'Saving: signed in on this device' : 'Saving: signed out -- tap here to sign in';
  $('pw-signin').disabled = !session.server;
  $('pw-signout').disabled = !session.server || !session.signedIn;
  if (!session.server) {
    showMessage('pw-message', "Recordings can only be saved from the game's own server. Takes are still kept on this device.");
  }
}

function render() {
  const phrase = PHRASES[state.current];
  const group = PHRASE_GROUPS.find(g => g.id === phrase.group);
  $('studio-group').textContent = `${group.title} · ${state.current + 1} of ${PHRASES.length}`;
  $('studio-text').textContent = phrase.show || phrase.text;
  $('studio-tip').textContent = group.tip;
  $('btn-prev').disabled = state.current === 0;
  $('btn-next').disabled = state.current === PHRASES.length - 1;

  const hasDraft = state.drafts.has(phrase.id);
  const hasPublished = !!state.published[phrase.id];
  $('btn-play').disabled = !hasDraft && !hasPublished;
  $('btn-discard').disabled = !hasDraft;
  if (!state.recording) {
    setStudioState(hasDraft ? 'New take, waiting to send.' : hasPublished ? 'Saved. Record again to replace it.' : 'Not recorded yet.');
  }

  const done = PHRASES.filter(p => state.drafts.has(p.id) || state.published[p.id]).length;
  $('summary-text').innerHTML =
    `<b>${done}</b> of ${PHRASES.length} recorded` +
    (state.drafts.size ? ` · <b>${state.drafts.size}</b> waiting to send` : '');
  $('send').disabled = !state.drafts.size || !session.signedIn;
  if (state.drafts.size && !session.signedIn) {
    showMessage('send-message', session.server
      ? 'Sign in (top of the page) to save these.'
      : "These can't be saved from here; open the recording page on the game's server.");
  }

  for (const el of document.querySelectorAll('.check-item')) {
    const id = el.dataset.id;
    el.classList.toggle('current', id === phrase.id);
    el.classList.toggle('draft', state.drafts.has(id));
    el.classList.toggle('published', !!state.published[id]);
  }
}

function buildChecklist() {
  const list = $('checklist');
  for (const group of PHRASE_GROUPS) {
    const section = document.createElement('div');
    section.className = 'check-group';
    section.innerHTML = `<h2>${group.title}</h2><p>${group.tip}</p>`;
    const items = document.createElement('div');
    items.className = 'check-items';
    PHRASES.forEach((phrase, i) => {
      if (phrase.group !== group.id) return;
      const btn = document.createElement('button');
      btn.className = 'check-item';
      btn.dataset.id = phrase.id;
      btn.textContent = phrase.show || phrase.text;
      btn.addEventListener('click', () => select(i));
      items.appendChild(btn);
    });
    section.appendChild(items);
    list.appendChild(section);
  }
}

function select(i) {
  if (state.recording) return;
  stopPlaying();
  state.current = Math.max(0, Math.min(PHRASES.length - 1, i));
  render();
}

function nextMissing() {
  for (let step = 1; step <= PHRASES.length; step++) {
    const i = (state.current + step) % PHRASES.length;
    const id = PHRASES[i].id;
    if (!state.drafts.has(id) && !state.published[id]) { select(i); return; }
  }
  setStudioState('Everything is recorded!');
}

async function discard() {
  const id = PHRASES[state.current].id;
  stopPlaying();
  state.drafts.delete(id);
  await db.remove(id);
  render();
}


/* ---------------------------------------------------------------- wire up */

$('btn-record').addEventListener('click', () => (state.recording ? stopRecording() : startRecording()));
$('btn-play').addEventListener('click', playDraft);
$('btn-prev').addEventListener('click', () => select(state.current - 1));
$('btn-next').addEventListener('click', () => select(state.current + 1));
$('btn-next-missing').addEventListener('click', nextMissing);
$('btn-discard').addEventListener('click', discard);
$('send').addEventListener('click', sendToServer);
$('pw-signin').addEventListener('click', signIn);
$('pw-signout').addEventListener('click', signOut);
$('pw').addEventListener('keydown', e => { if (e.key === 'Enter') signIn(); });

document.addEventListener('keydown', e => {
  if (e.target.closest('input, textarea, select, summary')) return;
  if (e.key === ' ') {
    e.preventDefault();
    if (state.recording) stopRecording(); else startRecording();
  } else if (e.key === 'ArrowRight') select(state.current + 1);
  else if (e.key === 'ArrowLeft') select(state.current - 1);
  else if (e.key === 'p' || e.key === 'P') playDraft();
});

async function start() {
  buildChecklist();
  await checkSession();
  renderSetup();
  if (session.server && !session.signedIn) $('setup').open = true;
  if (!window.MediaRecorder || !navigator.mediaDevices) {
    setStudioState('This browser can’t record. Try Safari or Chrome, opened from the published site.', 'bad');
    $('btn-record').disabled = true;
  }
  try {
    for (const draft of await db.all()) state.drafts.set(draft.id, draft);
  } catch (e) { /* private mode: takes just won't survive a reload */ }
  try {
    state.published = await (await fetch('voice/index.json', { cache: 'no-cache' })).json();
  } catch (e) { /* nothing published yet, or opened off disk */ }
  render();
  if (state.drafts.size || Object.keys(state.published).length) nextMissingFromStart();
}

// Pick up where the last session stopped: the first phrase not yet recorded.
function nextMissingFromStart() {
  const i = PHRASES.findIndex(p => !state.drafts.has(p.id) && !state.published[p.id]);
  if (i >= 0) select(i);
}

start();
