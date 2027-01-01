// Tests of what the examples do when somebody else signs in, run by `node --test` (task test): each
// runs a function of the page itself, and decides in which order things happen. The rest of the
// pages is tested in Chromium (test/e2e).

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
const elsewhere = { ...alice, issuer: 'https://other.example', csrfToken: 'o1' };
const nobody = { authenticated: false };

// The browser is signed in as before when the live view asks for its answer, as during when that is
// given, and as after when it is there.
for (const example of ['hello', 'environments']) {
  test(`${example}: an answer is for this page only if the same session of its person had it all along`, async () => {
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
      let now = before;
      let open = 0;
      const fetch = async () => {
        now = after;
        open++;
        return new Response(new ReadableStream({ cancel() { open--; } }), { headers: { Of: during.subject ?? '' } });
      };
      const session = async () => now ?? Promise.reject(new Error('/auth/session answered 503'));
      const got = await from(example, 'asMe', { fetch, session, signedIn: alice })('/stream', {}).catch(() => 'again');
      assert.equal(got.status ?? got, want, what);
      assert.equal(open, want === 200 ? 1 : 0, `${what}: an answer that is not used stays open`);
      if (want === 200) {
        assert.equal(got.headers.get('Of'), 'alice', what);
      }
    }
  });
}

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
