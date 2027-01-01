// The environments example: a person asks for something, and a controller in the cluster
// decides and does the work. The page makes one resource, an EnvironmentRequest, and shows what
// the operator writes in its status. Nothing here talks to the operator, and nothing was added
// to krm-foyer: both sides know only the resource.
//
// What it shows beside the hello example is work that takes time. A 201 says that Kubernetes
// stored the request, and no more, so the page never calls that success. And when no answer
// comes, it says that it does not know, and looks, instead of guessing.

import { session, sessions, login, logout, logoutEverywhere, k8s, apiURL } from '/_foyer/foyer.js';
// krm-stream's browser library, the same file as the hello example's.
import { LiveResourceStore, applyStreamEvent, connectNativeWatch } from './krm-stream.js';

const namespace = new URLSearchParams(location.search).get('namespace') || 'environments';
const group = 'environments.krm-foyer.example';
const requests = `/apis/${group}/v1/namespaces/${encodeURIComponent(namespace)}/environmentrequests`;

const $ = (id) => document.getElementById(id);

const store = new LiveResourceStore();
let connection = null;
// Who Kubernetes takes this user to be. The issuer's email is not it: the API server maps the
// token to a name in its own way, and that name is what a request must carry.
let me = '';
// The session this page was loaded with. The page is for that person.
let signedIn = null;
const isMe = (s) => s.authenticated && s.issuer === signedIn.issuer && s.subject === signedIn.subject;

function say(message, outcome) {
  $('status').textContent = message;
  $('status').dataset.outcome = outcome;
}

function signedOut() {
  connection?.close();
  $('signed-in').hidden = true;
  $('signed-in-as').hidden = true;
  $('signed-out').hidden = false;
  say('You are signed out. Sign in again to go on; what you typed is kept.', 'signed-out');
}

const somebodyElse = 'Somebody else has signed in in this browser since. Reload the page.';
// What krm-foyer's refusal CSRFProofRequired means here (see k8s in foyer.js).
const notDone = `Nothing was done. ${somebodyElse}`;

// unauthenticated is for a live view that ended with UNAUTHENTICATED: the session ended, somebody
// else signed in, or the cluster refused the token. /auth/session knows which.
async function unauthenticated(message) {
  const s = await session().catch(() => null);
  if (s && !s.authenticated) {
    signedOut();
  } else if (s && !isMe(s)) {
    say(somebodyElse, 'refused');
  } else if (s) {
    say('You are signed in, but this cluster does not accept your login.', 'not-known-here');
  } else {
    say(`The live view stopped: ${message}`, 'error');
  }
}

// What was typed and not sent, kept in this tab across the page load that signing in is. It
// says whose it is, so that the next person to sign in here does not get it. It is a
// convenience: a browser that refuses storage, or a draft that does not parse, costs the draft
// and nothing else.
const draft = {
  fields: ['name', 'size', 'purpose'],
  typed() {
    return Object.fromEntries(this.fields.map((f) => [f, $(f).value]));
  },
  save() {
    try {
      sessionStorage.setItem('environments-draft', JSON.stringify({ me, typed: this.typed() }));
    } catch { /* not kept */ }
  },
  restore() {
    let kept = null;
    try {
      kept = JSON.parse(sessionStorage.getItem('environments-draft'));
    } catch { /* nothing to restore */ }
    if (kept?.me !== me) {
      this.forget();
      return;
    }
    for (const f of this.fields) {
      if (typeof kept.typed?.[f] === 'string') {
        $(f).value = kept.typed[f];
      }
    }
  },
  forget() {
    try {
      sessionStorage.removeItem('environments-draft');
    } catch { /* nothing was kept */ }
  },
};

// stageOf is how far a request is, from the conditions its operator writes. A condition that
// is not there has not been decided; that is the normal state of a request just made, and also
// of one nobody is working on, which looks the same from here.
function stageOf(request) {
  const conditions = request.status?.conditions || [];
  const accepted = conditions.find((c) => c.type === 'Accepted');
  const ready = conditions.find((c) => c.type === 'Ready');
  if (accepted?.status === 'False') {
    return { stage: 'rejected', words: 'Rejected', said: accepted };
  }
  if (ready?.status === 'True') {
    return { stage: 'ready', words: 'Ready', said: ready };
  }
  if (ready?.status === 'False') {
    return { stage: 'failed', words: 'Failed', said: ready };
  }
  if (accepted?.status === 'True') {
    return { stage: 'accepted', words: 'Accepted, being made', said: accepted };
  }
  return { stage: 'pending', words: 'Received, waiting for a decision', said: null };
}

// render draws the list again on every change: nothing in it can be edited. Text from the
// cluster only ever goes into textContent.
function render() {
  const all = store.ids().map((id) => store.server(id));
  all.sort((a, b) => a.metadata.name.localeCompare(b.metadata.name));
  $('requests').replaceChildren(...all.map((request) => {
    const { stage, words, said } = stageOf(request);
    const li = document.createElement('li');
    li.dataset.name = request.metadata.name;
    li.dataset.stage = stage;
    const line = (className, text, tag = 'p') => {
      const el = document.createElement(tag);
      el.className = className;
      el.textContent = text;
      li.append(el);
    };
    line('name', request.metadata.name, 'strong');
    line('stage', words, 'span');
    if (request.spec.purpose) {
      line('purpose', request.spec.purpose);
    }
    if (said) {
      line('said', `${said.message} (${said.reason})`);
    }
    if (stage === 'ready') {
      const may = document.createElement('a');
      may.href = `/_foyer/access?${new URLSearchParams({ namespace: request.status.namespace })}`;
      may.textContent = `What you may do in ${request.status.namespace}`;
      li.append(may);
    }
    return li;
  }));
}

// What the connection is doing, in a word or two.
function showConnection(state) {
  const words = {
    connecting: 'Connecting…',
    syncing: 'Catching up…',
    live: 'Live',
    retrying: `Reconnecting in ${Math.ceil((state.retryInMs || 0) / 1000)}s…`,
    terminal: 'Stopped',
    exhausted: 'Disconnected: reload the page to try again',
    closed: '',
  };
  $('live').textContent = words[state.status] ?? state.status;
  $('live').dataset.state = state.status;
}

// asMe is fetch for the live view. That opens itself again when its connection ends, and krm-foyer
// answers as whoever is signed in by then. So this asks who that is, before and after. Signing in
// always makes a new session: if it is the same one of this page's person both times, the answer is
// for them. Nobody, or somebody else, is the end of the live view. Anything else is tried again.
async function asMe(url, init) {
  const before = await session();
  if (!isMe(before)) {
    return new Response(null, { status: 401 });
  }
  const res = await fetch(url, init);
  const after = await session().catch((err) => err);
  if (after.csrfToken === before.csrfToken) {
    return res;
  }
  await res.body?.cancel(); // left open, it would count as one more live view
  if (after instanceof Error || isMe(after)) {
    throw new Error('it is not known who this answer is for');
  }
  return new Response(null, { status: 401 });
}

// connect follows this user's requests with Kubernetes' own list and watch, through /k8s. The
// API server does the filtering, so other people's requests are not sent here. That is for
// convenience and says nothing about access: RBAC lets every requester read them all.
function connect() {
  const mine = `spec.requester=${me.replace(/[\\,=]/g, '\\$&')}`;
  const url = `${apiURL(requests)}?${new URLSearchParams({ fieldSelector: mine })}`;
  connection = connectNativeWatch(url, (event) => applyStreamEvent(store, event), {
    fetch: asMe,
    // asMe asks more than one thing, and all must be answered. So this does not give up after the usual 8 tries:
    // an outage that a live view would have outlasted must not end it for good.
    maxRetries: 1000,
    onError: (code, message, terminal) => {
      if (!terminal) {
        return; // the connection recovers on its own
      }
      if (code === 'UNAUTHENTICATED') {
        unauthenticated(message);
        return;
      }
      say(`The live view stopped: ${message}`, code === 'FORBIDDEN' ? 'refused' : 'error');
    },
  });
  showConnection(connection.state);
  connection.subscribe(showConnection);
  connection.closed.catch((err) => say(`The live view stopped: ${err.message}`, 'error'));
}

// attempt is k8s, with null for a request that got no answer at all.
const attempt = (path, options) => k8s(path, options).catch(() => null);

// ask makes the request. Sending it again is always safe, because the name is chosen here and
// not by the server: Kubernetes stores one object of a name, however often it is sent.
async function ask() {
  const typed = draft.typed();
  const { name, size, purpose } = typed;
  const spec = { requester: me, size, purpose };
  const answer = await attempt(requests, {
    method: 'POST',
    body: { apiVersion: `${group}/v1`, kind: 'EnvironmentRequest', metadata: { name }, spec },
  });
  if (answer?.outcome === 'ok') {
    sent(typed);
    return;
  }
  if (answer?.outcome === 'signed-out') {
    signedOut();
    return;
  }
  if (answer?.reason === 'CSRFProofRequired') {
    say(notDone, 'refused');
    return;
  }
  if (answer && answer.status < 500 && answer.outcome !== 'conflict') {
    // An answer: nothing was stored, and Kubernetes says why.
    say(`Kubernetes did not take the request. It said: “${answer.message}”`, answer.outcome);
    return;
  }

  // Not an answer to whether it was stored. The connection broke, a server failed, or the name
  // is there already, perhaps from this very request sent a moment ago. So look.
  const there = await attempt(`${requests}/${encodeURIComponent(name)}`);
  if (there?.outcome === 'ok') {
    const same = Object.keys(spec).every((k) => (there.object.spec[k] ?? '') === spec[k]);
    if (same) {
      sent(typed);
    } else {
      say(`There is another request named ${name}. Choose another name.`, 'conflict');
    }
  } else if (there?.outcome === 'signed-out') {
    signedOut();
  } else if (there?.outcome === 'missing') {
    // Not there now, which is not the same as never: it can still be on its way.
    say(`The request for ${name} is not there, but may still arrive. What you typed is still here. Ask again: it is never made twice.`, 'unknown');
  } else {
    say(`No answer came, so it is not known whether the request for ${name} arrived. Ask again when you are back online: it is never made twice.`, 'unknown');
  }
}

// sent says what is known now, which is not that there is an environment. The rest arrives
// through the watch. The form is cleared of what was sent, and not of what was typed since.
function sent(typed) {
  if (draft.fields.every((f) => $(f).value === typed[f])) {
    draft.forget();
    $('new-request').reset();
  }
  say(`Your request for ${typed.name} was received. Follow it below.`, 'ok');
}

// signOut offers the choice where krm-foyer records sessions, and signs out here where it does
// not. krm-foyer's own page, /auth/sessions, offers the same: a page of your own can too.
async function signOut(s) {
  if (!s.sessionsRecorded) {
    await leave(logout, '');
    return;
  }
  try {
    const { sessions: { length }, more } = await sessions();
    if (!isMe(await session())) {
      throw new Error('these can be the sessions of somebody else');
    }
    $('elsewhere').textContent = length > 1 || more
      ? `You are signed in ${more ? 'at least ' : ''}${length} times.` : 'You are signed in only here.';
  } catch {
    $('elsewhere').textContent = ''; // the choice stands without it
  }
  $('sign-out').showModal();
}

// leave signs out, with the helper's call for it. An error says that it is not known to be done,
// for an answer can get lost, and never that it is not done.
async function leave(call, where) {
  $('sign-out').close();
  try {
    await call();
    draft.forget();
  } catch (err) {
    say(err.reason === 'CSRFProofRequired' ? notDone
      : `It is not confirmed that you are signed out${where}. Try again in a moment. (${err.message})`, 'error');
  }
}

async function start() {
  $('sign-in').addEventListener('click', () => login());
  $('new-request').addEventListener('input', () => draft.save());
  $('new-request').addEventListener('submit', async (event) => {
    event.preventDefault();
    $('ask').disabled = true; // a second click must not overtake the first
    try {
      await ask();
    } finally {
      $('ask').disabled = false;
    }
  });

  const s = await session();
  if (!s.authenticated) {
    $('signed-out').hidden = false;
    return;
  }
  const whoami = await fetch('/auth/whoami', { cache: 'no-store' });
  if (!whoami.ok) {
    throw new Error(`/auth/whoami answered ${whoami.status}`);
  }
  me = (await whoami.json()).userInfo.username;
  signedIn = s;
  $('who').textContent = s.email;
  $('logout').addEventListener('click', () => signOut(s));
  $('sign-out-here').addEventListener('click', () => leave(logout, ''));
  $('sign-out-everywhere').addEventListener('click', () => leave(logoutEverywhere, ' everywhere'));
  $('stay').addEventListener('click', () => $('sign-out').close());
  $('signed-in-as').hidden = false;
  $('signed-in').hidden = false;
  draft.restore();
  store.subscribe(render);
  connect();
}

start().catch((err) => {
  say(`krm-foyer could not be reached: ${err.message}`, 'error');
  // It answered that it cannot say who is signed in. Its own page can sign out even then.
  $('way-out').hidden = err.status !== 503;
});
