// Mixed realistic browsing at a steady VU count.
//
// Use this to characterise behaviour at a level you already care about ("does
// 100 concurrent users hold up?"). To find where the app breaks in the first
// place, use scenarios/ramp.js instead.
//
//   k6 run -e VUS=100 -e HOLD=3m scenarios/browsing.js
//   bin/run.sh                                   # with server-side sampling

import { VUS, RAMP_UP, HOLD, RAMP_DOWN, THRESHOLDS } from '../config.js';
import { loadSessionPool, runUserSession } from '../lib/session.js';

export const options = {
  scenarios: {
    browsing: {
      executor: 'ramping-vus',
      startVUs: 0,
      stages: [
        { duration: RAMP_UP, target: VUS },
        { duration: HOLD, target: VUS },
        { duration: RAMP_DOWN, target: 0 },
      ],
      gracefulRampDown: '30s',
      // Sessions are long-lived by design; do not cut them off mid-iteration.
      gracefulStop: '60s',
    },
  },
  thresholds: THRESHOLDS,
};

export function setup() {
  return loadSessionPool();
}

export default function (data) {
  runUserSession(data);
}
