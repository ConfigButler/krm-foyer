// A test that the types a page gets, assets/foyer.d.ts, are those of the helper, run by
// `node --test` (task test). It measures the helper itself, and has the TypeScript compiler, tsc,
// compare the two: what it exports, the parameters, the options and what k8s answers. What the others
// answer is written out here, as it is in the types: in JavaScript it is anything. A Go test holds
// what krm-foyer itself answers to the types (internal/auth/types_test.go). The compiler is in the ci
// stage of .devcontainer/Dockerfile.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const at = (path) => fileURLToPath(new URL(path, import.meta.url));

// project is a directory with a page's tsconfig.json, as docs/frontend.md has it, and the types
// where that says.
function project(t) {
  const dir = mkdtempSync(join(tmpdir(), 'foyer-types-'));
  t.after(() => rmSync(dir, { recursive: true }));
  const config = JSON.parse(/```json\n(\{[^`]*"\/_foyer\/foyer\.js"[^`]*)```/.exec(readFileSync(at('../../docs/frontend.md'), 'utf8'))[1]);
  Object.assign(config.compilerOptions, {
    strict: true, noEmit: true, target: 'es2022', module: 'esnext', moduleResolution: 'bundler', lib: ['es2022', 'dom', 'dom.iterable'], types: [],
  });
  mkdirSync(join(dir, 'src'));
  copyFileSync(at('./assets/foyer.d.ts'), join(dir, 'src', 'foyer.d.ts'));
  const compile = (options = {}) => {
    writeFileSync(join(dir, 'tsconfig.json'), JSON.stringify({ ...config, compilerOptions: { ...config.compilerOptions, ...options } }));
    try {
      execFileSync('tsc', ['--project', dir, '--pretty', 'false'], { stdio: 'pipe', encoding: 'utf8' });
    } catch (err) {
      assert.fail(err.code === 'ENOENT' ? 'there is no tsc here: it is in the ci stage of .devcontainer/Dockerfile' : err.stdout);
    }
  };
  return { src: join(dir, 'src'), compile };
}

test('a page in TypeScript compiles under strict, with no declarations of its own', (t) => {
  const { src, compile } = project(t);
  copyFileSync(at('./testdata/page.ts'), join(src, 'page.ts'));
  compile();
});

test('the types are those of the helper', async (t) => {
  const { src, compile } = project(t);
  copyFileSync(at('./assets/foyer.js'), join(src, 'helper.js'));
  writeFileSync(join(src, 'config.js'), "export const apiPath = '/k8s/{cluster}';\n");
  writeFileSync(join(src, 'package.json'), '{"type":"module"}');
  const helper = await import(pathToFileURL(join(src, 'helper.js')));

  // Which options a function reads: it takes them out of this.
  const optionsOf = async (call) => {
    const read = new Set();
    await call(new Proxy({}, { get: (_, name) => { read.add(name); return name === 'cluster' ? 'one' : undefined; } }));
    return [...read];
  };
  // Every answer that k8s can get.
  let answer;
  globalThis.fetch = async () => answer;
  const outcomes = new Set();
  const members = new Map();
  for (let status = 200; status < 600; status++) {
    for (const headers of [{}, { 'Krm-Foyer-Interruption': 'Unauthorized' }]) {
      answer = new Response(null, { status, headers });
      const got = await helper.k8s('/api', { cluster: 'one' });
      outcomes.add(got.outcome);
      Object.entries(got).forEach(([name, value]) => members.set(name, typeof value));
    }
  }
  answer = new Response(null, { status: 204 });
  const union = (names) => [...names].map((name) => JSON.stringify(name)).join(' | ');
  const upTo = (n) => [...Array(n + 1).keys()].join(' | ');
  const functions = Object.keys(helper);
  const answers = {
    session: 'Promise<types.SignedIn | types.SignedOut>', requireSession: 'Promise<types.SignedIn>', login: 'void', loginURL: 'string',
    sessions: 'Promise<types.OpenSessions>', logout: 'Promise<{ confirmed: boolean }>', logoutEverywhere: 'Promise<{ confirmed: boolean }>',
    change: 'Promise<Response>', fetchAsMe: 'Promise<Response>', apiURL: 'string', k8s: 'Promise<types.Answer>',
  };
  assert.ok(functions.every((name) => typeof helper[name] === 'function'), 'an export that is no function: compare it here too');

  writeFileSync(join(src, 'agree.ts'), `
    import * as types from '/_foyer/foyer.js';
    import * as helper from './helper.js';
    type Same<A, B> = (<T>() => T extends A ? 1 : 2) extends (<T>() => T extends B ? 1 : 2) ? true : false;
    type All<F extends (...args: never) => unknown> = Required<Parameters<F>>['length'];

    export const exported: Same<keyof typeof types, ${union(functions)}> = true;
    export const outcomes: Same<types.Outcome, ${union(outcomes)}> = true;
    export const ofAnswers: Same<types.Answer['outcome'], types.Outcome> = true;
    export const answer: Same<keyof types.Answer, ${union(members.keys())}> = true;
    export const status: Same<types.Answer['status'], ${members.get('status')}> = true;
    export const reason: Same<types.Answer['reason'], ${members.get('reason')}> = true;
    export const message: Same<types.Answer['message'], ${members.get('message')}> = true;
    export const succeeded: Same<Extract<types.Answer<'asked for'>, { outcome: 'ok' }>['object'], 'asked for' | null> = true;
    export const failed: Same<Exclude<types.Answer<'asked for'>, { outcome: 'ok' }>['object'], unknown> = true;
    export const optionsOfK8s: Same<keyof types.K8sOptions, ${union(await optionsOf((o) => helper.k8s('/api', o)))}> = true;
    export const optionsOfApiURL: Same<keyof NonNullable<Parameters<typeof types.apiURL>[1]>, ${union(await optionsOf((o) => helper.apiURL('/api', o)))}> = true;
    ${functions.map((name) => `
    export const answers_${name}: Same<ReturnType<typeof types.${name}>, ${answers[name]}> = true;
    export const all_${name}: Same<All<typeof types.${name}>, All<typeof helper.${name}>> = true;
    export const fits_${name}: typeof types.${name} = helper.${name};
    export const least_${name}: Same<Extract<Parameters<typeof types.${name}>['length'], ${upTo(helper[name].length)}>, ${helper[name].length}> = true;`).join('')}
  `);
  compile({ allowJs: true, checkJs: false });
});
