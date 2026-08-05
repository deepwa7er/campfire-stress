// HTTP client for Campfire, modelling what a real browser session does.
//
// A note on parsing: this deliberately uses targeted regexes rather than k6's
// res.html(). A room page is ~400KB of markup once decompressed, and a full
// goquery parse over that on every read at a few hundred VUs makes the *load
// generator* the bottleneck -- which silently understates the server's capacity.
// The patterns below target stable, well-defined attributes emitted by Campfire's
// own templates, and every extraction reports failure rather than guessing.

import http from 'k6/http';
import { metrics } from './metrics.js';

const CSRF_RE = /<meta name="csrf-token" content="([^"]+)"/;
const STREAM_RE = /<turbo-cable-stream-source[^>]*signed-stream-name="([^"]+)"/g;
const ROOM_HREF_RE = /href="\/rooms\/(\d+)"/g;

// Non-global on purpose: these must return the FIRST match in document order.
// Campfire renders messages oldest-first within a page, so the first occurrence
// is the oldest message on that page -- which is the correct pagination cursor.
// Taking the numeric minimum id instead would be wrong: `before` pages by
// created_at, and message ids are not guaranteed to follow chronological order.
const FIRST_MESSAGE_ID_RE = /data-message-id="(\d+)"/;
const FIRST_MESSAGE_TS_RE = /data-message-timestamp="(\d+)"/;
const ANY_MESSAGE_ID_RE = /data-message-id="(\d+)"/g;

// Headers a real Turbo-driven browser sends. The POST Accept is not cosmetic:
// messages#create responds with a turbo-stream, and without it Rails' format
// negotiation returns 406 Not Acceptable.
const NAV_ACCEPT = 'text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8';
const TURBO_ACCEPT = 'text/vnd.turbo-stream.html, text/html, application/xhtml+xml';

// k6 sends no Accept-Encoding unless asked, so without this the harness pulls
// a 412KB room page that a real browser receives as 21KB — a 20x overstatement
// of every byte this test moves, and a workload no actual client produces.
//
// It also moves cost onto the server rather than off it: Campfire compresses
// these responses itself (via Thruster), so asking for compression buys CPU
// work on the machine under test. That is the honest trade, and it is the one
// real users impose.
const ACCEPT_ENCODING = 'gzip, deflate';

const NAV_HEADERS = { Accept: NAV_ACCEPT, 'Accept-Encoding': ACCEPT_ENCODING };
const TURBO_HEADERS = { Accept: TURBO_ACCEPT, 'Accept-Encoding': ACCEPT_ENCODING };

function firstMatch(body, re) {
  const m = re.exec(body);
  return m ? m[1] : null;
}

function allMatches(body, re) {
  // The `g` regexes are module-level, so lastIndex must be reset before reuse.
  re.lastIndex = 0;
  const out = [];
  let m;
  while ((m = re.exec(body)) !== null) out.push(m[1]);
  return out;
}

// The oldest message on a rendered page: its id (the cursor for the next
// `before=` request) and its timestamp (used to verify we really moved
// backwards through time).
function oldestOnPage(body) {
  const id = firstMatch(body, FIRST_MESSAGE_ID_RE);
  const ts = firstMatch(body, FIRST_MESSAGE_TS_RE);
  return {
    id: id === null ? null : parseInt(id, 10),
    timestamp: ts === null ? null : parseInt(ts, 10),
    count: allMatches(body, ANY_MESSAGE_ID_RE).length,
  };
}

function uuid() {
  // Campfire assigns client_message_id itself if omitted, but a real client
  // always sends one, and it is what dedupes an optimistic render against the
  // broadcast echo. Sending one keeps the write path identical to production.
  const hex = '0123456789abcdef';
  let s = '';
  for (let i = 0; i < 36; i++) {
    if (i === 8 || i === 13 || i === 18 || i === 23) s += '-';
    else if (i === 14) s += '4';
    else s += hex[Math.floor(Math.random() * 16)];
  }
  return s;
}

// Performs a real interactive login and returns { ok, cookie, status, reason }.
//
// NOTE: sessions#create is rate limited to 10 requests per 3 minutes per IP, so
// this cannot be used to establish a pool of sessions for a load test -- it will
// start returning 429 after the tenth attempt. Load scenarios use pre-minted
// cookies instead (bin/mint-sessions.sh). This remains for exercising and
// timing the genuine login path.
export function login(baseUrl, email, password) {
  const jar = new http.CookieJar();
  const startedAt = Date.now();

  // The CSRF token is bound to the Rails session, so the GET and the POST must
  // share a jar.
  const loginPage = http.get(`${baseUrl}/session/new`, {
    jar,
    headers: NAV_HEADERS,
    tags: { endpoint: 'login_page' },
  });
  if (loginPage.status !== 200) {
    return { ok: false, status: loginPage.status, reason: 'login page unavailable' };
  }

  const token = firstMatch(loginPage.body, CSRF_RE);
  if (!token) {
    return { ok: false, status: loginPage.status, reason: 'no csrf token on login page' };
  }

  const res = http.post(
    `${baseUrl}/session`,
    { authenticity_token: token, email_address: email, password: password },
    { jar, redirects: 0, tags: { endpoint: 'login' } }
  );

  if (res.status === 429) {
    return { ok: false, status: 429, reason: 'rate limited (10 per 3 minutes per IP)' };
  }

  // A successful login redirects; a failed one re-renders the form with 200.
  if (res.status !== 302) {
    return { ok: false, status: res.status, reason: 'credentials rejected' };
  }

  const cookies = jar.cookiesForURL(`${baseUrl}/`);
  if (!cookies.session_token || !cookies.session_token.length) {
    return { ok: false, status: res.status, reason: 'no session cookie set' };
  }

  metrics.login.add(Date.now() - startedAt);
  return { ok: true, status: res.status, cookie: cookies.session_token[0] };
}

export class CampfireClient {
  constructor(baseUrl, sessionCookie) {
    this.baseUrl = baseUrl;
    this.sessionCookie = sessionCookie;
    // Each VU has its own cookie jar; seed it with the session established in
    // setup() so this VU acts as that specific user. The Rails session cookie
    // (which carries the CSRF token) is then set by the server on first GET.
    http.cookieJar().set(baseUrl, 'session_token', sessionCookie);
  }

  // The rooms this user is actually a member of. Guessing room ids instead
  // produces a flood of 404s -- memberships in the performance seed are highly
  // skewed, so most users can see only a small slice of the 201 rooms.
  sidebarRoomIds() {
    const startedAt = Date.now();
    const res = http.get(`${this.baseUrl}/users/me/sidebar`, {
      headers: NAV_HEADERS,
      tags: { endpoint: 'sidebar' },
    });
    metrics.sidebar.add(Date.now() - startedAt);

    if (res.status !== 200) {
      metrics.errors.add(1, { stage: 'sidebar' });
      return [];
    }

    const ids = allMatches(res.body, ROOM_HREF_RE).map(Number);
    return Array.from(new Set(ids));
  }

  // Opens a room the way the browser does, yielding everything needed to then
  // subscribe over Action Cable and post.
  openRoom(roomId) {
    const startedAt = Date.now();
    const res = http.get(`${this.baseUrl}/rooms/${roomId}`, {
      headers: NAV_HEADERS,
      tags: { endpoint: 'room_open' },
    });
    metrics.roomOpen.add(Date.now() - startedAt);

    if (res.status !== 200) {
      metrics.errors.add(1, { stage: 'room_open' });
      return { ok: false };
    }

    return {
      ok: true,
      csrfToken: firstMatch(res.body, CSRF_RE),
      streamNames: allMatches(res.body, STREAM_RE),
      oldest: oldestOnPage(res.body),
    };
  }

  // Pages backwards through history, mirroring the client's infinite scroll.
  // `cursor` is the oldest message on the page currently held.
  readHistory(roomId, cursor) {
    const url = cursor && cursor.id !== null
      ? `${this.baseUrl}/rooms/${roomId}/messages?before=${cursor.id}`
      : `${this.baseUrl}/rooms/${roomId}/messages`;

    const startedAt = Date.now();
    const res = http.get(url, {
      headers: NAV_HEADERS,
      tags: { endpoint: 'history' },
    });
    metrics.history.add(Date.now() - startedAt);

    // 204 means the room has no more history -- a legitimate end of scroll,
    // not an error, but it does mean this read cost the server almost nothing.
    if (res.status === 204) {
      metrics.historyPaged.add(false);
      return { ok: true, exhausted: true, oldest: null };
    }

    if (res.status !== 200) {
      metrics.errors.add(1, { stage: 'history' });
      metrics.historyPaged.add(false);
      return { ok: false, exhausted: false, oldest: null };
    }

    const oldest = oldestOnPage(res.body);

    // Did we genuinely move backwards in time? Compared on timestamps, since
    // `before` pages by created_at rather than by id. If this rate collapses,
    // reads are re-fetching the same page and the load is not honest.
    const movedBack =
      cursor !== null &&
      cursor.timestamp !== null &&
      oldest.timestamp !== null &&
      oldest.timestamp < cursor.timestamp;
    metrics.historyPaged.add(movedBack);

    return { ok: true, exhausted: false, oldest };
  }

  // Posts a message. The body carries a `k6ts:<epoch_ms>` marker so subscribed
  // VUs can measure end-to-end fan-out latency when the broadcast reaches them.
  postMessage(roomId, csrfToken, text) {
    const startedAt = Date.now();
    const body = `${text} k6ts:${startedAt}`;

    const res = http.post(
      `${this.baseUrl}/rooms/${roomId}/messages`,
      { 'message[body]': body, 'message[client_message_id]': uuid() },
      {
            headers: { 'X-CSRF-Token': csrfToken, ...TURBO_HEADERS },
        tags: { endpoint: 'post_message' },
      }
    );
    metrics.postMessage.add(Date.now() - startedAt);

    if (res.status >= 400) {
      metrics.errors.add(1, { stage: 'post_message' });
      return false;
    }
    return true;
  }
}
