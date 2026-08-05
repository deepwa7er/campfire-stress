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
// PEOPLE is the only lever. Request rate is deliberately not one: it does not
// pin down the load. Five posts a second from a hundred people is five hundred
// deliveries a second; the same five posts from ten people is fifty. Choosing
// people fixes both numbers, choosing requests fixes neither. The fixed-rate
// scenario is scenarios/arrival.js, which is a different question.
//
//   k6 run -e PEOPLE=100 scenarios/chat.js

import {
  BASE_URL, CABLE_URL, PEOPLE, MESSAGE_INTERVAL_SECONDS, HOT_ROOM_ID,
} from '../config.js';
import { CampfireClient } from '../lib/campfire.js';
import { Cable, identifiers } from '../lib/cable.js';
import { loadSessionPool } from '../lib/session.js';
import { metrics } from '../lib/metrics.js';

// The run is flat: there is no ramp, because a ramp answers "when does it
// break", and this scenario answers "what does a room of this size cost". Every
// person is present for the whole measured window, so one run describes one room
// size rather than a smear across many.
//
// Joining is still not free, and it is not load — it is the cost of getting N
// browsers into a room. A room page is ~400KB, so a hundred people arriving move
// ~40MB in a few seconds, which dwarfs the handful of posts per second that
// follow. Left inside the measured window it would be most of what the window
// contained, so the window opens once everyone is in.
const JOIN_SECONDS = 10;

// The measured window: everyone present, room chatting at a flat rate.
const CHAT_SECONDS = 50;

const TOTAL_SECONDS = JOIN_SECONDS + CHAT_SECONDS;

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
      // One iteration is one person for the whole run. per-vu-iterations rather
      // than constant-vus because constant-vus restarts an iteration the moment
      // it ends — a second room open, mid-run, for someone who is already in the
      // room. Capping each VU at one iteration makes "a VU" and "a person" the
      // same thing.
      executor: 'per-vu-iterations',
      exec: 'chatter',
      vus: PEOPLE,
      iterations: 1,

      // A backstop against a socket that never closes, not the thing that ends
      // the run: every person leaves on the shared deadline below, so the
      // scenario ends when the last iteration returns.
      maxDuration: `${TOTAL_SECONDS + 30}s`,
      gracefulStop: '5s',
    },
  },
};

function pick(list) {
  return list[Math.floor(Math.random() * list.length)];
}

export function setup() {
  const pool = loadSessionPool();

  // One clock, shared by everyone.
  //
  // Deadlines used to be relative to each VU's own start, which meant a person
  // who joined late intended to stay past the end of the test. None of them
  // could finish inside gracefulStop, so k6 waited it out in full while those
  // VUs kept posting and kept being measured — a 50-second test reported its
  // per-second rates over a 65-second window. An absolute deadline makes the
  // measured window exactly the window that was asked for.
  const startedAt = Date.now();

  console.log(
    `${PEOPLE} people in room ${HOT_ROOM_ID}: ${JOIN_SECONDS}s to join, then ` +
    `${CHAT_SECONDS}s of chat at a flat rate, each posting about every ` +
    `${MESSAGE_INTERVAL_SECONDS}s. Every message is delivered to everyone present.`
  );

  return {
    sessions: pool.sessions,
    chatStartsAt: startedAt + JOIN_SECONDS * 1000,
    endsAt: startedAt + TOTAL_SECONDS * 1000,
  };
}

// One person: joins the room, listens for the whole run, and speaks now and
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
    return;
  }

  const cable = new Cable(CABLE_URL, cookie, metrics);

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

    // Someone still arriving after the window opened means JOIN_SECONDS was too
    // short for this many people. The window then holds fewer people than PEOPLE
    // claims, which understates fan-out — so it is recorded rather than
    // absorbed, and a run that measured a smaller room than it advertised says
    // so instead of looking like a fast one.
    if (Date.now() > data.chatStartsAt) {
      metrics.errors.add(1, { stage: 'join_overrun' });
    }

    speakUntilTheEnd(client, cable, page, data);
  });

  // Ends the iteration with the run even if the socket never receives its
  // welcome frame and the posting loop above therefore never starts. k6 ends an
  // iteration when the event loop drains, so this timer — not the executor — is
  // what makes everyone leave at the same moment.
  setTimeout(() => cable.close(), Math.max(0, data.endsAt - Date.now()));
}

// Posts on a jittered interval for the length of the measured window.
//
// Jitter matters: without it every simulated person would speak on the same
// tick, producing a thundering herd that no real room resembles.
function speakUntilTheEnd(client, cable, page, data) {
  const base = MESSAGE_INTERVAL_SECONDS * 1000;

  const schedule = (delay) => {
    const remaining = data.endsAt - Date.now();
    if (remaining <= 0) {
      cable.close();
      return;
    }

    // Clamped to the deadline. Sleeping a full interval past the end would hold
    // the socket open — and the iteration with it — for up to one interval after
    // the run was supposed to be over.
    setTimeout(() => {
      if (Date.now() >= data.endsAt) {
        cable.close();
        return;
      }

      if (page.csrfToken) {
        client.postMessage(HOT_ROOM_ID, page.csrfToken, pick(CHATTER));
      }
      schedule(base * (0.5 + Math.random()));
    }, Math.min(delay, remaining));
  };

  // Wait out whatever is left of the join window, then spread the first messages
  // across one interval. Without that spread everyone would post at the instant
  // the window opened — a burst that is an artefact of the harness starting
  // rather than anything a room does.
  schedule(Math.max(0, data.chatStartsAt - Date.now()) + Math.random() * base);
}
