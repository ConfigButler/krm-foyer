// A test of what an example does when somebody else signs in, run by `node --test` (task test): it
// runs a function of the page itself, and decides in which order things happen. The rest of the
// pages is tested in Chromium (test/e2e), and the helper they use in internal/pages.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

// from is function name of the example's page, made with what it uses of the rest.
function from(example, name, uses) {
  const page = readFileSync(new URL(`./${example}/web/app.js`, import.meta.url), 'utf8');
  const parts = [/^const isMe = .*\n/m, new RegExp(`^async function ${name}\\([\\s\\S]*?\\n}\\n`, 'm')].map((re) => re.exec(page)[0]);
  return new Function(...Object.keys(uses), `${parts.join('')} return ${name};`)(...Object.values(uses));
}

const alice = { authenticated: true, issuer: 'https://issuer.example', subject: 'alice', csrfToken: 'a1' };
const again = { ...alice, csrfToken: 'a2' };
const bob = { ...alice, subject: 'bob', csrfToken: 'b1' };
const nobody = { authenticated: false };

test('environments: the sign-out dialog counts the sessions of nobody else', async () => {
  for (const [who, list, want] of [
    [alice, { sessions: [1, 2], more: false }, 'You are signed in 2 times.'],
    [again, { sessions: [1], more: false }, 'You are signed in only here.'],
    [alice, { sessions: [1, 2], more: true }, 'You are signed in at least 2 times.'],
    [bob, { sessions: [1, 2, 3], more: false }, ''],
    [nobody, { sessions: [1, 2, 3], more: false }, ''],
  ]) {
    const elements = { elsewhere: { textContent: 'of before' }, 'sign-out': { showModal() { this.shown = true; } } };
    const signOut = from('environments', 'signOut', {
      $: (id) => elements[id], sessions: async () => list, session: async () => who, signedIn: alice, leave: assert.fail, logout: assert.fail,
    });
    await signOut({ sessionsRecorded: true });
    assert.equal(elements.elsewhere.textContent, want);
    assert.equal(elements['sign-out'].shown, true);
  }
});
