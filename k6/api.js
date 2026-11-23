import http from 'k6/http';

export const apiURL = __ENV.API_URL || 'http://localhost:8080';

export function request(method, path, user, body, tags) {
  return http.request(method, `${apiURL}${path}`, body === undefined ? null : JSON.stringify(body), {
    headers: { 'Content-Type': 'application/json', 'X-User-Id': user },
    tags,
    timeout: '3s',
  });
}

export function json(response) {
  try {
    return response.json();
  } catch (_) {
    return null;
  }
}
