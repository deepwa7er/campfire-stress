// Single-user sanity check. Run this before any load test: it proves the whole
// chain works -- login, membership-aware room discovery, room render, history
// pagination, Action Cable subscription, message post, and fan-out delivery
// back to a subscribed client.
//
// A green smoke run means a red load run is the server's doing, not the
// harness's.
//
//   k6 run scenarios/smoke.js

import { check } from 'k6';
import { BASE_URL, CABLE_URL, USER_PASSWORD, HOT_ROOM_ID } from '../config.js';
import { CampfireClient, login } from '../lib/campfire.js';
import { loadSessionPool } from '../lib/session.js';
import { Cable, identifiers } from '../lib/cable.js';
import { metrics } from '../lib/metrics.js';

export const options = {
  vus: 1,
  iterations: 1,
  // Thresholds are deliberately absent: this checks correctness, not speed.
};

const FANOUT_RE = /k6ts:(\d+)/;

export function setup() {
  // Validates the minted cookies and fails loudly if sessions.json is stale.
  const pool = loadSessionPool();

  // Exercise the genuine login path once as well. It is rate limited to 10 per
  // 3 minutes per IP, so a 429 here means "recently used", not "broken" --
  // reported as a skip rather than silently passing or noisily failing.
  const attempt = login(BASE_URL, 'user2@example.com', USER_PASSWORD);
  if (attempt.ok) {
    console.log('login: ok');
  } else if (attempt.status === 429) {
    console.log('login: skipped, rate limited (10 per 3 minutes per IP)');
  } else {
    console.warn(`login: FAILED status=${attempt.status} (${attempt.reason})`);
  }

  return { cookie: pool.sessions[0], loginOk: attempt.ok || attempt.status === 429 };
}

export default function (data) {
  check(data, { 'login path healthy or rate limited': (d) => d.loginOk });

  const client = new CampfireClient(BASE_URL, data.cookie);

  const rooms = client.sidebarRoomIds();
  check(rooms, { 'sidebar returns rooms': (r) => r.length > 0 });
  console.log(`sidebar: ${rooms.length} rooms visible`);

  const roomId = rooms.indexOf(HOT_ROOM_ID) !== -1 ? HOT_ROOM_ID : rooms[0];
  const page = client.openRoom(roomId);
  check(page, {
    'room opens': (p) => p.ok,
    'room page exposes csrf token': (p) => !!p.csrfToken,
    'room page exposes a signed stream name': (p) => p.streamNames.length > 0,
    'room page contains messages': (p) => p.oldest.id !== null,
  });
  console.log(
    `room ${roomId}: streams=${page.streamNames.length} ` +
    `messages_on_page=${page.oldest.count} cursor=${page.oldest.id}`
  );

  const older = client.readHistory(roomId, page.oldest);
  check(older, {
    'history page loads': (h) => h.ok,
    // Verified on timestamps, not ids: `before` pages by created_at.
    'history walks backwards in time': (h) =>
      h.exhausted ||
      (h.oldest.timestamp !== null && h.oldest.timestamp < page.oldest.timestamp),
  });
  console.log(
    `history before ${page.oldest.id}: exhausted=${older.exhausted} ` +
    `cursor=${older.oldest && older.oldest.id} count=${older.oldest && older.oldest.count}`
  );

  let received = 0;
  let fanoutMs = null;
  const cable = new Cable(CABLE_URL, data.cookie, metrics);

  cable.connect(() => {
    for (const streamName of page.streamNames) {
      cable.subscribe(identifiers.roomMessages(streamName), (payload) => {
        received += 1;
        const match = FANOUT_RE.exec(String(payload));
        if (match) fanoutMs = Date.now() - parseInt(match[1], 10);
      });
    }

    // Post only after the subscription is live, so the broadcast has somewhere
    // to land and the fan-out measurement is real.
    setTimeout(() => {
      const posted = client.postMessage(roomId, page.csrfToken, 'smoke test');
      check(posted, { 'message posts': (p) => p === true });
    }, 1000);

    setTimeout(() => {
      check(received, { 'broadcast delivered back to subscriber': (r) => r > 0 });
      console.log(`broadcasts received: ${received}, fan-out latency: ${fanoutMs}ms`);
      cable.close();
    }, 5000);
  });

  setTimeout(() => cable.close(), 15000);
}
