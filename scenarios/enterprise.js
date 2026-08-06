// Enterprise: what a large-company deployment costs on one box.
//
// The 200-person chat.js run answers "what does ONE huge room cost". This
// answers the opposite question: "what does a whole company cost when
// everyone is spread across realistic rooms".
//
// Model
//   - Base population: 10,000 users (the performance seed), of whom VUS are
//     simultaneously connected (e.g. 500 = ~5% of a 10k-person company online
//     and active at once; 2,000 = a Meta-scale floor during work hours).
//   - Room distribution: Pareto / power-law, seeded by
//       POWER_LAW=1 ROOM_COUNT=300 bin/seed-rooms.sh
//     which produces ~300 rooms with median 4-6, p95 ~150-250, max 1,000.
//     That matches real chat: most rooms are DMs (2) or small groups (5-15),
//     many are team channels (20-80), a few are org-wide (200-1,000), and one
//     10k announcement room exists but is rarely written to.
//   - Placement: every VU holds one WebSocket for SESSION_SECONDS, subscribes
//     to its room's message stream + presence + unreadRooms (exactly what a
//     browser does), and loops on a think-time timer. Load is not one hot
//     room's quadratic fan-out; it is many small fan-outs in parallel plus
//     the SQLite single-writer contention across them.
//   - Read-heavy: real chat is overwhelmingly reads. The action mix defaults
//     are readHistory and idle heavy, postMessage rare, which is tuned further
//     here via env (see below). A write still costs a membership-row UPDATE
//     and a turbo-stream broadcast, but only to the members/subscribers of
//     that room — 5-50 rows, not 10,000.
//   - Hot room de-emphasized: HOT_ROOM_SHARE defaults to 0.5 in config.js
//     (half of browsing VUs pile into the 10k room). Here it is 0.05, so the
//     10k room behaves like a company-wide announcement channel: present,
//     mostly lurked, rarely posted into.
//
// What to watch
//   - p95 of campfire_post_message, campfire_room_open, campfire_fanout_latency
//     per VU level (Readout buckets by VU count). Flat means keeping up;
//     rising while server CPU is <80% points at SQLite / broadcast, not CPU.
//   - server.csv WAL size: under enterprise spread the WAL should stay small
//     (tens of KB per write, not the 8.9 MB pinned by the hot-room test).
//   - dropped_iterations: zero in closed-loop runs; compare with arrival.js
//     open-model if you want queueing made explicit.
//
// Seeding (run once after any rebuild/reseed):
//   bin/seed-rooms.sh                          # stock: 10,50,100,500,1000
//   POWER_LAW=1 ROOM_COUNT=300 bin/seed-rooms.sh  # enterprise power-law
//   bin/mint-sessions.sh                       # refresh signed cookies
//
// Usage
//   HOT_ROOM_SHARE=0.05 bin/run.sh scenarios/enterprise.js                    # VUS=500 steady (enterprise spread)
//   VUS=1000 HOLD=5m HOT_ROOM_SHARE=0.05 bin/run.sh scenarios/enterprise.js  # bigger floor
//   USER_POOL=2000 VUS=2000 HOT_ROOM_SHARE=0.05 bin/run.sh scenarios/enterprise.js  # 2k online
//
// To find the knee across enterprise scale, ramp explicitly:
//   USER_POOL=2000 RAMP_STEPS=100,250,500,1000,2000 bin/run.sh scenarios/ramp.js
// or hold arrival rate fixed regardless of latency:
//   ARRIVAL_RATE=100 SUBSCRIBERS=500 bin/run.sh scenarios/arrival.js
//
// Tuning without editing this file (all via env):
//   HOT_ROOM_SHARE=0.05  W_POST_MESSAGE=1  W_READ_HISTORY=6  W_IDLE=6
//   THINK_MIN_MS / THINK_MAX_MS, SESSION_SECONDS, USER_POOL
//
import { VUS, RAMP_UP, HOLD, RAMP_DOWN, THRESHOLDS } from '../config.js';
import { loadSessionPool, runUserSession } from '../lib/session.js';

// Keep the threshold set the same as browsing/enterprise steady — ramp.js
// deliberately omits thresholds because it is meant to push past them.
export const options = {
  scenarios: {
    enterprise: {
      executor: 'ramping-vus',
      startVUs: 0,
      stages: [
        { duration: RAMP_UP, target: VUS },
        { duration: HOLD, target: VUS },
        { duration: RAMP_DOWN, target: 0 },
      ],
      gracefulRampDown: '30s',
      gracefulStop: '60s',
    },
  },
  thresholds: THRESHOLDS,
};

export function setup() {
  const pool = loadSessionPool();

  // Enterprise expects spread, not hot-room pile-up. config.js defaults
  // HOT_ROOM_SHARE to 0.5 (half of VUs in the 10k room), which is the
  // hot-room stress test. For enterprise the intended value is 0.05 so the
  // 10k room behaves like a rarely-written announcement channel. This file
  // does not override the config at import time — pass it explicitly:
  //   HOT_ROOM_SHARE=0.05 bin/run.sh scenarios/enterprise.js
  const effectiveShare = __ENV.HOT_ROOM_SHARE !== undefined ? __ENV.HOT_ROOM_SHARE : '0.5 (default; use 0.05 for enterprise)';
  console.log(
    `enterprise: VUS=${VUS} HOLD=${HOLD} SESSION_SECONDS=${__ENV.SESSION_SECONDS || 60} ` +
    `HOT_ROOM_SHARE=${effectiveShare} — ` +
    `seed power-law rooms first: POWER_LAW=1 ROOM_COUNT=300 bin/seed-rooms.sh`
  );
  if (__ENV.HOT_ROOM_SHARE === undefined) {
    console.warn('enterprise: HOT_ROOM_SHARE not set; run with HOT_ROOM_SHARE=0.05 to de-emphasize the 10k room');
  }

  return pool;
}

export default function (data) {
  runUserSession(data);
}
