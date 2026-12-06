import { execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';

const TEST_LINE_RE = /^(Test|Example|Fuzz)\S*$/;

function compareASCII(a, b) {
  return a < b ? -1 : a > b ? 1 : 0;
}

export function escapeRegex(value) {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

export function parseListedTests(output) {
  const names = new Set();
  for (const rawLine of String(output ?? '').split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line || line.startsWith('ok\t') || line.startsWith('ok ') || line.startsWith('?\t') || line.startsWith('? ')) {
      continue;
    }
    if (TEST_LINE_RE.test(line)) {
      names.add(line);
    }
  }
  return Array.from(names).sort(compareASCII);
}

export function selectShard(items, shard, total) {
  if (!Number.isInteger(shard) || !Number.isInteger(total) || total < 1 || shard < 1 || shard > total) {
    throw new Error(`Invalid shard specification: shard=${shard}, total=${total}`);
  }
  const sorted = [...items].sort(compareASCII);
  const selected = [];
  for (let index = 0; index < sorted.length; index += 1) {
    if ((index % total) === (shard - 1)) {
      selected.push(sorted[index]);
    }
  }
  return selected;
}

export function buildRunRegex(names) {
  if (!Array.isArray(names) || names.length === 0) {
    throw new Error('Cannot build -run regex from an empty test list');
  }
  return `^(${names.map(escapeRegex).join('|')})$`;
}

export function parseCLIArgs(argv) {
  let shard = null;
  let total = null;
  let race = false;
  let timeout = '15m';
  const packages = [];
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === '--shard') {
      shard = Number.parseInt(argv[++i] ?? '', 10);
    } else if (arg === '--total') {
      total = Number.parseInt(argv[++i] ?? '', 10);
    } else if (arg === '--race') {
      race = true;
    } else if (arg === '--timeout') {
      timeout = argv[++i] ?? '';
    } else if (arg === '--') {
      packages.push(...argv.slice(i + 1));
      break;
    } else if (arg.startsWith('-')) {
      throw new Error(`Unknown flag: ${arg}`);
    } else {
      packages.push(arg);
    }
  }
  if (!Number.isInteger(shard) || !Number.isInteger(total) || total < 1 || shard < 1 || shard > total) {
    throw new Error('Both --shard (1..N) and --total (N >= 1) are required integers');
  }
  if (!/^[0-9]+(ns|us|µs|ms|s|m|h)$/.test(timeout)) {
    throw new Error(`Invalid --timeout duration: ${timeout}`);
  }
  return { shard, total, race, timeout, packages: packages.length > 0 ? packages : ['./...'] };
}

function listPackagesWithTests(packagePatterns) {
  const raw = execFileSync(
    'go',
    ['list', '-f', '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}', ...packagePatterns],
    { encoding: 'utf8', maxBuffer: 16 * 1024 * 1024 },
  );
  return raw
    .split(/\r?\n/)
    .map(line => line.trim())
    .filter(Boolean)
    .sort(compareASCII);
}

function listPackageTests(pkg) {
  const raw = execFileSync(
    'go',
    ['test', '-list', '.', pkg],
    { encoding: 'utf8', maxBuffer: 16 * 1024 * 1024 },
  );
  return parseListedTests(raw);
}

export function runShard({ shard, total, race, timeout, packages }) {
  const testPackages = listPackagesWithTests(packages);
  if (testPackages.length === 0) {
    throw new Error(`No test packages found for patterns: ${packages.join(' ')}`);
  }

  let totalDiscovered = 0;
  let totalSelected = 0;
  for (const pkg of testPackages) {
    const tests = listPackageTests(pkg);
    totalDiscovered += tests.length;
    if (tests.length === 0) {
      continue;
    }
    const chosen = selectShard(tests, shard, total);
    if (chosen.length === 0) {
      console.log(`[shard ${shard}/${total}] ${pkg}: 0/${tests.length} tests assigned, skipping`);
      continue;
    }
    totalSelected += chosen.length;
    console.log(`[shard ${shard}/${total}] ${pkg}: running ${chosen.length}/${tests.length} tests`);
    const goArgs = ['test'];
    if (race) {
      goArgs.push('-race');
    }
    goArgs.push(`-timeout=${timeout}`, `-run=${buildRunRegex(chosen)}`, pkg);
    execFileSync('go', goArgs, { stdio: 'inherit' });
  }

  if (totalDiscovered === 0) {
    throw new Error('Zero runnable Go tests discovered across all packages');
  }
  console.log(`[shard ${shard}/${total}] completed (${totalSelected}/${totalDiscovered} tests executed)`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    runShard(parseCLIArgs(process.argv.slice(2)));
  } catch (error) {
    if (error && typeof error.status === 'number' && error.status !== 0) {
      process.exitCode = error.status;
    } else {
      console.error(error?.message ?? String(error));
      process.exitCode = 1;
    }
  }
}
