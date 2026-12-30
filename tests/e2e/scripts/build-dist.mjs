import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { tarGz, zip } from './archives.mjs';
import { e2eRoot, localVersion, repoRoot } from './prepare.mjs';

const pairs = [
  ['darwin', 'amd64'], ['darwin', 'arm64'],
  ['linux', 'amd64'], ['linux', 'arm64'],
  ['windows', 'amd64'], ['windows', 'arm64']
];
const outputDir = path.join(e2eRoot, 'dist');
fs.rmSync(outputDir, { recursive: true, force: true });
fs.mkdirSync(outputDir, { recursive: true, mode: 0o700 });

const sharedFiles = [
  { name: 'LICENSE', data: fs.readFileSync(path.join(repoRoot, 'LICENSE')) },
  { name: 'README.md', data: fs.readFileSync(path.join(repoRoot, 'README.md')) },
  { name: 'skill/SKILL.md', data: fs.readFileSync(path.join(repoRoot, 'skill', 'SKILL.md')) }
];
for (const entry of fs.readdirSync(path.join(repoRoot, 'docs'), { withFileTypes: true })) {
  if (entry.isFile()) sharedFiles.push({ name: `docs/${entry.name}`, data: fs.readFileSync(path.join(repoRoot, 'docs', entry.name)) });
}

const checksums = [];
for (const [goos, goarch] of pairs) {
  const binaryName = goos === 'windows' ? 'mistral-review.exe' : 'mistral-review';
  const buildDir = path.join(outputDir, `.build-${goos}-${goarch}`);
  fs.mkdirSync(buildDir, { recursive: true, mode: 0o700 });
  const binary = path.join(buildDir, binaryName);
  const result = spawnSync('go', [
    'build', '-trimpath',
    '-ldflags', `-X github.com/mistral-review/cli/internal/cli.Version=${localVersion}`,
    '-o', binary, './cmd/mistral-review'
  ], {
    cwd: repoRoot,
    env: { ...process.env, GOOS: goos, GOARCH: goarch, CGO_ENABLED: '0' },
    encoding: 'utf8',
    timeout: 120_000,
    maxBuffer: 8 * 1024 * 1024
  });
  if (result.error || result.status !== 0) {
    throw new Error(`go build for ${goos}/${goarch} failed: ${result.error?.message ?? result.status}\n${result.stdout ?? ''}${result.stderr ?? ''}`);
  }
  const extension = goos === 'windows' ? 'zip' : 'tar.gz';
  const asset = `mistral-review_${localVersion}_${goos}_${goarch}.${extension}`;
  const files = [{ name: binaryName, data: fs.readFileSync(binary), mode: 0o755 }, ...sharedFiles];
  const archive = goos === 'windows' ? zip(files) : tarGz(files);
  fs.writeFileSync(path.join(outputDir, asset), archive, { mode: 0o600 });
  checksums.push(`${createHash('sha256').update(archive).digest('hex')}  ${asset}`);
  fs.rmSync(buildDir, { recursive: true, force: true });
}
fs.writeFileSync(path.join(outputDir, 'checksums.txt'), `${checksums.join('\n')}\n`, { mode: 0o600 });
console.log(outputDir);
