const $ = (id) => document.getElementById(id);
const view = $('view');
const audio = $('audio');

let user = null;
let needsSetup = false;
let books = [];

// ---------- helpers ----------

// Builds an element. Text is always inserted as text, never as HTML.
function h(tag, props, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'class') el.className = v;
    else el.setAttribute(k, v === true ? '' : v);
  }
  el.append(...children.flat().filter((c) => c != null && c !== false));
  return el;
}

class APIError extends Error {
  constructor(status, message, data) {
    super(message);
    this.status = status;
    this.data = data;
  }
}

async function api(method, path, body, opts = {}) {
  let res;
  try {
    res = await fetch('/api' + path, {
      method,
      headers: body ? { 'Content-Type': 'application/json' } : {},
      body: body && JSON.stringify(body),
      ...opts,
    });
  } catch {
    throw new APIError(0, 'Cannot reach the server.');
  }
  const data = await res.json().catch(() => null);
  if (res.ok) return data;
  if (res.status === 401 && user) signedOut();
  throw new APIError(res.status, sentence(data?.error || 'Something went wrong'));
}

const sentence = (s) => s[0].toUpperCase() + s.slice(1) + (s.endsWith('.') ? '' : '.');

let toastTimer;
function toast(msg) {
  $('toast').textContent = msg;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => ($('toast').textContent = ''), 4000);
}

function time(s) {
  s = Math.floor(s);
  const pad = (n) => String(n).padStart(2, '0');
  const hours = Math.floor(s / 3600);
  const min = Math.floor(s / 60) % 60;
  return hours ? `${hours}:${pad(min)}:${pad(s % 60)}` : `${min}:${pad(s % 60)}`;
}

// A form that shows errors inline and disables its button while submitting.
function form(cls, fields, submitLabel, onsubmit) {
  const error = h('p', { class: 'error', role: 'alert' });
  const button = h('button', {}, submitLabel);
  return h('form', {
    class: cls,
    onsubmit: async (e) => {
      e.preventDefault();
      const el = e.currentTarget;
      error.textContent = '';
      button.disabled = true;
      try {
        await onsubmit(Object.fromEntries(new FormData(el)), el);
      } catch (err) {
        error.textContent = err.message;
      } finally {
        button.disabled = false;
      }
    },
  }, fields, button, error);
}

const field = (label, name, props) => h('label', {}, label, h('input', { name, required: true, ...props }));
const newPassword = (label, name) =>
  field(label, name, { type: 'password', minlength: 8, autocomplete: 'new-password' });

// ---------- chapters ----------

const chapterCache = new Map(); // book ID -> { track ID: [{ title, start }] }

async function loadChapters(book) {
  if (chapterCache.has(book.id)) return;
  try {
    chapterCache.set(book.id, await api('GET', `/books/${book.id}/chapters`));
  } catch (err) {
    console.warn(err); // the book still plays without them; retried next time
  }
}

// The book's table of contents: chapters inside files where there are any, and
// otherwise the files themselves.
function contents(book) {
  const chapters = chapterCache.get(book.id) || {};
  return book.tracks.flatMap((t, index) =>
    chapters[t.id]?.map((c) => ({ index, title: c.title, start: c.start, inFile: true })) ||
    [{ index, title: t.title, start: 0 }]);
}

// "Season 1" says little on its own, so add the name of the show.
const fullTitle = (b) => (b.series && !b.number ? `${b.series}, ${b.title}` : b.title);

// Which entry of the contents a position falls in. Seeking can land a hair
// before the requested time, hence the tolerance.
function entryAt(list, index, position) {
  return Math.max(0, list.findLastIndex((e) =>
    e.index < index || (e.index === index && e.start <= position + 0.25)));
}

// ---------- player ----------

// Identifies this open page. The server lets only one player at a time move a
// book's position: the one where the user last pressed play.
const clientId = Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) => n.toString(16).padStart(2, '0')).join('');

const player = {
  book: null,
  index: 0,
  ready: false,     // metadata loaded and start position applied
  startAt: 0,
  synced: false,    // startAt came from the server, so it needs no saving
  settling: false,  // seeking to a position that came from the server
  ended: false,     // reached the end of the last track
  version: 0,       // updatedAt of the newest progress seen for this book
  claimNext: false, // the next save takes the book over from other devices
  claiming: 0,      // take-overs in progress; nothing is saved meanwhile
  savedKey: null,   // last position known to the server; avoids redundant writes
  savedAt: 0,
  pending: 0,
  chain: Promise.resolve(),
  entry: -1,        // current position in contents(book)

  get track() { return this.book.tracks[this.index]; },
  // Until the track is ready the element reports 0, which must not be saved.
  get position() { return this.ready ? audio.currentTime : this.startAt; },

  snapshot() {
    if (!this.book || !this.ready || this.settling || this.claiming) return null;
    return {
      trackId: this.track.id,
      position: audio.currentTime,
      duration: Number.isFinite(audio.duration) ? audio.duration : 0,
      finished: this.ended,
    };
  },

  // Saves are queued so that an older position can't land after a newer one.
  save(keepalive = false) {
    const progress = this.snapshot();
    if (!progress || (keyOf(progress) === this.savedKey && !this.claimNext)) return this.chain;
    const { book, claimNext: claim } = this;
    const key = keyOf(progress);
    this.savedKey = key;
    this.savedAt = Date.now();
    this.claimNext = false;

    const send = async () => {
      // Without a time limit, a request lost to a network change would hold up
      // every save after it.
      const { updatedAt } = await api('PUT', `/books/${book.id}/progress`,
        { ...progress, client: clientId, claim }, { keepalive, signal: AbortSignal.timeout(15000) });
      const listed = books.find((b) => b.id === book.id);
      if (listed) listed.progress = { ...progress, updatedAt };
      if (this.book?.id === book.id) this.version = Math.max(this.version, updatedAt);
    };
    this.pending++;
    // When the page is closing there is no later, so don't wait in the queue.
    this.chain = (keepalive ? send() : this.chain.then(send))
      .catch((err) => {
        if (err.status === 409) return this.lost(book);
        if (this.book?.id === book.id) {
          if (this.savedKey === key) this.savedKey = null; // retried by the timer
          this.claimNext ||= claim;
        }
        if (user) toast('Your position could not be saved. Retrying…');
        console.warn(err);
      })
      .finally(() => this.pending--);
    return this.chain;
  },

  // Another device took this book over: stop here, and move to its position.
  async lost(book) {
    if (this.book?.id !== book.id || this.claiming) return;
    if (!audio.paused) toast('Paused, because this book is playing on another device.');
    audio.pause();
    this.ready = false; // nothing from here may be saved any more
    try {
      const p = await api('GET', `/books/${book.id}/progress`);
      if (this.book?.id === book.id && !this.claiming && p) this.adopt(p, false);
    } catch (err) {
      console.warn(err); // pressing play catches up instead
    }
  },

  // Moves to a position that came from the server.
  adopt(p, autoplay) {
    const index = this.book.tracks.findIndex((t) => t.id === p.trackId);
    if (index < 0) return;
    this.open(this.book, index, p.position, { autoplay, synced: true });
    this.version = p.updatedAt;
    this.ended = p.finished;
  },

  // Makes this the active device. Unless the user picked a specific place, it
  // first catches up with what they listened to elsewhere.
  async claim(catchUp) {
    const { book } = this;
    this.claiming++;
    try {
      await this.chain;
      if (catchUp) {
        const p = await api('GET', `/books/${book.id}/progress`);
        if (this.book?.id !== book.id) return;
        if (p && p.updatedAt > this.version) {
          this.adopt(p, !audio.paused && !p.finished);
          if (p.finished) {
            toast('You finished this book on another device.');
            return;
          }
        }
      }
      if (this.book?.id === book.id) this.claimNext = true;
    } catch (err) {
      console.warn(err); // without a claim, the server still protects newer progress
    } finally {
      this.claiming--;
    }
    this.save();
  },

  open(book, index, position, { autoplay = false, synced = false } = {}) {
    this.save();
    if (this.book?.id !== book.id) {
      this.version = book.progress?.updatedAt || 0;
      this.claimNext = false;
    }
    this.book = book;
    this.index = index;
    this.startAt = position;
    this.synced = synced;
    this.settling = false;
    this.ready = false;
    this.ended = false;
    this.savedKey = null;
    this.entry = -1;
    audio.src = `/api/books/${book.id}/tracks/${this.track.id}`;
    audio.playbackRate = audio.defaultPlaybackRate = Number($('p-rate').value);
    if (autoplay) this.start();
    this.paint();
    loadChapters(book).then(() => {
      this.entry = -1;
      this.paint();
    });
  },

  // Continues the book from where this user left off.
  resume(book) {
    if (this.book?.id === book.id && !this.ended) return this.play();
    const p = book.progress;
    const index = p && !p.finished ? book.tracks.findIndex((t) => t.id === p.trackId) : -1;
    if (index < 0) return this.goTo(book, 0, 0);
    this.open(book, index, p.position, { autoplay: true, synced: true });
    this.claim(true);
  },

  // Plays from a place the user picked, wherever other devices are.
  goTo(book, index, position) {
    if (this.book?.id === book.id && this.index === index && this.ready) {
      this.seek(position);
      this.start();
    } else {
      this.open(book, index, position, { autoplay: true });
    }
    this.claim(false);
  },

  // Playback starts right away, and jumps if another device got further.
  // Browsers may refuse to start it after waiting for the server.
  play() {
    if (this.ended) return this.goTo(this.book, 0, 0);
    this.start();
    this.claim(true);
  },

  start() {
    audio.play().catch((err) => {
      // AbortError only means another track was loaded in the meantime.
      if (err.name === 'NotAllowedError') toast('Press play to start listening.');
    });
  },

  toggle() { audio.paused ? this.play() : audio.pause(); },

  seek(seconds) {
    const max = Number.isFinite(audio.duration) ? audio.duration : Infinity;
    const to = Math.max(0, Math.min(seconds, max));
    this.ended = false;
    this.settling = false;
    if (this.ready) {
      audio.currentTime = to;
    } else {
      this.startAt = to;
      this.synced = false;
    }
    this.paint();
  },

  // Moves by chapter; going back first returns to the start of this one.
  step(delta) {
    const list = contents(this.book);
    const now = entryAt(list, this.index, this.position);
    const restart = delta < 0 && (now === 0 || this.position - list[now].start > 5);
    const to = list[restart ? now : now + delta];
    if (!to) return;
    if (to.index === this.index) this.seek(to.start);
    else this.open(this.book, to.index, to.start, { autoplay: !audio.paused });
  },

  close() {
    audio.pause();
    this.book = null;
    this.ready = false;
    audio.removeAttribute('src');
    audio.load();
    this.describe();
  },

  describe(title = '') {
    $('player').hidden = !this.book;
    document.body.classList.toggle('playing-bar', !!this.book);
    document.title = this.book ? `${fullTitle(this.book)} · Dewey` : 'Dewey';
    if (!this.book) return;
    $('p-book').href = '#/book/' + this.book.id;
    $('p-title').textContent = fullTitle(this.book);
    $('p-track').textContent = title;
    if ('mediaSession' in navigator) {
      navigator.mediaSession.metadata = new MediaMetadata({
        title,
        artist: this.book.author,
        album: fullTitle(this.book),
        artwork: this.book.hasCover ? [{ src: coverURL(this.book) }] : [],
      });
    }
  },

  // The slider and times cover the current chapter, not the whole file.
  paint() {
    if (!this.book || scrubbing) return;
    const list = contents(this.book);
    const now = entryAt(list, this.index, this.position);
    const { start } = list[now];
    if (now !== this.entry) {
      this.entry = now;
      this.describe(list.length > 1 ? [this.track.episode, list[now].title].filter(Boolean).join(' · ') : this.book.author);
      $('p-next').disabled = now + 1 >= list.length;
      markCurrent();
    }
    const known = this.ready && Number.isFinite(audio.duration);
    const end = list[now + 1]?.index === this.index ? list[now + 1].start : audio.duration;
    const elapsed = Math.max(0, this.position - start);
    $('p-now').textContent = time(elapsed);
    $('p-len').textContent = known ? time(end - start) : '–:––';
    $('p-seek').disabled = !known;
    if (known) {
      $('p-seek').max = end - start;
      $('p-seek').value = elapsed;
      $('p-seek').dataset.start = start;
    }
    $('p-seek').setAttribute('aria-valuetext', time(elapsed));
  },
};

const keyOf = (p) => `${p.trackId}:${Math.floor(p.position)}:${p.finished}`;
let scrubbing = false;

audio.addEventListener('loadedmetadata', () => {
  if (!player.book) return;
  player.ready = true;
  if (player.startAt > 0) {
    player.settling = player.synced; // until 'seeked'
    audio.currentTime = Math.min(player.startAt, audio.duration);
  } else if (player.synced) {
    player.savedKey = keyOf({ trackId: player.track.id, position: 0, finished: player.ended });
  }
  player.save();
  player.paint();
});
audio.addEventListener('seeked', () => {
  if (player.settling) {
    // Being where the server said is not news. Saving it could take the book
    // away from the device that is actually playing.
    player.settling = false;
    const snap = player.snapshot();
    if (snap) player.savedKey = keyOf(snap);
  }
  player.save();
});
// Timers may be suspended while a phone is locked, but timeupdate keeps coming.
const autosave = () => {
  if (!player.pending && Date.now() - player.savedAt >= 5000) player.save();
};
setInterval(autosave, 5000);
audio.addEventListener('timeupdate', () => {
  player.paint();
  if (!audio.paused) autosave();
});
for (const type of ['play', 'pause']) {
  audio.addEventListener(type, () => {
    $('p-play').classList.toggle('on', !audio.paused);
    $('p-play').setAttribute('aria-label', audio.paused ? 'Play' : 'Pause');
    if (audio.paused) player.save();
  });
}
audio.addEventListener('ended', () => {
  if (!player.book) return;
  if (player.index + 1 < player.book.tracks.length) {
    player.open(player.book, player.index + 1, 0, { autoplay: true });
  } else {
    player.ended = true;
    player.save();
  }
});
audio.addEventListener('error', () => {
  if (player.book) toast('This track could not be played.');
});
addEventListener('pagehide', () => player.save(true));
const catchUp = () => { if (user) refresh().then(refreshView, () => {}); };
document.addEventListener('visibilitychange', () => {
  if (document.hidden) player.save(true);
  else catchUp();
});
addEventListener('online', catchUp);

$('p-play').onclick = () => player.toggle();
$('p-back').onclick = () => player.seek(player.position - 15);
$('p-fwd').onclick = () => player.seek(player.position + 30);
$('p-prev').onclick = () => player.step(-1);
$('p-next').onclick = () => player.step(1);
$('p-seek').oninput = () => {
  scrubbing = true;
  $('p-now').textContent = time($('p-seek').value);
  $('p-seek').setAttribute('aria-valuetext', time($('p-seek').value));
};
$('p-seek').onchange = () => {
  scrubbing = false;
  player.seek(Number($('p-seek').dataset.start) + Number($('p-seek').value));
};
const savedRate = localStorage.getItem('rate');
$('p-rate').value = [...$('p-rate').options].some((o) => o.value === savedRate) ? savedRate : '1';
$('p-rate').onchange = () => {
  audio.playbackRate = audio.defaultPlaybackRate = Number($('p-rate').value);
  localStorage.setItem('rate', $('p-rate').value);
};

// Volume is remembered in this browser, since it suits the device, not the user.
// Muting is not: opening Dewey to silence would be puzzling.
function setVolume(percent) {
  audio.volume = percent / 100;
  audio.muted = false;
  localStorage.setItem('volume', percent);
}
function paintVolume() {
  const silent = audio.muted || audio.volume === 0;
  $('p-volume').value = audio.muted ? 0 : Math.round(audio.volume * 100);
  $('p-mute').classList.toggle('silent', silent);
  $('p-mute').setAttribute('aria-pressed', silent);
}
audio.addEventListener('volumechange', paintVolume);
$('p-volume').oninput = () => setVolume(Number($('p-volume').value));
$('p-mute').onclick = () => {
  if (audio.volume === 0) setVolume(50); // dragged to zero, so there is nothing to restore
  else audio.muted = !audio.muted;
};
const savedVolume = parseInt(localStorage.getItem('volume'), 10);
if (savedVolume >= 0 && savedVolume <= 100) audio.volume = savedVolume / 100;
paintVolume();

if ('mediaSession' in navigator) {
  const on = (action, fn) => {
    try { navigator.mediaSession.setActionHandler(action, fn); } catch { /* unsupported action */ }
  };
  on('play', () => player.play());
  on('pause', () => audio.pause());
  on('seekbackward', () => player.seek(player.position - 15));
  on('seekforward', () => player.seek(player.position + 30));
  on('previoustrack', () => player.step(-1));
  on('nexttrack', () => player.step(1));
}

// ---------- data ----------

async function refresh() {
  await player.chain;
  books = await api('GET', '/books');
  // If this page is idle and the user listened elsewhere, catch up.
  const p = books.find((b) => b.id === player.book?.id)?.progress;
  if (p && p.updatedAt > player.version && audio.paused && !player.claiming) player.adopt(p, false);
}

const coverURL = (b) => `/api/books/${b.id}/cover`;

// Track lengths aren't known up front, so tracks count equally.
function fraction(b) {
  const p = b.progress;
  if (!p) return 0;
  if (p.finished) return 1;
  const index = Math.max(0, b.tracks.findIndex((t) => t.id === p.trackId));
  return (index + (p.duration ? Math.min(1, p.position / p.duration) : 0)) / b.tracks.length;
}

function progressLabel(b) {
  if (!b.progress) return '';
  return b.progress.finished ? 'Finished' : `${Math.floor(fraction(b) * 100)}%`;
}

function progressText(b) {
  const p = b.progress;
  if (!p) return 'Not started';
  if (p.finished) return 'Finished';
  const index = Math.max(0, b.tracks.findIndex((t) => t.id === p.trackId));
  const at = time(p.position) + (p.duration ? ` of ${time(p.duration)}` : '');
  const list = contents(b);
  const entry = list[entryAt(list, index, p.position)];
  if (entry.inFile) return `${entry.title}, at ${at}`;
  return b.tracks.length > 1 ? `Track ${index + 1} of ${b.tracks.length}, at ${at}` : `At ${at}`;
}

// ---------- views ----------

function cover(b) {
  const fallback = () => h('span', {}, b.title);
  const box = h('div', { class: 'cover' });
  if (b.hasCover) {
    box.append(h('img', { src: coverURL(b), alt: '', loading: 'lazy', onerror: () => box.replaceChildren(fallback()) }));
  } else {
    box.append(fallback());
  }
  return box;
}

let search = '';
let layout = localStorage.getItem('layout') === 'list' ? 'list' : 'cards';

function libraryView() {
  const card = (b) => h('a', { class: 'book', href: '#/book/' + b.id },
    cover(b),
    b.progress && h('progress', { max: 1, value: fraction(b), 'aria-label': 'Progress' }),
    h('div', { class: 'name' }, b.title),
    h('div', { class: 'meta' }, [b.number && `Book ${b.number}`, b.author].filter(Boolean).join(' · ')),
    layout === 'list' && h('div', { class: 'state' }, progressLabel(b)));

  const shelves = h('div');
  const none = h('p', { class: 'muted' });
  const draw = () => {
    const q = search.trim().toLowerCase();
    const found = books.filter((b) => `${b.title} ${b.author} ${b.series || ''}`.toLowerCase().includes(q));
    // The server lists series first, in reading order, then all other books.
    const groups = new Map();
    for (const b of found) {
      const id = b.seriesId || '';
      groups.set(id, [...(groups.get(id) || []), b]);
    }
    shelves.replaceChildren(...[...groups].map(([id, list]) => h('section', { class: 'shelf' },
      id ? h('h2', {}, list[0].series, h('span', { class: 'muted' }, ` ${list.length} ${list.length === 1 ? 'book' : 'books'}`))
        : groups.size > 1 && h('h2', {}, 'Other books'),
      h('div', { class: layout === 'list' ? 'list' : 'grid' }, list.map(card)))));
    none.textContent = found.length ? ''
      : books.length ? 'No books match your search.'
      : user.isAdmin ? 'No books yet. Add audio files to your library folder, then choose Rescan.'
      : 'No books yet. Ask your admin to add some.';
  };
  const box = h('input', {
    type: 'search', placeholder: 'Search title or author', 'aria-label': 'Search books',
    oninput: (e) => { search = e.target.value; draw(); },
  });
  box.value = search;
  draw();

  const choices = [['cards', 'Cards'], ['list', 'List']].map(([value, label]) => h('button', {
    'aria-pressed': String(value === layout),
    onclick: (e) => {
      layout = value;
      localStorage.setItem('layout', value);
      for (const b of choices) b.setAttribute('aria-pressed', String(b === e.currentTarget));
      draw();
    },
  }, label));
  const toggle = h('div', { class: 'toggle', role: 'group', 'aria-label': 'Show books as' }, choices);

  const rescan = user.isAdmin && h('button', {
    class: 'quiet',
    onclick: async (e) => {
      const button = e.currentTarget;
      button.disabled = true;
      try {
        await api('POST', '/scan');
        chapterCache.clear();
        await refresh();
        draw();
        toast(`Library has ${books.length} ${books.length === 1 ? 'book' : 'books'}.`);
      } catch (err) {
        toast(err.message);
      } finally {
        button.disabled = false;
      }
    },
  }, 'Rescan');
  return [h('div', { class: 'bar' }, h('h1', {}, 'Library'), box, toggle, rescan), shelves, none];
}

// The rows of a book's page. Episodes are grouped under their
// name, with their art on the left.
function trackList(b, list) {
  const row = (e, i) => h('li', {}, h('button', { onclick: () => player.goTo(b, e.index, e.start) },
    h('span', { class: 'num' }, String(i + 1)),
    h('span', { class: 'title' }, e.title),
    e.inFile && h('span', { class: 'num' }, time(e.start))));

  const items = [];
  let current, rows;
  list.forEach((e, i) => {
    const track = b.tracks[e.index];
    const { episode } = track;
    if (!episode) {
      items.push(row(e, i));
    } else if (episode === current) {
      rows.append(row(e, i));
    } else {
      const name = [episode, track.episodeTitle].filter(Boolean).join(' · ');
      rows = h('ol', { 'aria-label': name }, row(e, i));
      const art = b.hasCover && h('img', {
        src: `/api/books/${b.id}/tracks/${track.id}/cover`, alt: '', loading: 'lazy', onerror: () => art.remove(),
      });
      items.push(h('li', { class: art ? 'episode' : null },
        art && h('div', { class: 'art' }, art),
        h('div', {}, h('h2', {}, name), rows)));
    }
    current = episode;
  });
  return h('ol', { class: 'tracks' }, items);
}

function bookView(id) {
  const b = books.find((x) => x.id === id);
  if (!b) return [h('h1', {}, 'Book not found'), h('p', {}, h('a', { href: '#/' }, 'Back to the library'))];
  const started = b.progress && !b.progress.finished;
  const list = contents(b);
  return [h('div', { class: 'detail' },
    cover(b),
    h('div', {},
      b.series && h('p', { class: 'series' }, b.number ? `${b.series}, book ${b.number}` : b.series),
      h('h1', {}, b.title),
      b.author && h('p', { class: 'muted' }, b.author),
      h('p', {}, progressText(b)),
      h('div', { class: 'actions' },
        h('button', { onclick: () => player.resume(b) }, started ? 'Resume' : 'Play'),
        b.progress && h('button', { class: 'quiet', onclick: () => player.goTo(b, 0, 0) }, 'Start over'),
        h('a', { class: 'button', href: `/api/books/${b.id}/download`, download: true },
          b.tracks.length > 1 ? 'Download ZIP' : 'Download')),
      list.length > 1 && trackList(b, list)))];
}

function markCurrent() {
  const shown = player.book && location.hash === '#/book/' + player.book.id;
  view.querySelectorAll('.tracks button').forEach((el, i) => {
    if (shown && i === player.entry) el.setAttribute('aria-current', 'true');
    else el.removeAttribute('aria-current');
  });
}

function loginTable(logins) {
  if (!logins.length) return h('p', { class: 'muted' }, 'No sign-ins recorded yet.');
  const when = (ms) => new Date(ms).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
  return h('table', {},
    h('thead', {}, h('tr', {}, h('th', { scope: 'col' }, 'Signed in'), h('th', { scope: 'col' }, 'IP address'))),
    h('tbody', {}, logins.map((l) => h('tr', {}, h('td', {}, when(l.at)), h('td', {}, l.ip)))));
}

async function usersView() {
  const list = h('div', { class: 'panel' });
  const load = async () => {
    const users = await api('GET', '/users');
    list.replaceChildren(...users.map(row));
  };

  const row = (u) => {
    const reset = form('row', [newPassword(`New password for ${u.username}`, 'password')], 'Set password',
      async (data) => {
        await api('PUT', `/users/${u.id}/password`, data);
        toast(`Password updated. ${u.username} will need to sign in again.`);
        reset.reset();
        reset.hidden = true;
      });
    reset.hidden = true;

    const history = h('div', { class: 'logins', hidden: true });
    const showHistory = async (e) => {
      const button = e.currentTarget;
      history.hidden = !history.hidden;
      button.setAttribute('aria-expanded', String(!history.hidden));
      if (history.hidden) return;
      try {
        history.replaceChildren(loginTable(await api('GET', `/users/${u.id}/logins`)));
      } catch (err) {
        history.replaceChildren(h('p', { class: 'error' }, err.message));
      }
    };
    return h('div', { class: 'user' },
      h('div', {},
        h('span', { class: 'who' }, u.username, u.isAdmin && h('span', { class: 'muted' }, ' (admin)'),
          u.directory && h('span', { class: 'muted' }, ' (LDAP)')),
        h('button', { class: 'quiet', 'aria-expanded': 'false', onclick: showHistory }, 'Sign-in history'),
        u.canReset && h('button', {
          class: 'quiet',
          onclick: () => {
            reset.hidden = !reset.hidden;
            if (!reset.hidden) reset.querySelector('input').focus();
          },
        }, 'Change password'),
        !u.isAdmin && h('button', {
          class: 'quiet danger',
          onclick: async () => {
            if (!confirm(`Delete ${u.username}? Their listening progress will be deleted too.`)) return;
            try {
              await api('DELETE', `/users/${u.id}`);
              await load();
            } catch (err) {
              toast(err.message);
            }
          },
        }, 'Delete')),
      u.canReset && reset,
      history);
  };

  await load();
  return [
    h('div', { class: 'bar' }, h('h1', {}, 'Users')),
    h('div', { class: 'panel' }, h('h2', {}, 'Add a user'),
      form('row', [
        field('Username', 'username', { maxlength: 64, autocomplete: 'off', autocapitalize: 'none' }),
        newPassword('Password', 'password'),
      ], 'Add user', async (data, el) => {
        await api('POST', '/users', data);
        el.reset();
        await load();
      })),
    list,
  ];
}

function accountView() {
  if (user.directory) {
    return [
      h('div', { class: 'bar' }, h('h1', {}, user.username)),
      h('div', { class: 'panel' }, h('h2', {}, 'Your password'),
        h('p', { class: 'muted' }, 'You sign in with your shared account, so its password can\'t be changed here.')),
    ];
  }
  return [
    h('div', { class: 'bar' }, h('h1', {}, user.username)),
    h('div', { class: 'panel' }, h('h2', {}, 'Change your password'),
      form('row', [
        field('Current password', 'current', { type: 'password', autocomplete: 'current-password' }),
        newPassword('New password', 'new'),
      ], 'Change password', async (data, el) => {
        await api('PUT', '/password', data);
        el.reset();
        toast('Password changed. Other devices have been signed out.');
      })),
  ];
}

function signInView() {
  return h('div', { class: 'signin' },
    h('h1', {}, needsSetup ? 'Set up Dewey' : 'Sign in to Dewey'),
    needsSetup && h('p', { class: 'muted' }, 'Create the first account. It will be the admin, who manages all other users.'),
    form('stack', [
      field('Username', 'username', { maxlength: 64, autocomplete: 'username', autocapitalize: 'none', autofocus: true }),
      needsSetup ? newPassword('Password', 'password')
        : field('Password', 'password', { type: 'password', autocomplete: 'current-password' }),
    ], needsSetup ? 'Create admin account' : 'Sign in', async (data) => {
      try {
        user = await api('POST', needsSetup ? '/setup' : '/login', data);
      } catch (err) {
        if (err.status !== 409) throw err;
        needsSetup = false; // someone else completed setup first
        render();
        toast(err.message);
        return;
      }
      needsSetup = false;
      render();
    }));
}

function drawNav(route) {
  $('nav').hidden = !user;
  if (!user) return;
  const link = (href, label) => h('a', { href, 'aria-current': href === route && 'page' }, label);
  $('nav').replaceChildren(
    h('a', { class: 'brand', href: '#/' }, 'Dewey'),
    h('span', { class: 'spacer' }),
    link('#/', 'Library'),
    user.isAdmin ? link('#/users', 'Users') : '',
    link('#/account', user.username),
    h('button', { onclick: signOut }, 'Sign out'));
}

async function signOut() {
  audio.pause();
  await player.save();
  try {
    await api('POST', '/logout');
  } catch (err) {
    return toast(err.message);
  }
  history.replaceState(null, '', '/'); // the next user starts at the library
  signedOut();
}

function signedOut() {
  user = null;
  books = [];
  search = '';
  player.close();
  render();
}

// Redraws in place after a background refresh, leaving pages with forms alone.
function refreshView() {
  const route = location.hash || '#/';
  if (user && (route.startsWith('#/book/') || (route === '#/' && document.activeElement?.type !== 'search'))) {
    draw(route);
  }
}

function draw(route) {
  view.replaceChildren(...(route.startsWith('#/book/') ? bookView(route.slice(7)) : libraryView()));
  markCurrent();
}

// Fetched once per page load, so it matches the page that is running.
let version;
async function drawVersion() {
  $('version').hidden = !user || !version;
  if (!user || version) return;
  try {
    ({ version } = await api('GET', '/version'));
  } catch (err) {
    console.warn(err); // tried again at the next page
    return;
  }
  $('version').textContent = `Dewey ${version}`;
  $('version').hidden = !user;
}

let renders = 0;
async function render() {
  const id = ++renders; // a newer navigation wins over a slower older one
  const route = location.hash || '#/';
  drawNav(route);
  drawVersion();
  if (!user) {
    view.replaceChildren(signInView());
    view.querySelector('input').focus();
    return;
  }
  try {
    if (route === '#/users' && user.isAdmin) {
      const nodes = await usersView();
      if (id === renders) view.replaceChildren(...nodes);
    } else if (route === '#/account') {
      view.replaceChildren(...accountView());
    } else {
      await refresh();
      const book = books.find((b) => route === '#/book/' + b.id);
      if (book) await loadChapters(book);
      if (id === renders) draw(route);
    }
  } catch (err) {
    if (id === renders && user) view.replaceChildren(h('p', { class: 'error' }, err.message));
  }
}

addEventListener('hashchange', () => { scrollTo(0, 0); render(); });

try {
  ({ needsSetup, user } = await api('GET', '/status'));
  render();
} catch (err) {
  view.replaceChildren(h('p', { class: 'error' }, err.message));
}
