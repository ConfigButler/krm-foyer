// krm-foyer's browser helper, served at /_foyer/foyer.js as a plain ES module. It covers
// what every application on a krm-foyer origin needs and easily gets subtly wrong: the
// session, signing in and out, the path of the Kubernetes API, and the CSRF proof on every
// change through it. It
// holds no token, because there is none in the browser to hold. See docs/frontend.md.
//
//   import { requireSession, k8s, logout } from '/_foyer/foyer.js';

// Where this deployment has the API, as krm-foyer serves it: '/k8s', or with several
// clusters a path with {cluster} in it.
import { apiPath } from './config.js';

// The CSRF proof of the person this page is for, from /auth/session: {header, token, issuer,
// subject}, or null. That person is who was signed in first, and stays: see session().
let csrf = null;

// The question who that is, while it is under way.
let asking = null;

/**
 * Who is signed in, from /auth/session: {authenticated: false}, or
 * {authenticated: true, email, issuer, subject, displayName, groups, expiresAt,
 * sessionsRecorded}, and connector when the deployment configures one. These are the issuer's
 * claims, for showing; Kubernetes decides access. sessionsRecorded says whether sessions()
 * and logoutEverywhere() work here.
 *
 * A page is for one person: the one this names first. Somebody else can sign in in another tab.
 * Then this names them, and krm-foyer refuses the changes of this page until it is loaded again
 * (see k8s), so that nothing one person does is done as another. That is so after a sign-out too,
 * if the page stays. What a page reads from then on is as the other, and a live view opens itself
 * again: give it fetchAsMe.
 */
export function session() {
  if (csrf) {
    return whoIsSignedIn();
  }
  // Calls that overlap while the page loads share one answer: with two, the page could show one
  // person and act for another.
  asking ??= whoIsSignedIn().finally(() => { asking = null; });
  return asking;
}

async function whoIsSignedIn(signal) {
  const res = await fetch('/auth/session', { cache: 'no-store', signal });
  if (res.status !== 200 && res.status !== 401) {
    throw failed('/auth/session', res);
  }
  const s = await res.json();
  if (!csrf ? s.authenticated : isForPage(s)) {
    csrf = { header: s.csrfHeader, token: s.csrfToken, issuer: s.issuer, subject: s.subject };
  }
  return s;
}

// isForPage reports whether s, of session(), is a session of the person this page is for.
function isForPage(s) {
  return Boolean(csrf) && s.authenticated && s.issuer === csrf.issuer && s.subject === csrf.subject;
}

// failed is the error for an answer that is not the one asked for. reason is krm-foyer's own, if
// it was krm-foyer that refused.
function failed(url, res) {
  const reason = res.headers.get('Krm-Foyer-Interruption') || '';
  return Object.assign(new Error(`${url} answered ${res.status}`), { status: res.status, reason });
}

/**
 * Sends the browser to sign in, and back to returnTo afterwards: this page by default.
 * params are extra parameters for the issuer, such as {connector_id: 'audience'}, sent
 * as oidc.<name>; krm-foyer passes on only those its configuration allows.
 */
export function login(returnTo = location.pathname + location.search, params = {}) {
  location.assign(loginURL(returnTo, params));
}

/**
 * The URL login() goes to, for a link or a QR code that signs in without this script.
 */
export function loginURL(returnTo = '/', params = {}) {
  const q = new URLSearchParams({ return_to: returnTo });
  for (const [name, value] of Object.entries(params)) {
    q.append('oidc.' + name, value);
  }
  return '/auth/login?' + q;
}

/**
 * The session, or, for a signed-out browser, a sign-in that comes back here. Then it
 * never resolves: the page is on its way out.
 */
export async function requireSession() {
  const s = await session();
  if (!s.authenticated) {
    login();
    return new Promise(() => {});
  }
  return s;
}

/**
 * Where this user is signed in: {sessions, more}. Each session is {current, device,
 * signedInAt, lastUsedAt, endsAt}, this browser's first and then the latest; device is such
 * as 'Firefox on Linux'. There are at most 100 of them, and more says that there may be others.
 * Where the API server asks krm-foyer about tokens there is clients too: the other programs with a
 * token of this user, such as kubectl, each {name, signedInAt, lastUsedAt}, the latest used first. It
 * is an error without a session, where session() says sessionsRecorded: false, and while krm-foyer
 * cannot reach its record. krm-foyer has a page that shows the same: /auth/sessions.
 */
export async function sessions() {
  const res = await fetch('/auth/sessions', { cache: 'no-store', headers: { Accept: 'application/json' } });
  if (res.status !== 200) {
    throw failed('/auth/sessions', res);
  }
  return res.json();
}

const loggedOut = '/auth/logged-out';

/**
 * Ends the session of this browser, then sends it to next. It answers {confirmed}: false when
 * krm-foyer could not make sure that the session has ended for every copy of its cookie,
 * mostly because it cannot reach its record of who is signed in. This browser is signed out
 * then too. The default page says so.
 *
 * While krm-foyer cannot even say who is signed in, this goes to its page /auth/sessions, where
 * the button to sign out works, and never resolves: the page is on its way out.
 */
export async function logout(next = loggedOut) {
  mustBeString(next);
  let res;
  try {
    res = await send('/auth/logout', { method: 'POST' }, { whoever: true });
  } catch (err) {
    if (err.status !== 503) {
      throw err;
    }
    location.assign('/auth/sessions');
    return new Promise(() => {});
  }
  if (res.status !== 204 && res.status !== 202) {
    throw failed('/auth/logout', res);
  }
  return leave(next, res.status === 204);
}

/**
 * Ends all sessions of the person this page is for, in every browser, then sends this one to
 * next. When krm-foyer cannot say that it did, that is an error, this page stays, and it is safe
 * to try again. If this browser turns out to have no session, perhaps because of such a try, it
 * goes to next, and {confirmed} is false: krm-foyer could not tell whose sessions to end.
 *
 * It is a call of its own, and no option of logout(): a helper that does not have it fails, where
 * it would overlook an option, and sign out only here.
 */
export async function logoutEverywhere(next = loggedOut) {
  mustBeString(next);
  const url = '/auth/logout/everywhere';
  const res = await send(url, { method: 'POST' });
  if (res.status !== 204 && outcomeOf(res) !== 'signed-out') {
    throw failed(url, res);
  }
  return leave(next, res.status === 204);
}

function mustBeString(next) {
  if (typeof next !== 'string') {
    throw new TypeError(`where to go next is a URL, as a string; got ${JSON.stringify(next)}`);
  }
}

function leave(next, confirmed) {
  location.assign(next === loggedOut && !confirmed ? next + '?confirmed=false' : next);
  return { confirmed };
}

/**
 * fetch for a change to the application's own backend, behind krm-foyer's /auth/check: it adds
 * the session's CSRF proof. krm-foyer refuses a proof from before the same person signed in again,
 * and then this sends the change once more, with the new one. It answers what fetch does.
 *
 *   await change('/public/vote', { method: 'POST', body: JSON.stringify(vote) })
 *
 * The answer is krm-foyer's, and nothing was done, when its header Krm-Foyer-Interruption says so.
 * With CSRFProofRequired somebody else has signed in in this browser since: see k8s. After a redirect
 * (the answer's redirected) the header is about the last address only: the first may have done it.
 *
 * The proof stays on this origin. A URL elsewhere is an error before anything is sent, and the
 * browser follows no redirect to elsewhere. So is a body that can be read only once, a stream: it
 * could not be sent again. For Kubernetes use k8s, which says what the answer means.
 */
export async function change(url, init = {}) {
  if (typeof url !== 'string' && !(url instanceof URL)) {
    throw new TypeError('where to send a change is a string or a URL');
  }
  if (init instanceof Request) {
    throw new TypeError('what to send is an object such as {method, body}, and not a Request');
  }
  // As fetch resolves it, so against the page's <base> if it has one.
  const to = new URL(url, globalThis.document?.baseURI ?? location.href);
  if (to.origin !== location.origin) {
    throw new TypeError(`a change goes to this origin, with its proof; got ${to.origin}`);
  }
  // Read once, for both tries: headers can be an iterator.
  const asked = { ...init };
  asked.headers = new Headers(asked.headers);
  if (asked.body instanceof ReadableStream) {
    throw new TypeError('a change may have to be sent again, and a stream can be read only once');
  }
  return send(to.href, asked);
}

// send sends a request that changes state, with the session's CSRF proof. The proof
// goes stale when the user signs in again in another tab. krm-foyer then refuses the
// request before it reaches Kubernetes, and says so in the Krm-Foyer-Interruption
// header, which it never passes on from upstream. Only that refusal is resent, once:
// a body saying the same could be any API's answer to a request that did arrive. An
// application's own backend could send the header too, so the proof must have changed. And
// after a redirect the refusal is of the last address: the first may have done the change.
//
// It is resent only for the same person. If somebody else signed in, the refusal is the answer:
// what one person asked for must not be done as another. whoever is for signing out of this
// browser, which is asked by who sits at it.
//
// The mode makes the browser fail a request that would leave this origin, redirects included:
// it would take the proof along.
async function send(url, init, { whoever = false } = {}) {
  const once = (proof) => {
    const headers = new Headers(init.headers);
    if (proof) {
      headers.set(proof.header, proof.token);
    }
    return fetch(url, { ...init, headers, mode: 'same-origin' });
  };
  if (!csrf) {
    await session();
  }
  const sent = csrf;
  const res = await once(sent);
  if (res.redirected || res.headers.get('Krm-Foyer-Interruption') !== 'CSRFProofRequired') {
    return res;
  }
  const now = await session();
  const same = now.authenticated && sent && now.issuer === sent.issuer && now.subject === sent.subject;
  if ((!same && !whoever) || now.csrfToken === sent?.token) {
    return res;
  }
  return once(now.authenticated && { header: now.csrfHeader, token: now.csrfToken });
}

/**
 * fetch for a live view, such as krm-stream's {fetch: fetchAsMe}, and for any read that must be of
 * this page's person. A live view opens itself again when its connection ends, and krm-foyer then
 * answers as whoever is signed in by that time. So this asks who that is, before and after. Signing
 * in always makes a new session: if both times it is the same one, of this page's person, the answer
 * is theirs. With nobody or somebody else signed in, the answer is a 401 without a body, and
 * session() says which. When it cannot be known, this is an error, like a connection that failed.
 *
 * An answer that is not handed over is closed: a live view left open counts against the limit.
 *
 * Each try needs three answers in place of one. So let a live view try for longer than it would:
 * with krm-stream's client, set maxRetries: 1000 too.
 */
export async function fetchAsMe(url, init = {}) {
  // The first question of a page decides whom it is for, and overlapping ones share it.
  const before = await (csrf ? whoIsSignedIn(init.signal) : session());
  if (!isForPage(before)) {
    return new Response(null, { status: 401 });
  }
  const res = await fetch(url, init);
  const after = await whoIsSignedIn(init.signal).catch((error) => ({ error }));
  if (isForPage(after) && after.csrfToken === before.csrfToken) {
    return res;
  }
  // One that was given up is closed already, and says so.
  res.body?.cancel().catch(() => {});
  if (after.error) {
    throw after.error;
  }
  if (isForPage(after)) {
    throw new Error('somebody signed in meanwhile, and it is not known whom this answers');
  }
  return new Response(null, { status: 401 });
}

// A cluster's name, as krm-foyer and krm-stream have it: it fits one segment of a path, and
// is never a dot segment.
const clusterName = /^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$/;

/**
 * The URL of path in the Kubernetes API, for a link or a fetch of your own. path is the API
 * server's, such as /api/v1/namespaces/shop/configmaps. With several clusters, cluster
 * names the one meant, and leaving it out is an error; with one, giving it is.
 *
 *   apiURL('/api/v1/namespaces/shop/configmaps/menu')
 *   apiURL('/api/v1/namespaces/shop/configmaps/menu', { cluster: 'team-a' })
 *
 * A browser resolves "." and ".." in a URL before it sends it, so a name put into path
 * unchecked could lead to another resource, or another cluster. Such a path is an error.
 */
export function apiURL(path, { cluster } = {}) {
  let at = apiPath;
  if (apiPath.includes('{cluster}')) {
    if (typeof cluster !== 'string' || !clusterName.test(cluster)) {
      throw new TypeError(`name one of the clusters, as {cluster: 'name'}; got ${JSON.stringify(cluster)}`);
    }
    at = apiPath.replace('{cluster}', cluster);
  } else if (cluster !== undefined) {
    throw new TypeError('krm-foyer serves one cluster here, which has no name: leave cluster out');
  }
  const url = at + path;
  const segments = (s) => s.split('/').length;
  if (!path.startsWith('/') || segments(new URL(url, 'https://foyer.invalid').pathname) !== segments(url.split(/[?#]/)[0])) {
    throw new TypeError(`not a path of the Kubernetes API: ${JSON.stringify(path)}`);
  }
  return url;
}

// What each status means for an application. Anything else that is not 2xx is 'error'.
const outcomes = {
  401: 'not-known-here', // the cluster does not take this session's token; signed-out when krm-foyer said it
  403: 'refused', // Kubernetes (or krm-foyer, see reason) will not do this for this user
  404: 'missing',
  409: 'conflict', // changed since it was read, or already exists: reload and decide
  422: 'invalid', // the object breaks the resource's rules
};

// outcomeOf is what res means. A 401 with krm-foyer's header is the session's end, and signing
// in again helps. Without it the cluster refused the token of a session that goes on, and
// signing in again would most likely end at the same 401.
function outcomeOf(res) {
  if (res.status === 401 && res.headers.has('Krm-Foyer-Interruption')) {
    return 'signed-out';
  }
  return res.ok ? 'ok' : outcomes[res.status] || 'error';
}

/**
 * Sends one request to the Kubernetes API through krm-foyer, and answers what came back:
 * {status, outcome, object, reason, message}. outcome is 'ok', 'signed-out' or one of the
 * outcomes above; object is the parsed JSON answer; reason and message come from a Status.
 *
 * Nothing Kubernetes answered is retried: its answer is the answer, and a change that
 * failed is the caller's to make again, after the user has seen why. (A change with a
 * stale CSRF proof never reaches Kubernetes; see send.)
 *
 * The reason CSRFProofRequired is krm-foyer's: somebody else has signed in in this browser since
 * this page was loaded. Nothing was changed. Say so, and offer to load the page again.
 *
 *   await k8s('/api/v1/namespaces/default/configmaps')
 *   await k8s('/api/v1/namespaces/default/configmaps', { cluster: 'team-a' }) // with several: see apiURL
 *   await k8s(path, { method: 'PUT', body: object })
 *   await k8s(path, { method: 'PATCH', body: patch, contentType: 'application/merge-patch+json' })
 *
 * accept asks for another form of the answer. A Table has the columns that kubectl prints:
 * 'application/json;as=Table;g=meta.k8s.io;v=v1'. An answer that is not JSON leaves object null.
 *
 * auditID names the request in the API server's audit log, for a tool that follows a
 * change by it. Use a new one for each request: it is up to you that it is unique.
 */
export async function k8s(path, { method = 'GET', body, contentType = 'application/json', accept = 'application/json', auditID, cluster } = {}) {
  const url = apiURL(path, { cluster });
  const init = { method, headers: { Accept: accept } };
  if (auditID !== undefined) {
    init.headers['Audit-ID'] = auditID;
  }
  if (body !== undefined) {
    init.headers['Content-Type'] = contentType;
    init.body = JSON.stringify(body);
  }
  const reads = method === 'GET' || method === 'HEAD';
  const res = await (reads ? fetch(url, init) : send(url, init));
  let object = null;
  if ((res.headers.get('Content-Type') || '').includes('json')) {
    object = await res.json().catch(() => null);
  }
  const status = object && object.kind === 'Status' ? object : {};
  return {
    status: res.status,
    outcome: outcomeOf(res),
    object,
    reason: status.reason || '',
    message: status.message || '',
  };
}
