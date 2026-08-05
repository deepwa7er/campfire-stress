// One simulated user session, shared by every scenario.
//
// Scenarios differ only in load *shape* (how many VUs, ramped how). The
// behaviour of a single user is identical across them and lives here, so a fix
// to the browsing model applies to every scenario at once.
//
// An iteration models a whole session rather than a single request: the user
// opens a room, holds Action Cable subscriptions for its entire duration, and
// performs actions on a think-time timer. Actions are driven by the event loop
// via setTimeout, which is what keeps the WebSocket open across them -- k6 ends
// an iteration when the event loop drains, not when the default function
// returns.

import http from 'k6/http';
import { sleep } from 'k6';
import {
  BASE_URL, CABLE_URL, USER_POOL, SESSION_SECONDS,
  HOT_ROOM_ID, HOT_ROOM_SHARE, ACTION_WEIGHTS, THINK_MIN_MS, THINK_MAX_MS,
  SESSIONS_FILE, ROOM_SIZE, ROOMS_FILE,
} from '../config.js';
import { CampfireClient } from './campfire.js';
import { Cable, identifiers } from './cable.js';
import { metrics } from './metrics.js';

// Loaded once at init. open() is only available in the init context, and this
// file is imported by every scenario, so the cookies are parsed a single time
// and shared with all VUs.
const MINTED_SESSIONS = JSON.parse(open(SESSIONS_FILE));

// Only read when a size is actually being targeted, so runs that don't use the
// room-size lever don't require the manifest to exist.
const SIZED_ROOMS = ROOM_SIZE === null ? null : JSON.parse(open(ROOMS_FILE));

// Room ids of the requested size, as a lookup. bin/seed-rooms.sh partitions the
// user pool, so a given user is in exactly one of these.
const TARGET_ROOM_IDS = (() => {
  if (SIZED_ROOMS === null) return null;

  const ids = SIZED_ROOMS[String(ROOM_SIZE)];
  if (!ids || ids.length === 0) {
    throw new Error(
      `ROOM_SIZE=${ROOM_SIZE} is not in ${ROOMS_FILE} ` +
      `(have: ${Object.keys(SIZED_ROOMS).join(', ')}). ` +
      'Re-run bin/seed-rooms.sh with that size included.'
    );
  }
  return new Set(ids);
})();

const FANOUT_RE = /k6ts:(\d+)/;

const CHATTER = [
  'Looks good to me.',
  'Any idea what caused that?',
  'Shipping it now.',
  'I can reproduce that locally.',
  'Numbers look better after the change.',
  'Taking a look.',
];

function randomBetween(min, max) {
  return min + Math.random() * (max - min);
}

function pick(list) {
  return list[Math.floor(Math.random() * list.length)];
}

// Weighted choice over the action mix in config.js.
function chooseAction() {
  const entries = Object.entries(ACTION_WEIGHTS);
  const total = entries.reduce((sum, [, w]) => sum + w, 0);
  let roll = Math.random() * total;
  for (const [name, weight] of entries) {
    roll -= weight;
    if (roll <= 0) return name;
  }
  return entries[entries.length - 1][0];
}

// Prepares the shared pool of user sessions, and proves one of them actually
// works before any load is generated.
//
// Cookies are minted out of band (bin/mint-sessions.sh) rather than obtained by
// logging in: sessions#create is rate limited to 10 per 3 minutes per IP, which
// makes login-based setup impossible past ten users.
export function loadSessionPool() {
  const sessions = MINTED_SESSIONS.slice(0, USER_POOL).map((s) => s.cookie);

  if (sessions.length === 0) {
    throw new Error(
      `${SESSIONS_FILE} contains no sessions. Run bin/mint-sessions.sh first.`
    );
  }

  // Session tokens are recreated whenever the performance instance is rebuilt or
  // reseeded, which silently invalidates a stale sessions.json. Without this
  // check that shows up as every request redirecting to the login page --
  // reported as a clean, fast, and completely meaningless run.
  const probe = http.get(`${BASE_URL}/users/me/sidebar`, {
    headers: { Cookie: `session_token=${sessions[0]}` },
    redirects: 0,
    tags: { endpoint: 'session_probe' },
  });

  if (probe.status !== 200) {
    throw new Error(
      `Session cookie from ${SESSIONS_FILE} is not valid (probe returned ` +
      `${probe.status} instead of 200). If the performance instance was rebuilt ` +
      'or reseeded, re-run bin/mint-sessions.sh.'
    );
  }

  if (sessions.length < USER_POOL) {
    // Surfaced rather than swallowed: a short pool means VUs share identities,
    // which distorts presence and unread bookkeeping.
    console.warn(
      `Only ${sessions.length} sessions available but USER_POOL=${USER_POOL}; ` +
      `re-run bin/mint-sessions.sh with SESSION_COUNT=${USER_POOL}.`
    );
  }

  console.log(`Loaded ${sessions.length} pre-minted sessions for ${BASE_URL}`);
  return { sessions };
}

// Subscribe to everything the room page implies: the guarded message stream
// (one per signed stream name on the page) plus presence, which marks the
// membership connected and therefore changes unread bookkeeping on write.
function subscribeToRoom(ctx) {
  for (const streamName of ctx.page.streamNames) {
    const id = ctx.cable.subscribe(identifiers.roomMessages(streamName), (payload) => {
      metrics.broadcastsReceived.add(1);

      const match = FANOUT_RE.exec(String(payload));
      if (match) {
        const latency = Date.now() - parseInt(match[1], 10);
        // Guard against a stale marker from a replayed message showing up as an
        // absurd sample.
        if (latency >= 0 && latency < 120000) metrics.fanoutLatency.add(latency);
      }
    });
    ctx.subscriptions.push(id);
  }

  ctx.subscriptions.push(ctx.cable.subscribe(identifiers.presence(ctx.roomId), () => {}));
}

function leaveRoom(ctx) {
  for (const id of ctx.subscriptions) ctx.cable.unsubscribe(id);
  ctx.subscriptions = [];
}

function performAction(ctx) {
  switch (chooseAction()) {
    case 'readHistory': {
      const result = ctx.client.readHistory(ctx.roomId, ctx.cursor);
      if (result.ok && result.exhausted) {
        // Reached the top of the room; start over from the newest page, as a
        // user who scrolls back down and later scrolls up again would.
        ctx.cursor = null;
      } else if (result.ok && result.oldest && result.oldest.id !== null) {
        ctx.cursor = result.oldest;
      }
      break;
    }

    case 'switchRoom': {
      if (ctx.rooms.length < 2) break;
      const next = pick(ctx.rooms);
      if (next === ctx.roomId) break;

      leaveRoom(ctx);
      const page = ctx.client.openRoom(next);
      if (!page.ok) break;

      ctx.roomId = next;
      ctx.page = page;
      ctx.cursor = page.oldest;
      subscribeToRoom(ctx);
      break;
    }

    case 'postMessage': {
      if (!ctx.page.csrfToken) break;
      ctx.client.postMessage(ctx.roomId, ctx.page.csrfToken, pick(CHATTER));
      break;
    }

    case 'idle':
    default:
      break;
  }
}

function scheduleNextAction(ctx) {
  if (Date.now() >= ctx.deadline) {
    leaveRoom(ctx);
    ctx.cable.close();
    return;
  }

  setTimeout(() => {
    performAction(ctx);
    scheduleNextAction(ctx);
  }, randomBetween(THINK_MIN_MS, THINK_MAX_MS));
}

// Which room this user works in.
//
// With ROOM_SIZE set, the choice is made from the user's own sidebar intersected
// with the rooms of that size — never from the manifest alone, because a user
// who is not a member gets a 404 that would look like server load.
export function chooseRoom(rooms) {
  if (TARGET_ROOM_IDS !== null) {
    const matches = rooms.filter((id) => TARGET_ROOM_IDS.has(id));
    if (matches.length === 0) return null;
    return pick(matches);
  }

  // A configurable share of users pile into the 10k-member room, which is where
  // membership updates and broadcast fan-out actually hurt. The rest spread out.
  const anchorHot = Math.random() < HOT_ROOM_SHARE && rooms.indexOf(HOT_ROOM_ID) !== -1;
  return anchorHot ? HOT_ROOM_ID : pick(rooms);
}

export function runUserSession(data) {
  const cookie = data.sessions[(__VU - 1) % data.sessions.length];
  const client = new CampfireClient(BASE_URL, cookie);

  const rooms = client.sidebarRoomIds();
  if (rooms.length === 0) {
    metrics.errors.add(1, { stage: 'no_rooms' });
    sleep(1);
    return;
  }

  const roomId = chooseRoom(rooms);
  if (roomId === null) {
    // This user is in no room of the requested size. Counted rather than
    // silently skipped: if it happens often, the manifest and the session pool
    // disagree and the run is not testing what it claims to.
    metrics.errors.add(1, { stage: 'no_room_of_size' });
    sleep(1);
    return;
  }

  const page = client.openRoom(roomId);
  if (!page.ok) {
    sleep(1);
    return;
  }

  const ctx = {
    client,
    cable: new Cable(CABLE_URL, cookie, metrics),
    rooms,
    roomId,
    page,
    cursor: page.oldest,
    subscriptions: [],
    deadline: Date.now() + SESSION_SECONDS * 1000,
  };

  ctx.cable.connect(() => {
    subscribeToRoom(ctx);
    ctx.subscriptions.push(ctx.cable.subscribe(identifiers.unreadRooms(), () => {}));
    scheduleNextAction(ctx);
  });

  // Hard stop. Without this, a socket that opens but never receives the welcome
  // frame would leave the event loop non-empty and hang the iteration.
  setTimeout(() => {
    ctx.cable.close();
  }, SESSION_SECONDS * 1000 + 10000);
}
