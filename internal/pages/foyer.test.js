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
import { createServer } from 'node:http';
import { copyFileSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const interruptionHeader = 'Krm-Foyer-Interruption';
const csrfHeader = 'X-CSRF-Token';
const fetchOfNode = globalThis.fetch;

// foyer is a fake krm-foyer. Each call of /auth/session hands out a new CSRF token, as
// signing in again in another tab does. answer(request) answers everything else. who() is the
// subject who is signed in; '' is nobody, and a number the status of a krm-foyer that cannot say.
function foyer(answer, who = () => 'alice') {
  const sent = [];
  let issued = 0;
  globalThis.location = { origin: 'https://foyer.example', href: 'https://foyer.example/app/', pathname: '/', search: '', assign() {} };
  globalThis.fetch = async (url, init = {}) => {
    const request = { url, method: init.method || 'GET', headers: new Headers(init.headers), cache: init.cache, mode: init.mode, body: init.body };
    if (url === '/auth/session') {
      assert.equal(init.cache, 'no-store', 'an older answer is about somebody else, perhaps');
      const subject = who();
      if (!subject) {
        return json(401, { authenticated: false });
      } else if (typeof subject === 'number') {
        return json(subject, status(subject, 'ServiceUnavailable'));
      }
      issued++;
      return json(200, { authenticated: true, issuer: 'https://issuer.example', subject, csrfHeader, csrfToken: `t${issued}` });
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
  for (const code of [200, 401, 403, 500, 503]) {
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
  const { logoutEverywhere } = await helper();
  assert.deepEqual(await logoutEverywhere('/bye'), { confirmed: true });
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
    const { logoutEverywhere } = await helper();
    await assert.rejects(logoutEverywhere(), new RegExp(`everywhere answered ${code}`));
    assert.equal(left, false);
  }
});

// The first try may have ended everything, and lost its answer. The next finds no session.
test('signing out everywhere without a session leaves the page, and confirms nothing', async () => {
  foyer(() => json(401, status(401, 'Unauthorized'), { [interruptionHeader]: 'Unauthorized' }));
  const went = [];
  globalThis.location.assign = (to) => went.push(to);
  const { logoutEverywhere } = await helper();
  assert.deepEqual(await logoutEverywhere(), { confirmed: false });
  assert.deepEqual(went, ['/auth/logged-out?confirmed=false']);
  assert.deepEqual(await logoutEverywhere('/bye'), { confirmed: false });
  assert.equal(went[1], '/bye');
});

// logout({everywhere: true}) is what somebody writes who guesses. It must not sign out only here,
// and go to a page named "[object Object]".
test('where to go next is a string, or nothing is sent', async () => {
  for (const next of [{ everywhere: true }, null, 7, ['/bye'], new URL('https://foyer.example/bye')]) {
    const sent = foyer(() => new Response(null, { status: 204 }));
    const { logout, logoutEverywhere } = await helper();
    await assert.rejects(logout(next), TypeError);
    await assert.rejects(logoutEverywhere(next), TypeError);
    assert.equal(sent.length, 0);
  }
});

// The page shows alice. Bob signs in in another tab of the same browser. What alice's page does
// must not be done as bob, however often she tries, and also after the page asked who is signed in.
test('a page never acts for somebody who signed in after it was made', async () => {
  for (const asks of [false, true]) {
    let who = 'alice';
    let token = 't1';
    const sent = foyer((r) => (r.headers.get(csrfHeader) === token ? new Response(null, { status: 204 }) : staleProof()), () => who);
    let left = false;
    globalThis.location.assign = () => { left = true; };
    const { session, k8s, logoutEverywhere } = await helper();
    assert.equal((await session()).subject, 'alice');
    who = 'bob';
    token = 'of bob';
    if (asks) {
      assert.equal((await session()).subject, 'bob');
    }
    for (const method of ['POST', 'PUT', 'PATCH', 'DELETE', 'PATCH']) {
      const answer = await k8s(path, { method, body: {} });
      assert.deepEqual([answer.status, answer.outcome, answer.reason], [403, 'refused', 'CSRFProofRequired']);
    }
    await assert.rejects(logoutEverywhere(), (err) => err.status === 403 && err.reason === 'CSRFProofRequired');
    assert.equal(left, false);
    assert.deepEqual(sent.map((r) => r.headers.get(csrfHeader)), Array(6).fill('t1'), 'every one once, and as alice');

    // Alice again: her page goes on.
    who = 'alice';
    token = `t${asks ? 9 : 8}`;
    assert.equal((await k8s(path, { method: 'POST', body: {} })).status, 204);
  }
});

test('the same subject at another issuer is somebody else, and so is nobody', async () => {
  for (const now of [{ authenticated: true, issuer: 'https://other.example', subject: 'alice', csrfHeader, csrfToken: 'x' }, { authenticated: false }]) {
    const sent = foyer(staleProof);
    const { session, k8s } = await helper();
    await session();
    const before = globalThis.fetch;
    globalThis.fetch = async (url, init) => (url === '/auth/session' ? json(now.authenticated ? 200 : 401, now) : before(url, init));
    assert.equal((await k8s(path, { method: 'POST', body: {} })).status, 403);
    assert.equal(sent.length, 1);
    await session(); // the page asks, and that does not make it theirs
    assert.equal((await k8s(path, { method: 'POST', body: {} })).status, 403);
    assert.deepEqual(sent.map((r) => r.headers.get(csrfHeader)), ['t1', 't1']);
  }
});

// Signing out here is asked by who sits at this browser, whoever is signed in by now.
test('signing out of this browser works for who is signed in now', async () => {
  let who = 'alice';
  const sent = foyer((r) => (r.headers.get(csrfHeader) === 't1' ? staleProof() : new Response(null, { status: 204 })), () => who);
  const { session, logout } = await helper();
  await session();
  who = 'bob';
  assert.deepEqual(await logout(), { confirmed: true });
  assert.deepEqual(sent.map((r) => `${r.url} ${r.headers.get(csrfHeader)}`), ['/auth/logout t1', '/auth/logout t2']);
});

// next can be this very page. It still shows alice's work, so it stays hers: bob's sign-in does not
// make it his, and hers makes it go on.
test('after signing out, a page that stays is still for the same person', async () => {
  for (const out of ['logout', 'logoutEverywhere']) {
    let who = 'alice';
    let token = 't1';
    const sent = foyer((r) => (r.headers.get(csrfHeader) === token ? new Response(null, { status: 204 }) : staleProof()), () => who);
    const foyerJS = await helper();
    await foyerJS.session();
    await foyerJS[out]('#bye');
    who = 'bob';
    token = 'of bob';
    for (const asks of [false, true]) {
      if (asks) {
        await foyerJS.session();
      }
      assert.equal((await foyerJS.k8s(path, { method: 'POST', body: {} })).reason, 'CSRFProofRequired');
    }
    assert.deepEqual(sent.map((r) => r.headers.get(csrfHeader)), ['t1', 't1', 't1']);

    who = 'alice';
    token = 't5';
    assert.equal((await foyerJS.k8s(path, { method: 'POST', body: {} })).status, 204);
  }
});

// Two parts of a page ask at once, and bob signs in between. The page must not show the one and act
// for the other, whichever answer comes first.
test('questions that overlap while the page loads get one answer, of one person', async () => {
  let who = 'alice';
  const sent = foyer(() => new Response(null, { status: 204 }), () => who);
  const answer = globalThis.fetch;
  let release;
  const late = new Promise((resolve) => { release = resolve; });
  let asked = 0;
  globalThis.fetch = async (url, init) => {
    const first = url === '/auth/session' && ++asked === 1;
    const res = await answer(url, init);
    if (first) {
      await late;
    }
    return res;
  };
  const { session, k8s } = await helper();
  const first = session();
  who = 'bob';
  const second = session();
  const change = k8s(path, { method: 'POST', body: {} });
  setTimeout(release, 20);
  assert.deepEqual([(await first).subject, (await second).subject], ['alice', 'alice']);
  await change;
  assert.deepEqual(sent.map((r) => r.headers.get(csrfHeader)), ['t1']);
  assert.equal((await session()).subject, 'bob', 'later questions are asked again');

  who = 500;
  const failing = (await helper()).session;
  await assert.rejects(failing());
  who = 'alice';
  assert.equal((await failing()).subject, 'alice', 'a question that failed is not the answer to the next');
});

// From here on, a change to the page's own backend, which asks krm-foyer's /auth/check.
const own = 'https://foyer.example/public/vote';

test("a change to the page's own backend has the proof, and is sent once more when krm-foyer found it stale", async () => {
  for (const url of ['/public/vote', '../public/vote', own, new URL(own), '//foyer.example/public/vote', 'https://FOYER.example:443/public/vote']) {
    for (const headers of [{ 'X-Of': 'page', 'x-csrf-token': 'mine' }, [['X-Of', 'page'], ['X-CSRF-Token', 'mine']], new Headers({ 'X-Of': 'page', 'X-CSRF-TOKEN': 'mine' })]) {
      const sent = foyer((r) => (r.headers.get(csrfHeader) === 't1' ? staleProof() : json(201, { voted: true })));
      const { change } = await helper();
      const res = await change(url, { method: 'PUT', headers, body: 'yes', mode: 'no-cors' });
      assert.deepEqual(await res.json(), { voted: true });
      assert.deepEqual(sent.map((r) => `${r.method} ${r.url} ${r.headers.get('X-Of')} ${r.headers.get(csrfHeader)} ${r.body} ${r.mode}`), [
        `PUT ${own} page t1 yes same-origin`,
        `PUT ${own} page t2 yes same-origin`,
      ]);
    }
  }
  const sent = foyer(() => new Response(null, { status: 204 }));
  assert.equal((await (await helper()).change('/public/vote', { method: 'POST' })).status, 204);
  assert.equal(sent[0].headers.get(csrfHeader), 't1');
});

// The proof is as good as the session for who can make this browser send requests. mode is what
// makes the browser refuse a redirect to elsewhere (test/e2e); this is about what the page asks for.
test('the proof never goes to another origin: that is an error, and nothing is sent', async () => {
  const shifty = { times: 0, toString() { return this.times++ ? 'https://evil.example/' : '/public/vote'; } };
  for (const url of [
    'https://evil.example/x', '//evil.example/x', '\\\\evil.example\\x', '/\\evil.example/x', '\\/evil.example/x', '/\t/evil.example/x', '\n//evil.example/x',
    ' https://evil.example/x', 'https:\\\\evil.example', 'HTTPS://EVIL.example', 'https://foyer.example@evil.example/x', 'https://foyer.example.evil.example/',
    'https://foyer.example:8443/x', 'http://foyer.example/x', 'https://sub.foyer.example/x', 'https://foyer.example./x', 'data:text/plain,x', 'about:blank',
    'blob:https://evil.example/6f0c', 'https://', new URL('https://evil.example/x'), new Request('https://evil.example/x'), new Request(own), shifty, { url: own },
    { href: own }, ['//evil.example/x'], undefined, null,
  ]) {
    const sent = foyer(() => new Response(null, { status: 204 }));
    const { session, change } = await helper();
    await session();
    await assert.rejects(change(url, { method: 'POST', redirect: 'follow' }), TypeError, `${url}`);
    assert.equal(sent.length, 0, `${url}`);
  }
  // A page's <base> moves what its relative URLs mean, for fetch too.
  for (const baseURI of ['https://evil.example/', 'http://foyer.example/']) {
    const sent = foyer(() => new Response(null, { status: 204 }));
    globalThis.document = { baseURI };
    try {
      const { change } = await helper();
      await assert.rejects(change('/public/vote', { method: 'POST' }), TypeError);
      await assert.rejects(change('public/vote', { method: 'POST' }), TypeError);
    } finally {
      delete globalThis.document;
    }
    assert.equal(sent.length, 0);
  }
});

test('whatever has the proof with it, the browser is told to keep on this origin', async () => {
  const sent = foyer(() => new Response(null, { status: 204 }));
  const { k8s, change, logout, logoutEverywhere } = await helper();
  await k8s(path, { method: 'DELETE' });
  await change('/public/vote', { method: 'POST', mode: 'cors' });
  await logoutEverywhere();
  await logout();
  assert.deepEqual(sent.map((r) => [r.mode, r.headers.has(csrfHeader)]), Array(4).fill(['same-origin', true]));
});

// fetch reads a stream once, so the second try would fail, and the page would not know that
// nothing was done. That would show only on the day that somebody signs in again.
test('a body that can be read only once is an error, before anything is sent', async () => {
  const sent = foyer(staleProof);
  const { change } = await helper();
  const body = new Blob(['x']).stream();
  await assert.rejects(change('/public/vote', { method: 'POST', body, duplex: 'half' }), TypeError);
  assert.equal(sent.length, 0);
  assert.equal(body.locked, false, 'the page can still read it');
  for (const again of ['x', new Blob(['x']), new URLSearchParams('a=b'), new FormData(), new Uint8Array(1)]) {
    await change('/public/vote', { method: 'POST', body: again });
    assert.deepEqual(sent.splice(0).map((r) => r.body), [again, again]);
  }
});

// The page's init is read once, before the first try. What can be read only once would be gone for the
// second, and the page may change it meanwhile.
test('the second try is the same change as the first, whatever the page made its init of', async () => {
  const fields = { 'X-Of': 'page', 'Content-Type': 'application/json', 'Idempotency-Key': 'k1' };
  function* oneByOne() { yield* Object.entries(fields); }
  const shifty = { times: 0, get headers() { return this.times++ ? {} : fields; }, method: 'PUT', body: '{}' };
  const reused = new Headers(fields); // the page empties it while the first try is under way
  for (const init of [new Map(Object.entries(fields)).entries(), oneByOne(), reused].map((headers) => ({ method: 'PUT', body: '{}', headers })).concat(shifty)) {
    const sent = foyer((r) => {
      if (init !== shifty && init.headers === reused) {
        reused.delete('X-Of');
      }
      return r.headers.get(csrfHeader) === 't1' ? staleProof() : new Response(null, { status: 204 });
    });
    assert.equal((await (await helper()).change('/public/vote', init)).status, 204);
    assert.deepEqual(sent.map((r) => `${r.method} ${r.body} ${[...r.headers].join(' ')}`), ['t1', 't2'].map((token) => (
      `PUT {} content-type,application/json idempotency-key,k1 x-csrf-token,${token} x-of,page`)));
  }
});

// Its members are not its own, so a copy of it is empty: a GET, and the change is lost.
test('a Request as the init is an error, before anything is sent', async () => {
  const sent = foyer(() => new Response(null, { status: 204 }));
  await assert.rejects((await helper()).change('/public/vote', new Request(own, { method: 'DELETE' })), TypeError);
  assert.equal(sent.length, 0);
});

// The header is then the last address's word, and the first one may have done the change already.
test('a change that was redirected is not sent again', async (t) => {
  let done = 0;
  let refused = 0;
  const server = createServer((req, res) => {
    if (req.url === '/open/vote') {
      done++;
      res.writeHead(307, { Location: '/public/next' });
    } else {
      refused++;
      res.writeHead(403, { [interruptionHeader]: 'CSRFProofRequired' });
    }
    res.end();
  });
  await new Promise((listening) => { server.listen(0, '127.0.0.1', listening); });
  t.after(() => { server.close(); server.closeAllConnections(); });
  foyer(() => assert.fail());
  const here = `http://127.0.0.1:${server.address().port}`;
  const session = globalThis.fetch;
  globalThis.location = { origin: here, href: `${here}/` };
  // Node has no page, so to it every address is another origin.
  globalThis.fetch = (url, init) => (url === '/auth/session' ? session(url, init) : fetchOfNode(url, { ...init, mode: 'cors' }));
  const { change } = await helper();
  const res = await change('/open/vote', { method: 'POST', body: 'yes' });
  assert.deepEqual([res.status, res.headers.get(interruptionHeader), res.redirected, done, refused], [403, 'CSRFProofRequired', true, 1, 1]);
  await change('/public/vote', { method: 'POST' });
  assert.equal(refused, 3, 'without a redirect it is sent twice here: without this, the line above proves nothing');
});

// A backend can answer in krm-foyer's words, header and all, unless the ingress removes it. The
// request did arrive then. Who is signed in tells: krm-foyer does not refuse the proof they have.
test("a backend that copies krm-foyer's refusal does not get the change twice", async () => {
  const sent = foyer(staleProof);
  const before = globalThis.fetch;
  globalThis.fetch = async (url, init) => (url === '/auth/session'
    ? json(200, { authenticated: true, issuer: 'https://issuer.example', subject: 'alice', csrfHeader, csrfToken: 'current' }) : before(url, init));
  const { change, k8s } = await helper();
  const res = await change('/public/vote', { method: 'POST' });
  assert.equal((await res.json()).reason, 'CSRFProofRequired', 'the page can read the answer');
  await k8s(path, { method: 'POST', body: {} });
  assert.deepEqual(sent.map((r) => r.headers.get(csrfHeader)), ['current', 'current']);
});

test("a change to the page's own backend is never sent as somebody else", async () => {
  let who = 'alice';
  const sent = foyer((r) => (r.headers.get(csrfHeader) === 't1' ? staleProof() : new Response(null, { status: 204 })), () => who);
  const { session, change } = await helper();
  await session();
  for (who of ['bob', '', 'bob']) {
    const res = await change('/public/vote', { method: 'POST' }, { whoever: true });
    assert.deepEqual([res.status, res.headers.get(interruptionHeader)], [403, 'CSRFProofRequired']);
  }
  assert.deepEqual(sent.map((r) => r.headers.get(csrfHeader)), ['t1', 't1', 't1']);
  who = 'alice';
  assert.equal((await change('/public/vote', { method: 'POST' })).status, 204);
});

// While krm-foyer cannot reach its record, /auth/session is a 503 and gives no proof. The page
// /auth/sessions has one of its own, and a button.
test('logout without a proof goes to the page that can, when krm-foyer cannot say who is signed in', { timeout: 5000 }, async () => {
  for (const asked of [false, true]) {
    let who = asked ? 'alice' : 503;
    const sent = foyer(staleProof, () => who);
    const { session, logout, logoutEverywhere } = await helper();
    if (asked) {
      await session();
    }
    who = 503;
    const gone = new Promise((resolve) => { globalThis.location.assign = resolve; });
    logout().then(() => assert.fail('it says that it is done'), assert.fail);
    assert.equal(await gone, '/auth/sessions');
    await assert.rejects(logoutEverywhere(), (err) => err.status === 503);
    assert.equal(sent.length, asked ? 2 : 0);
  }
  foyer(() => assert.fail('sent'), () => 500);
  await assert.rejects((await helper()).logout(), /answered 500/);
});

test('sessions asks for JSON and gives the list; anything but a list is an error', async () => {
  const list = { sessions: [{ current: true, device: 'Firefox on Linux' }], more: false };
  const sent = foyer(() => json(200, list));
  const { sessions } = await helper();
  assert.deepEqual(await sessions(), list);
  assert.deepEqual(sent.map((r) => `${r.method} ${r.url} ${r.headers.get('Accept')} ${r.cache}`), ['GET /auth/sessions application/json no-store']);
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

// The API server answers another form of a resource only when asked for it in Accept.
test('accept is what the page asks for, on reads, changes and resends, and only JSON is parsed', async () => {
  const table = 'application/json;as=Table;g=meta.k8s.io;v=v1';
  const object = { kind: 'Table', columnDefinitions: [{ name: 'Name' }], rows: [] };
  const answers = [json(200, object, { 'Content-Type': table }), staleProof(), json(200, object), json(200, {})];
  const sent = foyer(() => answers.shift());
  const { k8s } = await helper();
  assert.deepEqual(await k8s(path, { accept: table }), { status: 200, outcome: 'ok', object, reason: '', message: '' });
  assert.deepEqual((await k8s(path, { method: 'POST', body: {}, accept: table })).object, object);
  await k8s(path);
  assert.deepEqual(sent.map((r) => r.headers.get('Accept')), [table, table, table, 'application/json']);

  for (const type of ['application/yaml', 'application/vnd.kubernetes.protobuf', 'text/plain', '']) {
    foyer(() => new Response('{"kind":"Status","reason":"Forbidden"}', { headers: type ? { 'Content-Type': type } : {} }));
    assert.deepEqual(await (await helper()).k8s(path, { accept: type || 'application/yaml' }), { status: 200, outcome: 'ok', object: null, reason: '', message: '' });
  }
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

// The live view's fetch. The browser is signed in as before when the page asks for its answer, as
// during when that is given, and as after when it is there. krm-foyer answers as during.
const alice = { authenticated: true, issuer: 'https://issuer.example', subject: 'alice', csrfHeader, csrfToken: 'a1' };
const again = { ...alice, csrfToken: 'a2' };
const bob = { ...alice, subject: 'bob', csrfToken: 'b1' };
const elsewhere = { ...alice, issuer: 'https://other.example', csrfToken: 'o1' };
const nobody = { authenticated: false };
for (const named of ['session', 'change', 'nothing']) {
  test(`fetchAsMe gives an answer only if the same session of the page's person had it all along; ${named} named them`, async () => {
    for (const [what, before, during, after, want] of [
      ['alice all along', alice, alice, alice, 200],
      ['alice, signed in again before', again, again, again, 200],
      ['bob', bob, bob, bob, 401],
      ['alice of another issuer', elsewhere, elsewhere, elsewhere, 401],
      ['bob since', alice, alice, bob, 401],
      ['bob meanwhile, and nobody by now', alice, bob, nobody, 401],
      ['bob meanwhile, and alice again by now', alice, bob, again, 'again'],
      ['alice, signed in again meanwhile', alice, again, again, 'again'],
      ['nobody', nobody, nobody, nobody, 401],
      ['alice came back too late', nobody, bob, alice, 401],
      ['it cannot be said before', null, alice, alice, 'again'],
      ['it cannot be said after', alice, alice, null, 'again'],
    ]) {
      let now = alice;
      let open = 0;
      const asked = [];
      globalThis.location = { origin: 'https://foyer.example', href: 'https://foyer.example/' };
      globalThis.fetch = async (url, init) => {
        if (url === '/auth/session') {
          return now ? json(now.authenticated ? 200 : 401, now) : json(503, status(503, 'ServiceUnavailable'));
        } else if (init?.method === 'POST') {
          return new Response(null, { status: 204 });
        }
        asked.push([url, init]);
        now = after;
        open++;
        return new Response(new ReadableStream({ cancel() { open--; } }), { headers: { Of: during.subject ?? '' } });
      };
      const { session, change, fetchAsMe } = await helper();
      if (named === 'nothing') {
        if (before !== alice) {
          continue; // without a name yet, the page is for whoever is signed in
        }
      } else {
        await (named === 'session' ? session() : change('/public/vote', { method: 'POST' }));
      }
      now = before;
      const init = { headers: { Accept: 'text/event-stream' } };
      const got = await fetchAsMe('/stream', init).catch(() => 'again');
      assert.equal(got.status ?? got, want, what);
      assert.equal(open, want === 200 ? 1 : 0, `${what}: an answer that is not used stays open`);
      if (want === 200) {
        assert.equal(got.headers.get('Of'), 'alice', what);
        assert.deepEqual(asked, [['/stream', init]]);
      }
    }
  });
}

// With a real connection: what counts for krm-foyer's limit of live views is what it has open.
test('fetchAsMe leaves nothing open when it is given up, whatever it waits for', { timeout: 10000 }, async (t) => {
  const open = new Set();
  let asked = 0;
  let silentFrom = Infinity;
  const arrived = { stream: null, question: null };
  const server = createServer((req, res) => {
    if (req.url === '/auth/session') {
      if (++asked >= silentFrom) {
        arrived.question?.();
        return; // no answer, ever
      }
      res.setHeader('Content-Type', 'application/json');
      res.end(JSON.stringify(alice));
      return;
    }
    open.add(res);
    res.on('close', () => { open.delete(res); });
    res.write('event: hello\n\n');
  });
  await new Promise((resolve) => { server.listen(0, '127.0.0.1', resolve); });
  t.after(() => { server.closeAllConnections(); server.close(); });
  const real = fetchOfNode;
  globalThis.fetch = (url, init) => real(new URL(url, `http://127.0.0.1:${server.address().port}`), init);

  for (const silent of [Infinity, 3, 2]) { // the question after the answer, and the one before it
    asked = 0;
    silentFrom = silent;
    const question = new Promise((resolve) => { arrived.question = resolve; });
    const { session, fetchAsMe } = await helper();
    await session();
    const give = new AbortController();
    const answer = fetchAsMe('/stream', { signal: give.signal });
    if (silent === Infinity) {
      const body = (await answer).body.getReader();
      assert.equal(new TextDecoder().decode((await body.read()).value), 'event: hello\n\n');
      assert.equal(open.size, 1);
      give.abort();
      await assert.rejects(body.read(), { name: 'AbortError' });
    } else {
      await question;
      assert.equal(open.size, silent === 3 ? 1 : 0);
      give.abort();
      await assert.rejects(answer, { name: 'AbortError' });
    }
    while (open.size > 0) {
      await new Promise((resolve) => { setTimeout(resolve, 5); });
    }
  }
});
