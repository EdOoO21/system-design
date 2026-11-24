import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { apiURL, json, request } from './api.js';

const stubsURL = __ENV.STUBS_URL || 'http://localhost:8081';
const workerURL = __ENV.WORKER_URL || 'http://localhost:9090';

export const options = {
  scenarios: { faults: { executor: 'shared-iterations', vus: 1, iterations: 1, maxDuration: '3m' } },
  thresholds: { checks: ['rate==1'] },
};

function expect(name, result) {
  if (!check(result, { [name]: (ok) => !!ok })) fail(name);
}

function fault(source, config = {}) {
  const response = http.post(`${stubsURL}/admin/faults`, JSON.stringify({ source, ...config }), {
    headers: { 'Content-Type': 'application/json' }, timeout: '3s',
  });
  expect(`fault configured: ${source}`, response.status === 200);
}

function withFault(source, config, verify) {
  fault(source, config);
  try {
    verify();
  } finally {
    fault(source);
  }
}

function awaitState(name, condition, timeout = 12_000, interval = 0.15) {
  const deadline = Date.now() + timeout;
  do {
    if (condition()) {
      expect(name, true);
      return;
    }
    sleep(interval);
  } while (Date.now() < deadline);
  expect(name, false);
}

function apiMetrics() {
  const metrics = http.get(`${apiURL}/metrics`, { timeout: '3s' });
  if (metrics.status !== 200) fail('cannot read API metrics');
  return metrics.body;
}

function failedConfigRefreshes(metrics) {
  const sample = metrics.split('\n').find((line) =>
    line.startsWith('rental_source_duration_seconds_count{') &&
    line.includes('source="configs"') && line.includes('result="false"'));
  return sample ? Number(sample.split(' ')[1]) : 0;
}

function checkPaymentFault(run, mode, intermediate) {
  const user = `fault-${run}-${mode}`;
  const offer = request('POST', '/offers', user, { scooter_id: `scooter-${user}` });
  expect(`${mode}: offer issued`, offer.status === 200 && json(offer)?.offer_id);
  const start = request('POST', '/orders/create', user, { offer_id: json(offer).offer_id });
  expect(`${mode}: trip started`, start.status === 201 && json(start)?.order_id);
  const path = `/orders/${json(start).order_id}`;
  const orderView = () => json(request('GET', path, user));
  const paymentStatus = () => orderView()?.payment_status;
  awaitState(`${mode}: deposit held`, () => paymentStatus() === 'HELD');
  awaitState(`${mode}: trip has a billable amount`, () => orderView()?.amount > 0);

  let amount;
  withFault('payments', { error_rate: 1, operation: 'SETTLE', mode }, () => {
    const finish = request('POST', `${path}/finish`, user);
    const finished = json(finish);
    if (finish.status !== 200 || finished?.status !== 'FINISHED' || finished.payment_status !== 'PENDING' || finished.amount <= 0) {
      console.error(`${mode}: finish returned HTTP ${finish.status} ${finish.body}`);
    }
    expect(`${mode}: trip finished before payment`, finish.status === 200 &&
      finished?.status === 'FINISHED' && finished.payment_status === 'PENDING' && finished.amount > 0);
    amount = finished.amount;
    if (intermediate === 'DEBT') {
      awaitState('known non-execution creates debt', () => {
        const order = orderView();
        return order?.payment_status === 'DEBT' && order.debt_amount === amount;
      });
    } else {
      awaitState('lost reply leaves payment pending with an unknown outcome', () => {
        const metrics = http.get(`${workerURL}/metrics`, { timeout: '3s' });
        const unknown = Number(metrics.body?.match(/^rental_payment_unknown (\d+)$/m)?.[1]);
        return unknown > 0 && paymentStatus() === 'PENDING';
      });
    }
  });

  awaitState(`${mode}: paid after the fault clears`, () => paymentStatus() === 'PAID');
  const replay = request('POST', `${path}/finish`, user);
  expect(`${mode}: finish replay keeps amount and status`, replay.status === 200 &&
    json(replay)?.payment_status === 'PAID' && json(replay)?.amount === amount);
}

export default function () {
  const run = __ENV.RUN_ID || Date.now().toString(36);
  const offer = () => request('POST', '/offers', `fault-${run}`, { scooter_id: `fault-scooter-${run}` });
  withFault('scooters', { error_rate: 1 }, () => {
    const response = offer();
    expect('scooters failure returns 503', response.status === 503 && json(response)?.code === 'SCOOTERS_UNAVAILABLE');
  });
  withFault('scooters', { delay_ms: 450 }, () => {
    const response = offer();
    expect('scooters deadline returns 503', response.status === 503 && json(response)?.code === 'SCOOTERS_UNAVAILABLE');
  });
  withFault('tariff-zones', { error_rate: 1 }, () => {
    const response = offer();
    expect('missing tariff returns 503 on a cold cache', response.status === 503 && json(response)?.code === 'TARIFF_UNAVAILABLE');
  });
  withFault('users', { error_rate: 1 }, () => {
    const response = offer();
    expect('unavailable profile uses fallback', response.status === 200 && json(response)?.user_fallback === true);
  });
  const baseline = offer();
  expect('offer before configs fault', baseline.status === 200 && !!json(baseline)?.offer_id);
  const previous = json(baseline);
  const metricsBefore = apiMetrics();
  expect('API loaded an initial config', /^rental_config_defaults 0$/m.test(metricsBefore));
  const failedBefore = failedConfigRefreshes(metricsBefore);
  withFault('configs', { error_rate: 1 }, () => {
    expect('configs returns 503', http.get(`${stubsURL}/configs`, { timeout: '3s' }).status === 503);
    awaitState('API attempted a config refresh and recorded the failure', () =>
      failedConfigRefreshes(apiMetrics()) > failedBefore, 70_000, 0.5);
    const response = offer();
    const current = json(response);
    expect('offer keeps its prices after the failed refresh', response.status === 200 && !!current?.offer_id &&
      current.price_per_minute === previous.price_per_minute &&
      current.price_unlock === previous.price_unlock && current.deposit === previous.deposit);
  });
  checkPaymentFault(run, 'before_execution', 'DEBT');
  checkPaymentFault(run, 'lose_reply_after_commit', 'PENDING');
}
