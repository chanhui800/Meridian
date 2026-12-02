import { pathToFileURL } from 'node:url';

const workflows = ['ci.yml', 'codeql.yml'];

// Never substitute a PR run or another commit's green result for main's run.
export function latestMainRun(runs, workflow, sha) {
  return runs.filter(run => run.head_sha === sha && run.head_branch === 'main'
    && run.event === 'push' && run.path === `.github/workflows/${workflow}`)
    .sort((a, b) => (b.run_number - a.run_number) || ((b.run_attempt ?? 1) - (a.run_attempt ?? 1)))[0];
}

async function readRuns({ repo, sha, workflow, token, fetchImpl, signal }) {
  const runs = [];
  for (let page = 1; page <= 100; page++) {
    const url = new URL(`https://api.github.com/repos/${repo}/actions/workflows/${workflow}/runs`);
    url.search = new URLSearchParams({ head_sha: sha, branch: 'main', event: 'push', per_page: '100', page: String(page) });
    const response = await fetchImpl(url, {
      headers: { Accept: 'application/vnd.github+json', Authorization: `Bearer ${token}`, 'X-GitHub-Api-Version': '2022-11-28' },
      redirect: 'error', signal,
    });
    if (!response.ok) throw new Error(`Cannot verify ${workflow}: HTTP ${response.status}`);
    const body = await response.json();
    if (!Array.isArray(body.workflow_runs)) throw new Error(`Invalid ${workflow} run list`);
    runs.push(...body.workflow_runs);
    if (body.workflow_runs.length < 100) return runs;
  }
  throw new Error(`Too many ${workflow} runs to verify`);
}

export async function waitForReleaseCI({ repo, sha, token, fetchImpl = fetch,
  now = Date.now, sleep = milliseconds => new Promise(resolve => setTimeout(resolve, milliseconds)),
  timeoutMs = 45 * 60 * 1000, log = console.log }) {
  if (!/^[\w.-]+\/[\w.-]+$/.test(repo ?? '') || !/^[a-f0-9]{40}$/.test(sha ?? '') || !token) {
    throw new Error('Repository, exact commit SHA and GitHub token are required');
  }
  const deadline = now() + timeoutMs;
  let lastPending = '';
  while (now() < deadline) {
    const pending = [];
    for (const workflow of workflows) {
      const remaining = deadline - now();
      if (remaining <= 0) throw new Error('Timed out waiting for exact main CI and CodeQL runs');
      const runs = await readRuns({ repo, sha, workflow, token, fetchImpl,
        signal: AbortSignal.timeout(Math.min(30000, remaining)) });
      const run = latestMainRun(runs, workflow, sha);
      if (!run || run.status !== 'completed') pending.push(workflow);
      else if (run.conclusion !== 'success') throw new Error(`${workflow} did not pass for the release commit (${run.conclusion})`);
    }
    if (pending.length === 0) { log('Exact main CI and CodeQL runs passed.'); return; }
    const state = pending.join(', ');
    if (state !== lastPending) { log(`Waiting for exact main runs: ${state}`); lastPending = state; }
    await sleep(Math.max(0, Math.min(15000, deadline - now())));
  }
  throw new Error('Timed out waiting for exact main CI and CodeQL runs');
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    await waitForReleaseCI({ repo: process.argv[2], sha: process.argv[3], token: process.env.GH_TOKEN });
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
