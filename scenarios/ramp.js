// Stepped ramp: finds the knee.
//
// Holds each VU level long enough for latency to settle, then steps up. Plotting
// per-step p95 against the server CPU trace from bin/sample-server.sh shows
// where the app stops keeping up -- and, just as importantly, *what* ran out
// first.
//
// Thresholds are deliberately NOT applied here. A ramp is supposed to push past
// the breaking point; aborting on the first breach would hide exactly the data
// the run exists to collect. Use scenarios/browsing.js for pass/fail runs.
//
//   k6 run -e RAMP_STEPS=25,50,100,200 -e STEP_HOLD=2m scenarios/ramp.js
//   RAMP_STEPS=25,50,100,200 bin/run.sh scenarios/ramp.js

import { loadSessionPool, runUserSession } from '../lib/session.js';
import { USER_POOL } from '../config.js';

const STEPS = (__ENV.RAMP_STEPS || '25,50,100,200')
  .split(',')
  .map((s) => parseInt(s.trim(), 10))
  .filter((n) => Number.isFinite(n) && n > 0);

const STEP_HOLD = __ENV.STEP_HOLD || '90s';
const STEP_RAMP = __ENV.STEP_RAMP || '20s';

// Ramp to each level, then hold it. The hold is what produces a usable sample;
// the ramp segment is transition and should be read as such.
const stages = [];
for (const target of STEPS) {
  stages.push({ duration: STEP_RAMP, target });
  stages.push({ duration: STEP_HOLD, target });
}
stages.push({ duration: '20s', target: 0 });

export const options = {
  scenarios: {
    ramp: {
      executor: 'ramping-vus',
      startVUs: 0,
      stages,
      gracefulRampDown: '30s',
      gracefulStop: '60s',
    },
  },
};

export function setup() {
  const peak = Math.max(...STEPS);
  if (peak > USER_POOL) {
    // Not fatal, but it means VUs at the top step share user identities. Said
    // out loud so it is never mistaken for a clean result.
    console.warn(
      `Peak ${peak} VUs exceeds USER_POOL=${USER_POOL}; ` +
      `identities will be reused. Set -e USER_POOL=${peak} for one user per VU.`
    );
  }
  console.log(`Ramp steps: ${STEPS.join(' -> ')} VUs, ${STEP_HOLD} at each`);
  return loadSessionPool();
}

export default function (data) {
  runUserSession(data);
}
