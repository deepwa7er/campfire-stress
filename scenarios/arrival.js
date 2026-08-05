// The load test: send a fixed number of requests per second and see how many
// the server actually completes.
//
// Shape is deliberately fixed — 20 seconds ramping up to the target rate, then
// 30 seconds holding it — so every run is directly comparable to every other.
// The only thing you choose is the rate.
//
// This is an OPEN model, which is the whole point. The VU-based scenarios are a
// closed loop: a simulated person waits for their page before asking for the
// next, so when the server slows down the test slows down with it and the
// request rate falls. That makes an overloaded server look like one merely
// receiving less traffic. Here the rate is held regardless, so a server that
// cannot keep up shows up as a gap between what was sent and what was finished.
//
//   k6 run -e ARRIVAL_RATE=300 scenarios/arrival.js

import { ARRIVAL_RATE, SUBSCRIBERS, BASE_URL, ACTION_WEIGHTS } from '../config.js';
import { CampfireClient } from '../lib/campfire.js';
import { loadSessionPool, runUserSession, chooseRoom } from '../lib/session.js';
import { metrics } from '../lib/metrics.js';

const RAMP_SECONDS = 20;
const HOLD_SECONDS = 30;

// k6 needs a free VU to launch each iteration. Too few and it reports dropped
// iterations that are the generator's fault rather than the server's, which
// would be a misleading result — so the ceiling is generous. It only allocates
// what it actually needs.
const PREALLOCATED = Math.max(ARRIVAL_RATE * 2, 50);
const MAX_VUS = Math.min(Math.max(ARRIVAL_RATE * 20, 200), 20000);

const CHATTER = [
  'Looks good to me.',
  'Any idea what caused that?',
  'Shipping it now.',
  'Taking a look.',
];

const scenarios = {
  requests: {
    executor: 'ramping-arrival-rate',
    exec: 'request',
    startRate: 0,
    timeUnit: '1s',
    preAllocatedVUs: PREALLOCATED,
    maxVUs: MAX_VUS,
    stages: [
      { duration: `${RAMP_SECONDS}s`, target: ARRIVAL_RATE },
      { duration: `${HOLD_SECONDS}s`, target: ARRIVAL_RATE },
    ],
    gracefulStop: '30s',
  },
};

// Idle clients holding Action Cable subscriptions, so writes are measured
// against real broadcast fan-out. Off by default: the headline measure is
// requests per second, and a subscriber population nobody asked for would be
// load the number does not account for.
if (SUBSCRIBERS > 0) {
  scenarios.subscribers = {
    executor: 'constant-vus',
    exec: 'subscriber',
    vus: SUBSCRIBERS,
    duration: `${RAMP_SECONDS + HOLD_SECONDS}s`,
    gracefulStop: '30s',
  };
}

export const options = {
  scenarios,
  // No thresholds: this run is meant to be pushed past the point where it would
  // breach them, and aborting early would discard the data it exists to collect.
};

function pick(list) {
  return list[Math.floor(Math.random() * list.length)];
}

function chooseAction() {
  // Idle is meaningless in an open model — there is no think time to spend, and
  // an iteration that does nothing would understate the offered rate.
  const entries = Object.entries(ACTION_WEIGHTS).filter(([name]) => name !== 'idle');
  const total = entries.reduce((sum, [, w]) => sum + w, 0);
  let roll = Math.random() * total;
  for (const [name, weight] of entries) {
    roll -= weight;
    if (roll <= 0) return name;
  }
  return entries[entries.length - 1][0];
}

export function setup() {
  const pool = loadSessionPool();
  console.log(
    `Ramping to ${ARRIVAL_RATE} requests/sec over ${RAMP_SECONDS}s, ` +
    `then holding for ${HOLD_SECONDS}s. Watch dropped_iterations.`
  );
  return pool;
}

export function subscriber(data) {
  runUserSession(data);
}

// One user action. No think time — the point is to offer work at a controlled
// rate rather than to imitate a person's pacing.
export function request(data) {
  const cookie = data.sessions[(__VU - 1) % data.sessions.length];
  const client = new CampfireClient(BASE_URL, cookie);

  const rooms = client.sidebarRoomIds();
  if (rooms.length === 0) {
    metrics.errors.add(1, { stage: 'no_rooms' });
    return;
  }

  const roomId = chooseRoom(rooms);
  if (roomId === null) {
    metrics.errors.add(1, { stage: 'no_room_of_size' });
    return;
  }

  switch (chooseAction()) {
    case 'readHistory':
      client.readHistory(roomId, null);
      break;

    case 'postMessage': {
      // A post needs a CSRF token, which only comes from a rendered page. That
      // makes a write two requests, which is what a real client costs on a cold
      // tab as well.
      const page = client.openRoom(roomId);
      if (page.ok && page.csrfToken) {
        client.postMessage(roomId, page.csrfToken, pick(CHATTER));
      }
      break;
    }

    case 'switchRoom':
    default:
      client.openRoom(roomId);
      break;
  }
}
