// A page in TypeScript, as an application has it: foyer.types.test.js compiles it as
// docs/frontend.md says, under strict, and nothing runs it. Above what must not compile stands
// "@ts-expect-error", which is an error itself when the line below it does compile.

import { apiURL, change, fetchAsMe, k8s, login, loginURL, logout, logoutEverywhere, requireSession, session, sessions } from '/_foyer/foyer.js';
import type { Answer, FoyerError, Outcome, Session } from '/_foyer/foyer.js';

interface Note { metadata: { name: string }; spec: { text: string } }
interface List<T> { items: T[] }

// A switch over the outcomes, each handled: one that is added is an error here.
export function explain(outcome: Outcome): string {
  switch (outcome) {
    case 'ok': return 'Done.';
    case 'signed-out': return 'You are signed out.';
    case 'not-known-here': return 'This cluster does not accept your login.';
    case 'refused': return 'Refused.';
    case 'missing': return 'It is not there.';
    case 'conflict': return 'It has changed.';
    case 'invalid': return 'Kubernetes did not accept it.';
    case 'error': return 'Something went wrong.';
  }
}

// One that misses an outcome, which is what the types are for.
// @ts-expect-error
export function forgets(outcome: Exclude<Outcome, 'x'>): string {
  switch (outcome) {
    case 'ok': return 'Done.';
    case 'signed-out': return 'You are signed out.';
    case 'refused': case 'missing': case 'conflict': case 'invalid': case 'error': return 'No.';
  }
}

export async function notes(namespace: string): Promise<string[]> {
  const path = `/api/v1/namespaces/${encodeURIComponent(namespace)}/notes`;
  const answer: Answer<List<Note>> = await k8s<List<Note>>(path, { accept: 'application/json', cluster: 'team-a', auditID: crypto.randomUUID() });
  if (answer.outcome !== 'ok') {
    // @ts-expect-error: after a refusal it is a Status, or anything
    answer.object?.items;
    throw new Error(`${explain(answer.outcome)} ${answer.status} ${answer.reason} ${answer.message}`);
  }
  // @ts-expect-error: null, when the answer was not JSON
  answer.object.items;
  return answer.object?.items.map((note) => note.spec.text) ?? [];
}

export async function save(name: string, text: string): Promise<Outcome> {
  const { outcome } = await k8s(`/api/v1/notes/${name}`, { method: 'PATCH', contentType: 'application/merge-patch+json', body: { spec: { text } } });
  // @ts-expect-error: not an outcome
  if (outcome === 'signed out') return 'error';
  // @ts-expect-error: not an option
  await k8s('/api', { contenttype: 'text/plain' });
  return outcome;
}

export async function vote(vote: FormData): Promise<boolean> {
  const res = await change(new URL('/public/vote', location.href), { method: 'POST', body: vote, headers: [['X-Of', 'page']] });
  // @ts-expect-error: a stream cannot be sent again
  await change('/public/vote', { method: 'POST', body: new Blob(['x']).stream() });
  // @ts-expect-error: nor is the mode the page's
  await change('/public/vote', { method: 'POST', mode: 'cors' });
  // @ts-expect-error: nor is a Request one URL
  await change(new Request('/public/vote'));
  const request = new Request('/public/vote');
  // @ts-expect-error: nor what to send, as its members are not its own
  await change('/public/vote', request);
  return res.ok;
}

export function show(s: Session): string {
  // @ts-expect-error: nobody may be signed in
  s.subject;
  return s.authenticated ? `${s.email ?? s.subject} ${s.displayName} ${s.groups.join()} ${s.connector ?? ''} until ${new Date(s.expiresAt)}` : 'nobody';
}

// What krm-stream's client takes.
export const live: { fetch?: typeof globalThis.fetch; maxRetries: number } = { fetch: fetchAsMe, maxRetries: 1000 };

export async function start(): Promise<void> {
  const me = await requireSession();
  const again = await session();
  if (!again.authenticated || again.subject !== me.subject) {
    login(location.pathname, { connector_id: 'audience' });
    return;
  }
  document.querySelector('a')!.href = loginURL('/') + apiURL('/api', { cluster: 'team-a' });
  if (me.sessionsRecorded) {
    const { sessions: open, more } = await sessions();
    console.log(open.filter((s) => !s.current).map((s) => `${s.device} ${s.signedInAt} ${s.lastUsedAt} ${s.endsAt}`), more);
  }
  try {
    const { confirmed } = me.sessionsRecorded ? await logoutEverywhere('/bye') : await logout();
    console.log(confirmed);
  } catch (err) {
    console.log((err as FoyerError).status, (err as FoyerError).reason);
  }
}
