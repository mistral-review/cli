import { test, expect } from '@playwright/test';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { readRuntime } from '../scripts/prepare.mjs';

test('release-equivalent archive installs and runs the exact native binary', () => {
  const runtime = readRuntime();
  expect(fs.existsSync(runtime.releaseArchive)).toBe(true);
  expect(fs.existsSync(runtime.binary)).toBe(true);
  expect(runtime.binary.startsWith(`${runtime.installDir}${path.sep}`)).toBe(true);
  const archive = fs.readFileSync(runtime.releaseArchive);
  const checksums = fs.readFileSync(path.join(runtime.releaseDir, 'checksums.txt'), 'utf8');
  const checksumLine = checksums.split(/\r?\n/).find((line) => line.trim().endsWith(`  ${runtime.asset}`) || line.trim().endsWith(` *${runtime.asset}`));
  expect(checksumLine, `checksum entry for ${runtime.asset}`).toBeDefined();
  const expected = checksumLine.trim().split(/\s+/)[0];
  expect(createHash('sha256').update(archive).digest('hex')).toBe(expected);
  const result = spawnSync(runtime.binary, ['version'], {
    encoding: 'utf8',
    env: { PATH: process.env.PATH ?? '', HOME: runtime.workRoot, NO_COLOR: '1' },
    timeout: 30_000
  });
  expect(result.status).toBe(0);
  expect(result.stdout).toContain(`mistral-review ${runtime.version}`);

  if (runtime.releaseEquivalent) {
    const distDir = path.isAbsolute(process.env.E2E_RELEASE_DIR) ? process.env.E2E_RELEASE_DIR : path.resolve(runtime.repoRoot, process.env.E2E_RELEASE_DIR);
    const assets = [
      `mistral-review_${runtime.version}_darwin_amd64.tar.gz`,
      `mistral-review_${runtime.version}_darwin_arm64.tar.gz`,
      `mistral-review_${runtime.version}_linux_amd64.tar.gz`,
      `mistral-review_${runtime.version}_linux_arm64.tar.gz`,
      `mistral-review_${runtime.version}_windows_amd64.zip`,
      `mistral-review_${runtime.version}_windows_arm64.zip`,
      'checksums.txt'
    ];
    for (const asset of assets) expect(fs.existsSync(path.join(distDir, asset)), asset).toBe(true);
  }
});
