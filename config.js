// Central configuration for the Campfire stress harness.
//
// Every value can be overridden with an environment variable at run time, so a
// scenario file never needs editing to change the shape of a run:
//
//   k6 run -e VUS=200 -e SESSION_SECONDS=120 scenarios/browsing.js
//
// The target defaults to the *performance* instance on fedora-1, which is a
// throwaway container with its own SQLite database. It is deliberately NOT the
// production Campfire — see README.md before pointing this anywhere else.

function int(name, fallback) {
  return parseInt(__ENV[name] || String(fallback), 10);
}

function float(name, fallback) {
  return parseFloat(__ENV[name] || String(fallback));
}

// --- Target -----------------------------------------------------------------

// The perf instance is routed by kamal-proxy on the Host header `100.100.110.47`.
// Changing this to the production hostname will write junk into real chat history.
export const BASE_URL = __ENV.CAMPFIRE_URL || 'http://100.100.110.47';
export const CABLE_URL = `${BASE_URL.replace(/^http/, 'ws')}/cable`;

// --- Identity ---------------------------------------------------------------

// The performance environment seeds users user1..user10000, all with this
// password, plus one Session row each.
//
// Load scenarios do NOT log in: sessions#create is rate limited to 10 requests
// per 3 minutes per IP, so a login-based setup fails past ten users. Signed
// cookies are minted out of band by bin/mint-sessions.sh and read from
// SESSIONS_FILE. Re-run that script whenever the instance is rebuilt or
// reseeded, or the tokens will no longer match.
export const USER_POOL = int('USER_POOL', 200);
export const USER_PASSWORD = __ENV.CAMPFIRE_PASSWORD || 'password';

// k6 resolves open() relative to the file that calls it, and that call lives in
// lib/session.js -- hence the leading '../' to reach the repository root. Set
// SESSIONS_FILE to an absolute path to avoid the indirection entirely.
export const SESSIONS_FILE = __ENV.SESSIONS_FILE || '../sessions.json';

// --- Load shape -------------------------------------------------------------

export const VUS = int('VUS', 50);
export const RAMP_UP = __ENV.RAMP_UP || '30s';
export const HOLD = __ENV.HOLD || '2m';
export const RAMP_DOWN = __ENV.RAMP_DOWN || '15s';

// --- Open-model load (scenarios/arrival.js) --------------------------------

// Requests per second held CONSTANT regardless of how the server responds.
//
// This exists because the VU-based scenarios are a closed loop: a VU performs an
// action, then sleeps its think time, so when the server slows each VU completes
// fewer actions and offered load quietly FALLS. That hides overload — a server
// that has stopped coping looks like one receiving less traffic. Holding arrival
// rate fixed is what makes queues visible.
//
// Watch k6's `dropped_iterations`: when it rises, the generator could not launch
// work at the requested rate, which is itself the overload signal.
export const ARRIVAL_RATE = int('ARRIVAL_RATE', 20);

// Idle clients holding Action Cable subscriptions while the arrival-rate load
// runs. Set to 0 to price the request path with no broadcast fan-out at all.
// Off by default: requests per second is the headline measure, and idle
// subscribers would add load that number does not account for.
export const SUBSCRIBERS = int('SUBSCRIBERS', 0);

// One k6 iteration models one whole user session: connect, subscribe, browse,
// post, disconnect. Keep this comfortably longer than a few think-times so each
// session performs a meaningful number of actions.
export const SESSION_SECONDS = int('SESSION_SECONDS', 60);

// --- Chat (scenarios/chat.js) ----------------------------------------------

// How many people are in the room, all connected at once.
//
// This is the lever that matters for a chat server: cost grows with the SQUARE
// of it, because every person's message is delivered to every other person.
export const PEOPLE = int('PEOPLE', 100);

// Seconds between one person's messages, jittered. Three a minute is a busy
// participant; most real people are quieter, and the quiet ones are precisely
// the expensive ones here because they still receive everything.
//
// A property of how chatty a room is, not a capacity dial — so it is settable
// here and from the CLI, but it is not one of the runner's levers and the
// dashboard does not offer it. PEOPLE is the one thing a chat run varies.
export const MESSAGE_INTERVAL_SECONDS = int('MESSAGE_INTERVAL_SECONDS', 20);

// --- Behaviour --------------------------------------------------------------

// The all-hands room: the one room every employee belongs to, and the
// pathological case. A message posted there triggers an `update_all` across a
// membership row per employee plus a fan-out to every subscriber, so its cost
// grows with the company rather than with the team.
//
// Its id comes from the seed rather than from a constant. bin/seed-company.sh
// records it in rooms.json, because the room is created fresh for each company
// and hardcoding an id is how a run ends up posting into whatever room happens
// to be first — which for a while was a 10,000-member room belonging to a
// company nobody asked for.
// Opened relative to THIS file, which is the repository root — not relative to
// lib/session.js, where the other manifest read happens. k6 resolves open()
// against the file that calls it, so the two need different paths to the same
// file.
const ROOMS_MANIFEST = (() => {
  try {
    return JSON.parse(open('./rooms.json'));
  } catch (error) {
    return {};
  }
})();

// Null when there is no manifest, and deliberately not 1. Room 1 was the
// 10,000-member room of the old fixed seed; under a seeded company it is
// whatever room happens to have been created first, and posting into it would
// be measuring a room nobody chose. chooseRoom() skips the all-hands path when
// this is null, so a missing manifest costs the emphasis rather than the run.
export const HOT_ROOM_ID = __ENV.HOT_ROOM_ID ? int('HOT_ROOM_ID', 0) : (ROOMS_MANIFEST.all_hands_room_id || null);

// How often a post lands in the all-hands room. An announcement channel is
// read by everyone and written to rarely; at anything like an even share it
// stops being an announcement channel and becomes the whole test.
export const HOT_ROOM_SHARE = float('HOT_ROOM_SHARE', 0.5);

// How many employees the seeded company has, so a scenario can refuse to run a
// load the company cannot supply people for.
export const SEEDED_EMPLOYEES = ROOMS_MANIFEST.employees || null;

// --- Room size -------------------------------------------------------------

// Target rooms of a specific membership size, to measure how cost scales with
// fan-out. Requires bin/seed-rooms.sh, which partitions the user pool so every
// VU belongs to exactly one room of each seeded size.
//
// Set this and HOT_ROOM_SHARE is ignored: they are two different ways of
// choosing a room, and honouring both would silently mix them.
//
// The stock seed offers only 4-member and 10,000-member rooms, so without this
// the fan-out curve has two points and a gap covering every realistic room.
export const ROOM_SIZE = __ENV.ROOM_SIZE ? int('ROOM_SIZE', 0) : null;

// Resolved relative to lib/session.js, where open() is called — same as
// SESSIONS_FILE.
export const ROOMS_FILE = __ENV.ROOMS_FILE || '../rooms.json';

// Relative weights for what a user does on each action tick. Real chat is
// overwhelmingly read-heavy; posting is rare but expensive.
export const ACTION_WEIGHTS = {
  readHistory: float('W_READ_HISTORY', 5),
  switchRoom: float('W_SWITCH_ROOM', 3),
  postMessage: float('W_POST_MESSAGE', 1),
  idle: float('W_IDLE', 4),
};

// Think time between actions, milliseconds.
export const THINK_MIN_MS = int('THINK_MIN_MS', 1500);
export const THINK_MAX_MS = int('THINK_MAX_MS', 6000);

// --- Thresholds -------------------------------------------------------------

// These encode "the app is still healthy". A run that breaches them has found
// the knee, which is the point of the exercise -- they are not arbitrary SLOs.
export const THRESHOLDS = {
  'http_req_failed': ['rate<0.01'],
  'campfire_room_open': ['p(95)<1500'],
  'campfire_history': ['p(95)<1000'],
  'campfire_post_message': ['p(95)<2000'],
  'campfire_cable_connect': ['p(95)<2000'],
  'campfire_cable_subscribe': ['p(95)<2000'],
  'campfire_errors': ['count<50'],
};
