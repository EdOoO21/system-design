import http from 'k6/http';
import { check, fail } from 'k6';
import exec from 'k6/execution';
import { apiURL, json, request } from './api.js';

export const options = {
  scenarios: {
    offers: { executor: 'constant-arrival-rate', rate: 10, timeUnit: '1s', duration: '10s', preAllocatedVUs: 15 },
  },
  thresholds: { checks: ['rate==1'], dropped_iterations: ['count==0'], 'http_req_duration{route:cold_offer}': ['p(99)<=800'] },
  summaryTrendStats: ['avg', 'p(95)', 'p(99)', 'max'],
};

function cacheCounters() {
  const metrics = http.get(`${apiURL}/metrics`, { timeout: '3s' });
  if (metrics.status !== 200) fail('could not read API metrics');
  const count = (kind) => Number(metrics.body.match(new RegExp(`rental_tariff_cache_total\\{kind="${kind}"\\} (\\d+)`))?.[1]);
  return { hit: count('hit'), miss: count('miss') };
}

export function setup() {
  const cache = cacheCounters();
  if (cache.hit !== 0 || cache.miss !== 0) fail('restart api before measuring a cold tariff cache');
  return { run: Date.now().toString(36) };
}

export default function ({ run }) {
  const id = `${run}-${exec.scenario.iterationInTest}`;
  const response = request('POST', '/offers', `cold-${id}`, { scooter_id: `cold-scooter-${id}` }, { route: 'cold_offer' });
  check(response, { 'offer issued during cold run': (r) => r.status === 200 && !!json(r)?.offer_id });
}

export function teardown() {
  const cache = cacheCounters();
  check(cache, { 'cold misses and later hits observed': (m) => m.miss > 0 && m.hit > 0 });
  console.log(`tariff cache: hits=${cache.hit}, misses=${cache.miss}`);
}
