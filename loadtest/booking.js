// k6 load test for the booking flow (Epic 2, T4). Run it with loadtest/run.sh,
// which builds a fresh environment first; see docs/experiments/02-booking.md.
//
// Scenarios (SCENARIO=…):
//   one-seat  1,000 buyers reserve the same seat at the same instant
//   uniform   50k buyers arrive as a spike, picking any free seat
//   skewed    the same spike, but 70% of buyers go for the hot seats first
//   ramp      skewed, with arrivals ramping up over 3 minutes
//
// Buyers arrive at a fixed rate whatever the system does (an open model), so
// a slow system builds a queue instead of quietly receiving less traffic.

import http from 'k6/http';
import { check, sleep } from 'k6';
import encoding from 'k6/encoding';
import exec from 'k6/execution';
import { Counter, Rate } from 'k6/metrics';

const num = (name, fallback) => (__ENV[name] ? Number(__ENV[name]) : fallback);

const BASE_URL = __ENV.BASE_URL || 'http://localhost:18080';
const SCENARIO = __ENV.SCENARIO || 'skewed';
const EVENT_ID = 1;
// Load (T4, step 3): 25 buyers per seat for 2,000 seats, peaking at 200/s.
const BUYERS = num('BUYERS', 50000);
const PEAK_RATE = num('PEAK_RATE', 200);
const MAX_VUS = num('MAX_VUS', 3000);
const CONTENDERS = num('CONTENDERS', 1000);
// Buyer behaviour (T4, step 2).
const HOT_SHARE = num('HOT_SHARE', 0.7);
const TRIES = num('TRIES', 3);
const ABANDON = num('ABANDON', 0.2);
const PAY_MIN_S = num('PAY_MIN_S', 3);
const PAY_MAX_S = num('PAY_MAX_S', 15);

// What happened to buyers. k6 prints each in its end-of-run summary.
const gotHold = new Counter('buyers_got_hold');
const reserveConflicts = new Counter('reserve_conflicts');
const soldOut = new Counter('buyers_saw_sold_out');
const gaveUp = new Counter('buyers_gave_up');
const abandoned = new Counter('buyers_abandoned');
const confirmed = new Counter('buyers_confirmed');
const missedDeadline = new Counter('confirm_missed_deadline');
const confirmTaken = new Counter('confirm_seat_taken');
const confirmUnknown = new Counter('confirm_unknown');
const unexpected = new Counter('unexpected_responses');
const cacheHit = new Rate('availability_cache_hits');

const JSON_HEADERS = { 'Content-Type': 'application/json' };

// 404 (expired order) and 409 (seat held or sold) are normal answers in an
// on-sale, not failures; only other statuses count in http_req_failed.
http.setResponseCallback(http.expectedStatuses(200, 201, 404, 409));

// arrivals is a spike or a ramp up to PEAK_RATE, then held at the peak until
// about BUYERS buyers have arrived.
function arrivals(rampSeconds) {
  const rampBuyers = (PEAK_RATE * rampSeconds) / 2;
  const holdSeconds = Math.max(0, Math.ceil((BUYERS - rampBuyers) / PEAK_RATE));
  return {
    executor: 'ramping-arrival-rate',
    exec: 'buyer',
    startRate: 0,
    timeUnit: '1s',
    // Every worker is created before the first buyer arrives: creating them
    // mid-spike is slow, and buyers arriving meanwhile get dropped.
    preAllocatedVUs: num('PRE_VUS', 1500),
    maxVUs: MAX_VUS,
    stages: [
      { duration: `${rampSeconds}s`, target: PEAK_RATE },
      { duration: `${holdSeconds}s`, target: PEAK_RATE },
    ],
  };
}

const scenarios = {
  'one-seat': {
    // Every contender starts at the same moment: the start gate, at HTTP scale.
    executor: 'per-vu-iterations',
    exec: 'contender',
    vus: CONTENDERS,
    iterations: 1,
    maxDuration: '2m',
  },
  uniform: arrivals(5),
  skewed: arrivals(5),
  ramp: arrivals(180),
};
if (!scenarios[SCENARIO]) {
  throw new Error(`unknown SCENARIO ${SCENARIO}: use one of ${Object.keys(scenarios).join(', ')}`);
}

const thresholds = {
  // Statuses other than 200/201/404/409: errors, 5xx, timeouts.
  http_req_failed: ['rate<0.01'],
  // k6 couldn't start buyers on time: the laptop, not the system, was the limit.
  dropped_iterations: ['count==0'],
};
// One always-true threshold per endpoint: it only makes k6 report each
// endpoint's latency separately, and never fails a run.
for (const name of ['availability', 'reserve', 'confirm']) {
  thresholds[`http_req_duration{name:${name}}`] = ['max>=0'];
}
if (SCENARIO === 'one-seat') {
  // Exactly one contender may get the seat.
  thresholds.buyers_confirmed = ['count==1'];
}

export const options = {
  scenarios: { [SCENARIO]: scenarios[SCENARIO] },
  thresholds,
  summaryTrendStats: ['avg', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

// setup runs once before the load. It loads the layout once (a CDN would serve
// it to everyone), and splits seats into hot (the top price tier) and the rest.
export function setup() {
  const layout = http.get(`${BASE_URL}/events/${EVENT_ID}/layout`, { tags: { name: 'layout' } });
  check(layout, { 'layout loaded': (r) => r.status === 200 });
  const seatCount = layout.json('seats').length;

  // The first availability read also builds Redis seat state from Postgres,
  // so the rebuild happens here rather than inside the spike.
  const a = http.get(`${BASE_URL}/events/${EVENT_ID}/availability`, { tags: { name: 'availability' } }).json();
  const seatPrice = new Uint8Array(encoding.b64decode(a.seat_price, 'std'));
  const topTier = a.prices.indexOf(Math.max(...a.prices));

  const hot = [];
  const cold = [];
  for (let idx = 0; idx < seatCount; idx++) {
    (seatPrice[idx] === topTier ? hot : cold).push(idx);
  }
  return { hot, cold, all: hot.concat(cold) };
}

// buyer is one fan: look at the map, pick a free seat, reserve it, pay, and
// confirm, or give up after TRIES conflicts.
export function buyer(seats) {
  const user = `buyer-${exec.scenario.iterationInTest}`;
  for (let attempt = 1; attempt <= TRIES; attempt++) {
    const seat = pickSeat(seats, unavailableSeats());
    if (seat === null) {
      soldOut.add(1);
      return;
    }
    const res = reserve(user, seat);
    if (res.status === 201) {
      gotHold.add(1);
      payThenConfirm(user, res.json());
      return;
    }
    if (res.status !== 409) {
      unexpected.add(1, { step: 'reserve', status: String(res.status) });
      return;
    }
    // Someone got there first (the map is up to 1 s stale): look again.
    reserveConflicts.add(1);
    sleep(1);
  }
  gaveUp.add(1);
}

// contender is a one-seat buyer: reserve the first hot seat, confirm at once.
export function contender(seats) {
  const user = `contender-${exec.vu.idInTest}`;
  const res = reserve(user, seats.hot[0]);
  if (res.status === 201) {
    gotHold.add(1);
    confirm(user, res.json());
  } else if (res.status === 409) {
    reserveConflicts.add(1);
  } else {
    unexpected.add(1, { step: 'reserve', status: String(res.status) });
  }
}

// unavailableSeats reads the seat map and returns its bitmap: 1 bit per seat,
// set when the seat is sold or held (ADR 12).
function unavailableSeats() {
  const res = http.get(`${BASE_URL}/events/${EVENT_ID}/availability`, { tags: { name: 'availability' } });
  cacheHit.add(res.headers['X-Cache-Status'] === 'HIT');
  return new Uint8Array(encoding.b64decode(res.json('unavailable'), 'std'));
}

// isFree checks a seat's bit: its byte, then its bit in that byte, MSB-first.
function isFree(bits, idx) {
  return (bits[idx >> 3] & (0x80 >> (idx & 7))) === 0;
}

// pickSeat picks a random free seat, preferring hot seats for HOT_SHARE of
// skewed buyers. It returns null when the map shows nothing free.
function pickSeat(seats, bits) {
  if (SCENARIO === 'uniform') {
    return randomFree(seats.all, bits);
  }
  const wantsHot = Math.random() < HOT_SHARE;
  const [first, second] = wantsHot ? [seats.hot, seats.cold] : [seats.cold, seats.hot];
  const seat = randomFree(first, bits);
  return seat !== null ? seat : randomFree(second, bits);
}

function randomFree(pool, bits) {
  // A few random tries are enough while seats are plentiful…
  for (let i = 0; i < 20; i++) {
    const idx = pool[Math.floor(Math.random() * pool.length)];
    if (isFree(bits, idx)) return idx;
  }
  // …and near sell-out, scan for whatever is left.
  const free = pool.filter((idx) => isFree(bits, idx));
  return free.length ? free[Math.floor(Math.random() * free.length)] : null;
}

function reserve(user, seat) {
  return http.post(`${BASE_URL}/orders`, JSON.stringify({ event_id: EVENT_ID, seat }), {
    headers: { ...JSON_HEADERS, 'X-User-ID': user },
    tags: { name: 'reserve' },
  });
}

// payThenConfirm abandons the order for ABANDON of buyers; the rest take a
// while to pay, then confirm.
function payThenConfirm(user, order) {
  if (Math.random() < ABANDON) {
    abandoned.add(1);
    return;
  }
  sleep(PAY_MIN_S + Math.random() * (PAY_MAX_S - PAY_MIN_S));
  confirm(user, order);
}

// confirm records every outcome loadverify needs as one JSON line on the
// console (run.sh sends the console to the outcomes file).
function confirm(user, order) {
  const res = http.post(
    `${BASE_URL}/orders/${order.id}/confirm`,
    JSON.stringify({ event_id: EVENT_ID, seat: order.seat }),
    { headers: { ...JSON_HEADERS, 'X-User-ID': user }, tags: { name: 'confirm' } },
  );
  const line = { seat: order.seat, user, order: order.id };
  if (res.status === 200) {
    confirmed.add(1);
    console.log(JSON.stringify({ kind: 'confirmed', ...line }));
  } else if (res.status === 404) {
    // Paid too slowly: the deadline passed.
    missedDeadline.add(1);
  } else if (res.status === 409) {
    confirmTaken.add(1);
  } else {
    // No answer, or an error: the booking may or may not exist.
    confirmUnknown.add(1);
    console.log(JSON.stringify({ kind: 'unknown', ...line }));
  }
}
