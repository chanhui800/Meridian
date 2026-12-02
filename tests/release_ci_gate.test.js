'use strict';

const assert = require('node:assert/strict');
const test = require('node:test');
const gate = import('../scripts/release-ci-gate.mjs');
const sha = 'a'.repeat(40);
const oldSHA = 'b'.repeat(40);
const run = (workflow, overrides = {}) => ({ head_sha: sha, head_branch: 'main', event: 'push',
  path: `.github/workflows/${workflow}`, run_number: 1, run_attempt: 1,
  status: 'completed', conclusion: 'success', ...overrides });

function options(reply) {
  let time = 0;
  return { repo: 'example/project', sha, token: 'fixture-token', log() {}, now: () => time,
    sleep: async ms => { time += ms; }, timeoutMs: 30000,
    fetchImpl: async (url, request) => {
      assert.equal(url.searchParams.get('head_sha'), sha);
      assert.equal(request.redirect, 'error');
      const workflow = url.pathname.includes('/ci.yml/') ? 'ci.yml' : 'codeql.yml';
      return { ok: true, json: async () => ({ workflow_runs: reply(workflow, time, url) }) };
    } };
}

test('release waits for both exact main gates, including a newer rerun', async () => {
  const { waitForReleaseCI } = await gate;
  const config = options((workflow, time) => [run(workflow, time === 0
    ? { status: 'in_progress', conclusion: null, run_attempt: 2 } : { run_attempt: 2 }), run(workflow)]);
  await waitForReleaseCI(config);
  assert.equal(config.now(), 15000);
});

test('old commit, PR, wrong branch, and other workflow cannot authorize a release', async () => {
  const { waitForReleaseCI } = await gate;
  for (const overrides of [{ head_sha: oldSHA }, { event: 'pull_request' }, { head_branch: 'feature' }, { path: '.github/workflows/other.yml' }]) {
    await assert.rejects(waitForReleaseCI(options(workflow => [run(workflow, overrides)])), /Timed out/);
  }
});

test('failed, cancelled, skipped and newer failed runs fail closed', async () => {
  const { waitForReleaseCI } = await gate;
  for (const conclusion of ['failure', 'cancelled', 'skipped', 'timed_out', 'neutral', null]) {
    await assert.rejects(waitForReleaseCI(options(workflow => [run(workflow), run(workflow, { run_number: 2, conclusion })])), /did not pass/);
  }
});

test('missing runs time out and API failures cannot be mistaken for success', async () => {
  const { waitForReleaseCI } = await gate;
  await assert.rejects(waitForReleaseCI(options(() => [])), /Timed out/);
  for (const fetchImpl of [
    async () => ({ ok: false, status: 403 }),
    async () => { throw new Error('fixture network failure'); },
    async () => ({ ok: true, json: async () => ({}) }),
    async () => ({ ok: true, json: async () => { throw new Error('invalid JSON'); } }),
  ]) await assert.rejects(waitForReleaseCI({ ...options(() => []), fetchImpl }));
  await assert.rejects(waitForReleaseCI({ ...options(() => []), token: '' }), /required/);
});

test('run selection scans subsequent pages before trusting an older success', async () => {
  const { waitForReleaseCI } = await gate;
  const config = options((workflow, _time, url) => url.searchParams.get('page') === '1'
    ? Array.from({ length: 100 }, () => run(workflow)) : [run(workflow, { run_number: 2, conclusion: 'failure' })]);
  await assert.rejects(waitForReleaseCI(config), /did not pass/);
});
