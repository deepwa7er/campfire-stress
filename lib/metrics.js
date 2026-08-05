// Custom metrics shared by the client and the cable layer.
//
// Everything is defined in one place so scenarios and thresholds refer to the
// same metric names, and so a metric is never registered twice (k6 errors on a
// duplicate registration).

import { Trend, Counter, Rate } from 'k6/metrics';

export const metrics = {
  // --- HTTP action latencies (one Trend per user-visible action) ------------
  login: new Trend('campfire_login', true),
  sidebar: new Trend('campfire_sidebar', true),
  roomOpen: new Trend('campfire_room_open', true),
  history: new Trend('campfire_history', true),
  postMessage: new Trend('campfire_post_message', true),

  // --- Action Cable ---------------------------------------------------------
  cableConnect: new Trend('campfire_cable_connect', true),
  cableSubscribe: new Trend('campfire_cable_subscribe', true),

  // Broadcasts actually delivered to a subscribed client. Compared against
  // messages posted, this is the fan-out amplification factor.
  broadcastsReceived: new Counter('campfire_broadcasts_received'),

  // End-to-end delivery latency: wall time from the poster issuing the POST to
  // a *different* VU receiving the resulting turbo-stream frame. Valid because
  // every VU runs in one k6 process on one machine, so the clock is shared.
  fanoutLatency: new Trend('campfire_fanout_latency', true),

  // --- Health ---------------------------------------------------------------
  errors: new Counter('campfire_errors'),

  // Whether history pagination actually walked backwards. If this drops, reads
  // are hitting the same cached last page and the read load is not honest.
  historyPaged: new Rate('campfire_history_paged'),
};
