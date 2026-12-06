'use strict';

const assert = require('node:assert/strict');
const test = require('node:test');

const shardMod = import('../scripts/go-test-shard.mjs');

test('parseListedTests keeps Test, Example, and Fuzz entries and ignores benchmarks and summaries', async () => {
  const { parseListedTests } = await shardMod;
  const output = [
    'TestAlpha',
    'TestBeta',
    'BenchmarkHeavy',
    'FuzzHLSRewrite',
    'ExampleUsage',
    'ok  \tmeridian/cmd/meridian\t0.512s',
    '?   \tmeridian/scripts\t[no test files]',
    '',
  ].join('\n');

  assert.deepEqual(parseListedTests(output), [
    'ExampleUsage',
    'FuzzHLSRewrite',
    'TestAlpha',
    'TestBeta',
  ]);
});

test('selectShard forms a complete, disjoint partition across all shards', async () => {
  const { selectShard } = await shardMod;
  const items = Array.from({ length: 139 }, (_, index) => `TestCase_${String(index).padStart(3, '0')}`);
  const total = 8;
  const seen = [];
  for (let shard = 1; shard <= total; shard += 1) {
    const part = selectShard(items, shard, total);
    assert.ok(part.length >= 17 && part.length <= 18, `unexpected shard ${shard} size: ${part.length}`);
    seen.push(...part);
  }
  seen.sort();
  assert.deepEqual(seen, items);
});

test('selectShard handles fewer tests than shards cleanly and rejects invalid bounds', async () => {
  const { selectShard } = await shardMod;
  const items = ['TestA', 'TestB'];
  assert.deepEqual(selectShard(items, 1, 4), ['TestA']);
  assert.deepEqual(selectShard(items, 2, 4), ['TestB']);
  assert.deepEqual(selectShard(items, 3, 4), []);
  assert.deepEqual(selectShard(items, 4, 4), []);

  for (const [shard, total] of [[0, 4], [5, 4], [1, 0], [1.5, 4]]) {
    assert.throws(() => selectShard(items, shard, total), /Invalid shard/);
  }
});

test('buildRunRegex anchors full test names and escapes metacharacters', async () => {
  const { buildRunRegex } = await shardMod;
  assert.equal(buildRunRegex(['TestOne', 'TestTwo']), '^(TestOne|TestTwo)$');
  assert.equal(buildRunRegex(['TestA.B']), '^(TestA\\.B)$');
  assert.throws(() => buildRunRegex([]), /empty/);
});

test('parseCLIArgs validates required flags and timeout format', async () => {
  const { parseCLIArgs } = await shardMod;
  assert.deepEqual(
    parseCLIArgs(['--shard', '3', '--total', '8', '--race', '--timeout', '15m', './cmd/meridian']),
    { shard: 3, total: 8, race: true, timeout: '15m', packages: ['./cmd/meridian'] },
  );
  assert.throws(() => parseCLIArgs(['--shard', '1']), /required/);
  assert.throws(() => parseCLIArgs(['--shard', '1', '--total', '4', '--timeout', 'bad']), /Invalid --timeout/);
  assert.throws(() => parseCLIArgs(['--shard', '1', '--total', '4', '--unknown']), /Unknown flag/);
});
