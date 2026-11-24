import { check } from 'k6';
import { request } from './api.js';

const orderID = __ENV.ORDER_ID;
const userID = __ENV.USER_ID;

if (!orderID || !userID) throw new Error('ORDER_ID and USER_ID are required');

export const options = {
  scenarios: {
    reads: {
      executor: 'constant-arrival-rate',
      rate: 1000,
      timeUnit: '1s',
      duration: '30s',
      preAllocatedVUs: 100,
      gracefulStop: '5s',
    },
  },
  thresholds: { checks: ['rate==1'], dropped_iterations: ['count==0'] },
};

export default function () {
  const response = request('GET', `/orders/${orderID}`, userID, undefined, { name: 'get_order' });
  check(response, { 'order view returned 200': (result) => result.status === 200 });
}
