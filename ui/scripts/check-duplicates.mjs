// Fails on copy-pasted code that is not already listed in .jscpd-baseline.json, and on a listed clone that is gone,
// so the list only shrinks. jscpd's own threshold is a percentage and lets a new clone through while the total stays
// under it; its baseline catches a new clone but keeps a removed one listed, so this script adds that half.
//
//   node scripts/check-duplicates.mjs           check (CI runs this)
//   node scripts/check-duplicates.mjs --update  rewrite the baseline from the code as it is, then commit it
//
// What is scanned, and the smallest clone that counts, is in .jscpd.json. Run from the directory that holds it.
// A clone is 50 tokens and 5 lines or more. Below 50 the hits are mostly the shared attributes of the SVG icons, the
// inline style of a text input and the fetch-and-check-status lines of each API call; from 50 they are copied table
// columns, chart code and whole API calls. The fingerprints in the baseline come from the fragment's code, not its
// file or line, so moving code keeps them; a new jscpd version may compute them differently, which is why its
// version is pinned exactly.
import { copyFileSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { isDeepStrictEqual } from 'node:util';
import { runJscpd } from 'jscpd';

const baseline = '.jscpd-baseline.json';
const quiet = ['--no-tips', '--no-colors'];

function jscpd(args, options = { stdio: 'inherit' }) {
  const result = runJscpd([...quiet, ...args, '.'], options);
  if (result.error) throw result.error;
  return result.status ?? 1;
}

function fingerprints(file) {
  return JSON.parse(readFileSync(file, 'utf8')).fingerprints;
}

if (process.argv.includes('--update')) {
  process.exit(jscpd(['--silent', '--baseline', baseline, '--update-baseline']));
}

// A new clone, or one more copy of a listed one: jscpd prints where it is and exits non-zero. An empty scan fails too
// (failOnEmpty in the config), so a wrong pattern cannot pass by checking nothing.
const status = jscpd(['--baseline', baseline, '--fail-on-new-clones=0']);
if (status !== 0) process.exit(status);

// The baseline jscpd would write now, on a copy, so the committed file is never changed by a check. The exit code is
// set rather than exited with, so the copy is always removed.
const dir = mkdtempSync(path.join(tmpdir(), 'jscpd-'));
try {
  const now = path.join(dir, baseline);
  copyFileSync(baseline, now);
  const rewritten = jscpd(['--silent', '--baseline', now, '--update-baseline'], { stdio: 'ignore' });
  if (rewritten !== 0) {
    process.exitCode = rewritten;
  } else if (!isDeepStrictEqual(fingerprints(now), fingerprints(baseline))) {
    console.error(
      `A clone listed in ${baseline} is gone. Run \`npm run duplicates -- --update\` and commit the smaller baseline.`,
    );
    process.exitCode = 1;
  }
} finally {
  rmSync(dir, { recursive: true, force: true });
}
