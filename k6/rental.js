import { check, sleep } from 'k6';
import exec from 'k6/execution';
import { Rate } from 'k6/metrics';
import { json, request } from './api.js';

const tripsPerSecond = Number(__ENV.TRIPS_PER_SECOND || 10);
const durationSeconds = Number(__ENV.DURATION_SECONDS || 90);
const tripSeconds = 60;
const viewsPerTrip = 100;
const serverErrors = new Rate('unexpected_server_errors');

if (!Number.isInteger(tripsPerSecond) || tripsPerSecond < 1 ||
    !Number.isInteger(durationSeconds) || durationSeconds <= tripSeconds) {
  throw new Error('TRIPS_PER_SECOND must be positive and DURATION_SECONDS must exceed 60');
}

export const options = {
  scenarios: {
    trips: {
      executor: 'constant-arrival-rate',
      rate: tripsPerSecond,
      timeUnit: '1s',
      duration: `${durationSeconds}s`,
      gracefulStop: '70s',
      preAllocatedVUs: tripsPerSecond * (tripSeconds + 5),
    },
  },
  thresholds: {
    checks: ['rate==1'],
    dropped_iterations: ['count==0'],
    'unexpected_server_errors{phase:steady}': ['rate<0.001'],
    'http_reqs{phase:steady}': ['count>0'],
    'http_req_duration{route:offer,phase:steady}': ['p(99)<=800'],
    'http_req_duration{route:start,phase:steady}': ['p(99)<=800'],
    'http_req_duration{route:view,phase:steady}': ['p(99)<=200'],
    'http_req_duration{route:finish,phase:steady}': ['p(99)<=800'],
  },
  summaryTrendStats: ['avg', 'p(95)', 'p(99)', 'max'],
};

export function setup() {
  return { run: __ENV.RUN_ID || Date.now().toString(36) };
}

function call(route, method, path, user, body) {
  const elapsedSeconds = (Date.now() - exec.scenario.startTime) / 1000;
  const phase = elapsedSeconds >= tripSeconds && elapsedSeconds < durationSeconds ? 'steady' : 'ramp';
  const response = request(method, path, user, body, { route, phase, name: route });
  serverErrors.add(response.status >= 500 && response.status < 600, { phase });
  return response;
}

function waitUntil(at) {
  sleep(Math.max(0, (at - Date.now()) / 1000));
}

export default function ({ run }) {
  const id = `${run}-${exec.scenario.iterationInTest}`;
  const user = `load-${id}`;
  const offer = call('offer', 'POST', '/offers', user, { scooter_id: `scooter-${id}` });
  const offerID = offer.status === 200 && json(offer)?.offer_id;
  if (!check(offer, { 'offer created': () => !!offerID })) return;

  const created = call('start', 'POST', '/orders/create', user, { offer_id: offerID });
  const orderID = created.status === 201 && json(created)?.order_id;
  if (!check(created, { 'order started': () => !!orderID })) return;

  const started = Date.now();
  const orderPath = `/orders/${orderID}`;
  for (let i = 0; i < viewsPerTrip; i++) {
    waitUntil(started + i * tripSeconds * 1000 / viewsPerTrip);
    const viewed = call('view', 'GET', orderPath, user);
    check(viewed, { 'order view is active': (r) => r.status === 200 && json(r)?.status === 'ACTIVE' });
  }
  waitUntil(started + tripSeconds * 1000);
  const finished = call('finish', 'POST', `${orderPath}/finish`, user);
  check(finished, { 'order finished': (r) => r.status === 200 && json(r)?.status === 'FINISHED' });
}
