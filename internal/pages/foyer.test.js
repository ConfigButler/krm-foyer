// Tests of the browser helper, assets/foyer.js, run by `node --test` (task test). They
// stand in for the browser: fetch is a fake krm-foyer that records every request, and
// each test imports a fresh copy of the helper, so no CSRF proof carries over.
//
// The helper resends a change only when krm-foyer refused it for a stale CSRF proof,
// because only then did it not reach Kubernetes. krm-foyer says so in the
// Krm-Foyer-Interruption header, which the proxy never passes from upstream; a body
// saying the same could be an aggregated API's answer, and is never resent.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { copyFileSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const interruptionHeader = 'Krm-Foyer-Interruption';
const csrfHeader = 'X-CSRF-Token';

// foyer is a fake krm-foyer. Each call of /auth/session hands out a new CSRF token, as
// signing in again in another tab does. answer(request) answers everything else.
function foyer(answer) {
  const sent = [];
  let issued = 0;
  globalThis.location = { pathname: '/', search: '', assign() {} };
  globalThis.fetch = async (url, init = {}) => {
    const request = { url, method: init.method || 'GET', headers: new Headers(init.headers) };
    if (url === '/auth/session') {
      issued++;
      return json(200, { authenticated: true, email: 'alice@example.com', csrfHeader, csrfToken: `t${issued}` });
    }
    sent.push(request);
    return answer(request);
  };
  return sent;
}

function json(status, body, headers = {}) {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json', ...headers } });
}

function status(code, reason) {
  return { kind: 'Status', apiVersion: 'v1', status: 'Failure', reason, message: reason, code };
}

// krm-foyer's own refusal of a stale or missing proof.
const staleProof = () => json(403, status(403, 'CSRFProofRequired'), { [interruptionHeader]: 'CSRFProofRequired' });

let copies = 0;
// helper is the module as krm-foyer serves it: beside a config.js with its API path.
async function helper(apiPath = '/k8s') {
  const dir = mkdtempSync(join(tmpdir(), 'foyer-'));
  try {
    copyFileSync(fileURLToPath(new URL('./assets/foyer.js', import.meta.url)), join(dir, 'foyer.mjs'));
    writeFileSync(join(dir, 'config.js'), `export const apiPath = ${JSON.stringify(apiPath)};\n`);
    writeFileSync(join(dir, 'package.json'), '{"type":"module"}');
    return await import(`${pathToFileURL(join(dir, 'foyer.mjs'))}?copy=${++copies}`);
  } finally {
    rmSync(dir, { recursive: true });
  }
}

const path = '/apis/hello.krm-foyer.example/v1/namespaces/hello/notes';

test('a change krm-foyer refused for a stale proof is sent once more, with a new proof', async () => {
  const sent = foyer((r) => (r.headers.get(csrfHeader) === 't1' ? staleProof() : json(201, { kind: 'Note' })));
  const { k8s } = await helper();
  const answer = await k8s(path, { method: 'POST', body: {} });
  assert.equal(answer.outcome, 'ok');
  assert.deepEqual(sent.map((r) => r.headers.get(csrfHeader)), ['t1', 't2']);
});

test('a second refusal is the answer: nothing is sent a third time', async () => {
  const sent = foyer(staleProof);
  const { k8s } = await helper();
  const answer = await k8s(path, { method: 'POST', body: {} });
  assert.equal(answer.status, 403);
  assert.equal(answer.reason, 'CSRFProofRequired');
  assert.equal(sent.length, 2);
});

test('logout is resent after a stale-proof refusal too', async () => {
  const sent = foyer((r) => (r.headers.get(csrfHeader) === 't1' ? staleProof() : new Response(null, { status: 204 })));
  const { logout } = await helper();
  await logout();
  assert.deepEqual(sent.map((r) => `${r.method} ${r.url} ${r.headers.get(csrfHeader)}`), [
    'POST /auth/logout t1',
    'POST /auth/logout t2',
  ]);
});

// krm-foyer answers 202 when it could not reach its record of who is signed in. This browser is
// signed out all the same, and the default page says what is not certain. A page of the
// application's own gets its address unchanged, and the answer to act on.
test('logout says whether it is confirmed everywhere', async () => {
  for (const [code, next, want, confirmed] of [
    [204, undefined, '/auth/logged-out', true],
    [202, undefined, '/auth/logged-out?confirmed=false', false],
    [204, '/bye?from=app', '/bye?from=app', true],
    [202, '/bye?from=app', '/bye?from=app', false],
  ]) {
    foyer(() => (code === 202 ? json(202, { confirmed: false }) : new Response(null, { status: 204 })));
    const went = [];
    globalThis.location.assign = (to) => went.push(to);
    const { logout } = await helper();
    assert.deepEqual(await logout(next), { confirmed });
    assert.deepEqual(went, [want]);
  }
});

test('a logout that failed is an error, and the page stays', async () => {
  for (const code of [200, 403, 500, 503]) {
    foyer(() => json(code, status(code, 'Refused')));
    let left = false;
    globalThis.location.assign = () => { left = true; };
    const { logout } = await helper();
    await assert.rejects(logout(), new RegExp(`answered ${code}`));
    assert.equal(left, false);
  }
});

test('signing out everywhere is a request of its own, and says so only when it is done', async () => {
  const sent = foyer((r) => (r.headers.get(csrfHeader) === 't1' ? staleProof() : new Response(null, { status: 204 })));
  const went = [];
  globalThis.location.assign = (to) => went.push(to);
  const { logout } = await helper();
  assert.deepEqual(await logout('/bye', { everywhere: true }), { confirmed: true });
  assert.deepEqual(went, ['/bye']);
  assert.deepEqual(sent.map((r) => `${r.method} ${r.url} ${r.headers.get(csrfHeader)}`), [
    'POST /auth/logout/everywhere t1',
    'POST /auth/logout/everywhere t2',
  ]);
});

// 202 is what the other logout answers when it is not confirmed. 404 and 405 are a krm-foyer
// that does not know how, 501 one without a record, 503 one that cannot reach it. A 401 without
// krm-foyer's header is somebody else's.
test('signing out everywhere that is not confirmed is an error, and the page stays', async () => {
  for (const code of [200, 202, 401, 403, 404, 405, 500, 501, 503]) {
    foyer(() => json(code, status(code, 'Refused')));
    let left = false;
    globalThis.location.assign = () => { left = true; };
    const { logout } = await helper();
    await assert.rejects(logout(undefined, { everywhere: true }), new RegExp(`everywhere answered ${code}`));
    assert.equal(left, false);
  }
});

// The first try may have ended everything, and lost its answer. The next finds no session.
test('signing out everywhere without a session leaves the page, and confirms nothing', async () => {
  foyer(() => json(401, status(401, 'Unauthorized'), { [interruptionHeader]: 'Unauthorized' }));
  const went = [];
  globalThis.location.assign = (to) => went.push(to);
  const { logout } = await helper();
  assert.deepEqual(await logout(undefined, { everywhere: true }), { confirmed: false });
  assert.deepEqual(went, ['/auth/logged-out?confirmed=false']);
  assert.deepEqual(await logout('/bye', { everywhere: true }), { confirmed: false });
  assert.equal(went[1], '/bye');
});

test('logout without the choice never asks for everywhere', async () => {
  for (const args of [[], ['/bye'], ['/bye', {}], ['/bye', { everywhere: false }], [undefined, undefined]]) {
    const sent = foyer(() => new Response(null, { status: 204 }));
    const { logout } = await helper();
    await logout(...args);
    assert.deepEqual(sent.map((r) => r.url), ['/auth/logout']);
  }
});

test('sessions asks for JSON and gives the list; anything but a list is an error', async () => {
  const list = { sessions: [{ current: true, device: 'Firefox on Linux' }], total: 1 };
  const sent = foyer(() => json(200, list));
  const { sessions } = await helper();
  assert.deepEqual(await sessions(), list);
  assert.deepEqual(sent.map((r) => `${r.method} ${r.url} ${r.headers.get('Accept')}`), ['GET /auth/sessions application/json']);
  for (const code of [401, 404, 501, 503]) {
    foyer(() => json(code, status(code, 'Refused')));
    await assert.rejects((await helper()).sessions(), new RegExp(`answered ${code}`));
  }
});

// From the attacker's side: an upstream answers however it likes, but cannot set the
// header. Whatever the status and body, the helper sends the change exactly once.
test('an upstream answer is never resent, whatever it says', async () => {
  const bodies = {
    'a CSRF refusal': (code) => json(code, status(code, 'CSRFProofRequired')),
    'a cross-origin refusal': (code) => json(code, status(code, 'CrossOriginRequest')),
    'RBAC': (code) => json(code, status(code, 'Forbidden')),
    'not JSON': (code) => new Response('CSRFProofRequired', { status: code, headers: { 'Content-Type': 'text/plain' } }),
    'empty': (code) => new Response(null, { status: code }),
  };
  for (const code of [400, 401, 403, 404, 409, 422, 429, 500, 502, 503]) {
    for (const [name, body] of Object.entries(bodies)) {
      for (const method of ['POST', 'PUT', 'PATCH', 'DELETE']) {
        const sent = foyer(() => body(code));
        const { k8s } = await helper();
        const answer = await k8s(path, { method, body: method === 'DELETE' ? undefined : {} });
        assert.equal(sent.length, 1, `${method} answered ${code} with ${name} was sent ${sent.length} times`);
        assert.equal(answer.status, code);
      }
    }
  }
});

// A 401 is krm-foyer's when the session ended, and the cluster's when it refuses the token of a
// session that is as good as before. Only the first is put right by signing in, and a page that
// offers that for the second sends people round in a circle.
test('only krm-foyer says signed-out; a 401 from the cluster is not-known-here, whatever its body says', async () => {
  const ended = status(401, 'Unauthorized');
  for (const method of ['GET', 'POST', 'PUT', 'PATCH', 'DELETE']) {
    for (const [name, answer, want] of [
      ['krm-foyer', () => json(401, ended, { [interruptionHeader]: 'Unauthorized' }), 'signed-out'],
      ['the cluster', () => json(401, ended), 'not-known-here'],
      ['the cluster, in krm-foyer\'s words', () => json(401, { ...ended, message: 'not signed in' }), 'not-known-here'],
      ['the cluster, not as JSON', () => new Response('Unauthorized', { status: 401 }), 'not-known-here'],
    ]) {
      const sent = foyer(answer);
      const { k8s } = await helper();
      const got = await k8s(path, { method });
      assert.equal(got.outcome, want, `${method}, from ${name}`);
      assert.equal(got.status, 401);
      assert.equal(sent.length, 1);
    }
  }
});

test('the header makes only a 401 signed-out', async () => {
  for (const [code, want] of [[400, 'error'], [403, 'refused'], [404, 'missing'], [429, 'error'], [502, 'error']]) {
    foyer(() => json(code, status(code, 'Refused'), { [interruptionHeader]: 'Refused' }));
    const { k8s } = await helper();
    assert.equal((await k8s(path)).outcome, want);
  }
});

test('reads carry no proof and are never resent', async () => {
  const sent = foyer(staleProof);
  const { k8s } = await helper();
  await k8s(path);
  assert.equal(sent.length, 1);
  assert.equal(sent[0].headers.get(csrfHeader), null);
});

test('auditID is sent as the Audit-ID, also when the change is resent, and only when given', async () => {
  let answers = [staleProof(), json(200, { kind: 'Note' }), json(200, { kind: 'Note' })];
  const sent = foyer(() => answers.shift());
  const { k8s } = await helper();
  await k8s(path, { method: 'POST', body: {}, auditID: 'chg-a.1' });
  await k8s(path);
  assert.deepEqual(sent.map((r) => r.headers.get('Audit-ID')), ['chg-a.1', 'chg-a.1', null]);
});

test('login goes to /auth/login with the return path, and extra parameters as oidc.<name>', async () => {
  foyer(() => json(200, {}));
  const assigned = [];
  globalThis.location = { pathname: '/room', search: '?code=7', assign: (url) => assigned.push(url) };
  const { login, loginURL } = await helper();
  login();
  login('/after', { connector_id: 'audience', login_hint: 'a b&c=d/é' });
  assert.deepEqual(assigned, [
    '/auth/login?return_to=%2Froom%3Fcode%3D7',
    '/auth/login?return_to=%2Fafter&oidc.connector_id=audience&oidc.login_hint=a+b%26c%3Dd%2F%C3%A9',
  ]);
  const q = new URL(loginURL('/x', { login_hint: 'a b&c=d/é' }), 'https://foyer.example').searchParams;
  assert.equal(q.get('oidc.login_hint'), 'a b&c=d/é');
  assert.equal(q.get('return_to'), '/x');
});

test('the helper asks at the path krm-foyer serves', async () => {
  const sent = foyer(() => json(200, { kind: 'NoteList' }));
  for (const [at, options, want] of [
    ['/k8s', {}, '/k8s' + path],
    ['/data', {}, '/data' + path],
    ['/k8s/clusters/{cluster}', { cluster: 'team-a' }, '/k8s/clusters/team-a' + path],
    ['/workspaces/{cluster}/data', { cluster: 'a.b-1' }, '/workspaces/a.b-1/data' + path],
  ]) {
    const { k8s, apiURL } = await helper(at);
    assert.equal(apiURL(path + '?watch=1', options), want + '?watch=1');
    await k8s(path, options);
    await k8s(path, { ...options, method: 'POST', body: {} });
    assert.deepEqual(sent.splice(0).map((r) => r.url), [want, want]);
  }
});

test('a cluster is named where there are several, only there, and never as a path', async () => {
  const sent = foyer(() => json(200, {}));
  const several = await helper('/k8s/clusters/{cluster}');
  for (const cluster of [undefined, null, '', '..', '.', '*', 'team-a/..', '../auth', 'root:team-a', 'Team-A', '-a', 'a-', '%2E%2E', 'team-a\n', 'a'.repeat(254), ['team-a']]) {
    assert.throws(() => several.apiURL(path, { cluster }), TypeError, `${cluster}`);
    await assert.rejects(several.k8s(path, { cluster }), TypeError);
  }
  assert.equal(several.apiURL('/api', { cluster: 'a'.repeat(253) }), `/k8s/clusters/${'a'.repeat(253)}/api`);
  const one = await helper();
  assert.throws(() => one.apiURL(path, { cluster: 'team-a' }), TypeError);
  assert.equal(sent.length, 0);
});

test('a path a browser would resolve to another one is refused', async () => {
  const { apiURL } = await helper('/k8s/clusters/{cluster}');
  const at = { cluster: 'team-a' };
  for (const name of ['..', '../../../../../team-b/api/v1/secrets', '%2e%2E', '.%2e', '.\t.', '..\\..', 'a/../b', '..?x=1', '..#x']) {
    assert.throws(() => apiURL('/api/v1/namespaces/' + name, at), TypeError, name);
  }
  for (const bad of ['', 'api/v1', '//evil.example/api/../..', '/../team-b/api']) {
    assert.throws(() => apiURL(bad, at), TypeError, bad);
  }
  for (const fine of ['/api/v1/pods?x=/../..', '/apis/rbac.authorization.k8s.io/v1/clusterroles/system%3Aadmin', '/api/v1/namespaces/a%20b', '/api/v1/configmaps/..a']) {
    assert.equal(apiURL(fine, at), '/k8s/clusters/team-a' + fine);
  }
});
