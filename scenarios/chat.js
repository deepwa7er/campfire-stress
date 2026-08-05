// Chat: N people in a room, listening, occasionally talking.
//
// This is the workload Campfire actually has. Requests-per-second measures the
// smaller half of it: opening a room is one HTTP request, but the room then
// stays open on a WebSocket for hours, and every message posted into it is
// delivered to everyone present. Past runs showed deliveries outnumbering HTTP
// requests 7 to 1 at 800 users — and that ratio grows with the room, because
// one message costs one request and N deliveries.
//
// So the load here is shaped by people, not by request rate:
//
//   deliveries/second  ≈  (people ÷ seconds between messages) × people
//
// which is quadratic in the number of people. That is the number worth knowing
// about a chat server, and it is what this scenario measures.
//
// Shape is fixed, matching the other scenario: 20 seconds building up, then 30
// seconds holding, so runs are comparable.
//
//   k6 run -e PEOPLE=100 scenarios/chat.js

import { sleep } from 'k6';
import {
  BASE_URL, CABLE_URL, PEOPLE, MESSAGE_INTERVAL_SECONDS, HOT_ROOM_ID,
} from '../config.js';
import { CampfireClient } from '../lib/campfire.js';
import { Cable, identifiers } from '../lib/cable.js';
import { loadSessionPool } from '../lib/session.js';
import { metrics } from '../lib/metrics.js';

const RAMP_SECONDS = 20;
const HOLD_SECONDS = 30;
const SESSION_SECONDS = RAMP_SECONDS + HOLD_SECONDS;

const FANOUT_RE = /k6ts:(\d+)/;

const CHATTER = [
  'Looks good to me.',
  'Any idea what caused that?',
  'Shipping it now.',
  'Taking a look.',
  'Confirmed on my end.',
  'That worked, thanks.',
];

export const options = {
  scenarios: {
    people: {
      executor: 'ramping-vus',
      exec: 'chatter',
      startVUs: 0,
      stages: [
        { duration: `${RAMP_SECONDS}s`, target: PEOPLE },
        { duration: `${HOLD_SECONDS}s`, target: PEOPLE },
      ],
      // Long enough for a person who joined late to still be holding their
      // connection when the test ends, rather than being cut off mid-session.
      gracefulRampDown: '15s',
      gracefulStop: '15s',
    },
  },
};

function pick(list) {
  return list[Math.floor(Math.random() * list.length)];
}

export function setup() {
  const pool = loadSessionPool();
  console.log(
    `${PEOPLE} people in room ${HOT_ROOM_ID}, each posting about every ` +
    `${MESSAGE_INTERVAL_SECONDS}s. Every message is delivered to everyone present.`
  );
  return pool;
}

// One person: joins the room, listens for the whole test, and speaks now and
// then. Listening is the point — it is what makes each message expensive.
export function chatter(data) {
  const cookie = data.sessions[(__VU - 1) % data.sessions.length];
  const client = new CampfireClient(BASE_URL, cookie);

  // Everyone shares one room, so fan-out is exactly the number of people
  // present. Spreading them over rooms would measure something real but make
  // "how many people can be in a chat" unanswerable.
  const page = client.openRoom(HOT_ROOM_ID);
  if (!page.ok) {
    metrics.errors.add(1, { stage: 'room_open' });
    sleep(1);
    return;
  }

  const cable = new Cable(CABLE_URL, cookie, metrics);
  const deadline = Date.now() + SESSION_SECONDS * 1000;

  cable.connect(() => {
    for (const streamName of page.streamNames) {
      cable.subscribe(identifiers.roomMessages(streamName), (payload) => {
        metrics.broadcastsReceived.add(1);

        // Every message carries the moment it was sent, so a listener can price
        // the whole path: post accepted, fanned out, rendered, delivered here.
        const match = FANOUT_RE.exec(String(payload));
        if (match) {
          const latency = Date.now() - parseInt(match[1], 10);
          if (latency >= 0 && latency < 120000) metrics.fanoutLatency.add(latency);
        }
      });
    }

    // Presence marks the membership connected, which is what makes the server
    // treat this person as someone to deliver to.
    cable.subscribe(identifiers.presence(HOT_ROOM_ID), () => {});

    speakOccasionally(client, cable, page, deadline);
  });

  // Hard stop, in case the socket opens but never receives its welcome frame.
  setTimeout(() => cable.close(), SESSION_SECONDS * 1000 + 5000);
}

// Posts on a jittered interval. Jitter matters: without it every simulated
// person would speak on the same tick, producing a thundering herd that no real
// room resembles.
function speakOccasionally(client, cable, page, deadline) {
  const base = MESSAGE_INTERVAL_SECONDS * 1000;
  const wait = base * (0.5 + Math.random());

  setTimeout(() => {
    if (Date.now() >= deadline) {
      cable.close();
      return;
    }

    if (page.csrfToken) {
      client.postMessage(HOT_ROOM_ID, page.csrfToken, pick(CHATTER));
    }
    speakOccasionally(client, cable, page, deadline);
  }, wait);
}
