// What a filter in the browser means, against the server's reading of it.
//
// The browser filters a second time (matchesFilter) over the rows the server
// sent, so the two must agree, or a row the server kept vanishes from the view
// or one it dropped appears. The server side is pinned in Go
// (server/date_time_test.go); this is the same table for the browser.
//
// The cases are a due date with a time of day, "2026-12-14T14:30": a filter
// names days, so "is the 14th" has to find the call at 14:30 and a range that
// ends on the 14th has to keep it.
import assert from 'node:assert/strict';
import { build } from 'esbuild';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const tmp = mkdtempSync(join(tmpdir(), 'salt-filters-'));
try {
  const outfile = join(tmp, 'filters.mjs');
  await build({
    entryPoints: [fileURLToPath(new URL('../src/collectionFilters.ts', import.meta.url))],
    bundle: true,
    format: 'esm',
    outfile,
  });
  const { matchesFilter } = await import(pathToFileURL(outfile).href);

  const rows = {
    'Call Acme': '2026-12-14T14:30',
    'Write to Northwind': '2026-12-14',
    'Visit Globex': '2026-12-15T09:00',
    'Late note': '2026-12-13T23:59',
    'Summer call': '2026-07-14T14:30',
  };
  const kept = (f) =>
    Object.entries(rows)
      .filter(([, due]) => matchesFilter({ props: { due } }, { property: 'due', ...f }, true))
      .map(([title]) => title)
      .sort();
  const cases = [
    ['is the 14th', { op: 'is', value: '2026-12-14' }, ['Call Acme', 'Write to Northwind']],
    ['is not the 14th', { op: 'is_not', value: '2026-12-14' }, ['Late note', 'Summer call', 'Visit Globex']],
    ['a range ending on the 14th', { op: 'between', value: '2026-12-10', value2: '2026-12-14' }, ['Call Acme', 'Late note', 'Write to Northwind']],
    ['after the 14th', { op: 'gt', value: '2026-12-14' }, ['Visit Globex']],
    ['before the 14th', { op: 'lt', value: '2026-12-14' }, ['Late note', 'Summer call']],
    // A filter that names a moment compares moments.
    ['after noon on the 14th', { op: 'gt', value: '2026-12-14T12:00' }, ['Call Acme', 'Visit Globex']],
    // Contains searches the text, time included.
    ['contains 14:30', { op: 'contains', value: '14:30' }, ['Call Acme', 'Summer call']],
  ];
  let failed = 0;
  for (const [name, f, want] of cases) {
    try {
      assert.deepEqual(kept(f), want);
    } catch {
      failed++;
      console.error(`  FAIL ${name}: kept ${JSON.stringify(kept(f))}, want ${JSON.stringify(want)}`);
    }
  }
  // Not a date property: text compares whole, as it always did.
  assert.equal(matchesFilter({ props: { t: '2026-12-14T14:30' } }, { property: 't', op: 'is', value: '2026-12-14' }, false), false);
  if (failed) {
    console.error(`  filters: ${failed} of ${cases.length} failed`);
    process.exit(1);
  }
  console.log(`  filters: ${cases.length} passed, 0 failed`);
} finally {
  rmSync(tmp, { recursive: true, force: true });
}
