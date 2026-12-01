// Demo traffic for the dashboards and alerts: 20 requests a second for 3
// minutes, a fixed mix of successes, forbidden writes and failed logins.
//
// Every check states the status its own request is expected to get, so an
// expected 401 or 403 passes. The threshold below makes any failed check turn
// into a non-zero exit code, which is how `make load` reports a broken stack.
import http from 'k6/http';
import { check } from 'k6';
import exec from 'k6/execution';
import encoding from 'k6/encoding';

const KEYCLOAK = __ENV.KEYCLOAK_URL || 'http://keycloak:8080';
const API = __ENV.API_URL || 'http://api:8080';
const TOKEN_URL = `${KEYCLOAK}/realms/notes/protocol/openid-connect/token`;

export const options = {
  scenarios: {
    mixed: {
      executor: 'constant-arrival-rate',
      rate: 20,
      timeUnit: '1s',
      duration: '3m',
      preAllocatedVUs: 20,
      maxVUs: 50,
    },
  },
  thresholds: {
    checks: ['rate==1'],
  },
};

function login(client, username) {
  const res = http.post(TOKEN_URL, {
    grant_type: 'password',
    client_id: client,
    username: username,
    password: 'local-dev-only',
  });
  if (res.status !== 200) {
    throw new Error(`token for ${username} (${client}): HTTP ${res.status} ${res.body}`);
  }
  return res.json('access_token');
}

// claims returns the payload of a JWT (its second segment).
function claims(token) {
  return JSON.parse(encoding.b64decode(token.split('.')[1], 'rawurl', 's'));
}

// tamper changes one character in the middle of the signature. The last
// character is left alone: it can carry only padding bits, and changing it may
// decode to the same signature. The token is still a well-formed JWT (so it is
// not "malformed") and still fresh (so it is not "expired"): bad_signature.
function tamper(token) {
  const parts = token.split('.');
  const sig = parts[2];
  const i = Math.floor(sig.length / 2);
  const swap = sig[i] === 'A' ? 'B' : 'A';
  parts[2] = sig.slice(0, i) + swap + sig.slice(i + 1);
  return parts.join('.');
}

function call(method, path, token, body) {
  const params = { headers: { Authorization: `Bearer ${token}` } };
  let payload = null;
  if (body !== undefined) {
    params.headers['Content-Type'] = 'application/json';
    payload = JSON.stringify(body);
  }
  return http.request(method, `${API}${path}`, payload, params);
}

export function setup() {
  const alice = login('notes-cli', 'alice');
  const bob = login('notes-cli', 'bob');
  const admin = login('notes-cli', 'admin');

  // notes-load tokens live 30 seconds; this one is kept and used after that.
  const expired = login('notes-load', 'alice');
  const expiredAt = claims(expired).exp;

  const bobID = claims(bob).sub;

  // One note alice owns and shared with bob: bob can read it but not change it.
  const created = call('POST', '/notes', alice, { title: 'shared by k6', body: 'load test' });
  if (created.status !== 201) {
    throw new Error(`setup: creating the shared note: HTTP ${created.status} ${created.body}`);
  }
  const sharedID = created.json('id');
  const shared = call('PUT', `/notes/${sharedID}/shares/${bobID}`, alice);
  if (shared.status !== 204) {
    throw new Error(`setup: sharing the note with bob: HTTP ${shared.status} ${shared.body}`);
  }

  return { alice, bob, admin, expired, expiredAt, tampered: tamper(alice), bobID, sharedID };
}

export default function (data) {
  const slot = exec.scenario.iterationInTest % 10;
  let res;
  switch (slot) {
    case 0:
      res = call('POST', '/notes', data.alice, { title: 'k6 note', body: 'load test' });
      check(res, { 'alice creates a note: 201': (r) => r.status === 201 });
      break;
    case 1: {
      res = call('POST', '/notes', data.alice, { title: 'k6 note to share', body: 'load test' });
      const ok = check(res, { 'alice creates a note to share: 201': (r) => r.status === 201 });
      if (ok) {
        res = call('PUT', `/notes/${res.json('id')}/shares/${data.bobID}`, data.alice);
        check(res, { 'alice shares it with bob: 204': (r) => r.status === 204 });
      }
      break;
    }
    case 2:
      res = call('GET', '/notes', data.alice);
      check(res, { 'alice lists her notes: 200': (r) => r.status === 200 });
      break;
    case 3:
      res = call('GET', '/notes', data.bob);
      check(res, { 'bob lists his notes: 200': (r) => r.status === 200 });
      break;
    case 4:
      res = call('GET', `/notes/${data.sharedID}`, data.bob);
      check(res, { 'bob reads the shared note: 200': (r) => r.status === 200 });
      break;
    case 5:
      res = call('PATCH', `/notes/${data.sharedID}`, data.alice, { title: 'edited by alice' });
      check(res, { 'alice edits her note: 200': (r) => r.status === 200 });
      break;
    case 6:
      res = call('GET', '/notes?scope=all', data.admin);
      check(res, { 'admin lists every note: 200': (r) => r.status === 200 });
      break;
    case 7:
      res = call('PATCH', `/notes/${data.sharedID}`, data.bob, { title: 'edited by bob' });
      check(res, { 'bob may not edit the shared note: 403': (r) => r.status === 403 });
      break;
    case 8:
      res = call('GET', '/notes', data.tampered);
      check(res, { 'a tampered signature: 401': (r) => r.status === 401 });
      break;
    default: {
      // The notes-load token is only expired once its own exp has passed.
      // Until then (the first ~30 seconds) the tampered token stands in, so the
      // request is a 401 either way and the check never depends on timing.
      const expired = Date.now() / 1000 > data.expiredAt + 2;
      res = call('GET', '/notes', expired ? data.expired : data.tampered);
      check(res, { 'an expired token: 401': (r) => r.status === 401 });
    }
  }
}
