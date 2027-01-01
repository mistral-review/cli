import { spawn, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { tarGz, zip } from './archives.mjs';

export const e2eRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
export const repoRoot = path.resolve(e2eRoot, '..', '..');
export const workRoot = path.join(e2eRoot, '.e2e');
export const runtimePath = path.join(workRoot, 'runtime.json');
export const localVersion = '9.9.9';

export function platformInfo() {
  const goos = process.platform === 'darwin' ? 'darwin' : process.platform === 'linux' ? 'linux' : process.platform === 'win32' ? 'windows' : null;
  const goarch = process.arch === 'x64' ? 'amd64' : process.arch === 'arm64' ? 'arm64' : null;
  if (!goos || !goarch) throw new Error(`unsupported e2e platform: ${process.platform}/${process.arch}`);
  return { goos, goarch, extension: goos === 'windows' ? 'zip' : 'tar.gz', binaryName: goos === 'windows' ? 'mistral-review.exe' : 'mistral-review', stubName: goos === 'windows' ? 'mistral.exe' : 'mistral' };
}

export function assertExpectedTarget(info, expectedTarget = process.env.E2E_EXPECTED_TARGET) {
  const actualTarget = `${info.goos}_${info.goarch}`;
  if (expectedTarget !== undefined && expectedTarget !== actualTarget) {
    throw new Error(`E2E_EXPECTED_TARGET '${expectedTarget}' does not match the Node runtime target '${actualTarget}' (${process.platform}/${process.arch}); refusing to select a substitute release archive`);
  }
  return actualTarget;
}

function safeOutput(result) {
  return `${result.stdout ?? ''}${result.stderr ?? ''}`.replace(/-----BEGIN [^-]+PRIVATE KEY-----[\s\S]*?-----END [^-]+PRIVATE KEY-----/g, '[redacted private key]');
}

function run(command, args, options = {}) {
  const result = spawnSync(command, args, {
    cwd: options.cwd ?? repoRoot,
    env: options.env ?? process.env,
    encoding: 'utf8',
    timeout: options.timeout ?? 120_000,
    maxBuffer: 16 * 1024 * 1024
  });
  if (result.error || result.status !== 0) {
    throw new Error(`${command} ${args.join(' ')} failed (${result.error?.message ?? `exit ${result.status}`}):\n${safeOutput(result)}`);
  }
  return result;
}

function runAsync(command, args, options = {}) {
  return new Promise((resolve, reject) => {
    const child = spawn(command, args, {
      cwd: options.cwd ?? repoRoot,
      env: options.env ?? process.env,
      stdio: ['ignore', 'pipe', 'pipe']
    });
    let stdout = '';
    let stderr = '';
    const append = (current, chunk) => `${current}${chunk}`.slice(0, 4 * 1024 * 1024);
    child.stdout.setEncoding('utf8');
    child.stderr.setEncoding('utf8');
    child.stdout.on('data', (chunk) => { stdout = append(stdout, chunk); });
    child.stderr.on('data', (chunk) => { stderr = append(stderr, chunk); });
    const timer = setTimeout(() => child.kill('SIGKILL'), options.timeout ?? 120_000);
    child.once('error', (error) => {
      clearTimeout(timer);
      reject(error);
    });
    child.once('close', (status, signal) => {
      clearTimeout(timer);
      const result = { status, signal, stdout, stderr };
      if (status !== 0) {
        reject(new Error(`${command} ${args.join(' ')} failed (exit ${status}, signal ${signal}):\n${safeOutput(result)}`));
        return;
      }
      resolve(result);
    });
  });
}

function sha256(data) {
  return createHash('sha256').update(data).digest('hex');
}

function writeChecksum(releaseDir, asset, data) {
  fs.writeFileSync(path.join(releaseDir, 'checksums.txt'), `${sha256(data)}  ${asset}\n`, { mode: 0o600 });
}

function verifyChecksum(releaseDir, asset) {
  const archivePath = path.join(releaseDir, asset);
  const data = fs.readFileSync(archivePath);
  const lines = fs.readFileSync(path.join(releaseDir, 'checksums.txt'), 'utf8').split(/\r?\n/);
  const line = lines.find((candidate) => candidate.trim().endsWith(`  ${asset}`) || candidate.trim().endsWith(` *${asset}`));
  if (!line) throw new Error(`checksums.txt has no entry for ${asset}`);
  const expected = line.trim().split(/\s+/)[0];
  if (!/^[0-9a-f]{64}$/i.test(expected) || expected.toLowerCase() !== sha256(data)) {
    throw new Error(`checksum verification failed for ${asset}`);
  }
}

function packageLocalBinary(cliBinary, info, releaseRoot) {
  const releaseDir = path.join(releaseRoot, `v${localVersion}`);
  fs.mkdirSync(releaseDir, { recursive: true, mode: 0o700 });
  const files = [
    { name: info.binaryName, data: fs.readFileSync(cliBinary), mode: 0o755 },
    { name: 'LICENSE', data: fs.readFileSync(path.join(repoRoot, 'LICENSE')) },
    { name: 'README.md', data: fs.readFileSync(path.join(repoRoot, 'README.md')) },
    { name: 'skill/SKILL.md', data: fs.readFileSync(path.join(repoRoot, 'skill', 'SKILL.md')) }
  ];
  const docsDir = path.join(repoRoot, 'docs');
  for (const entry of fs.readdirSync(docsDir, { withFileTypes: true })) {
    if (entry.isFile()) files.push({ name: `docs/${entry.name}`, data: fs.readFileSync(path.join(docsDir, entry.name)) });
  }
  const asset = `mistral-review_${localVersion}_${info.goos}_${info.goarch}.${info.extension}`;
  const archive = info.goos === 'windows' ? zip(files) : tarGz(files);
  fs.writeFileSync(path.join(releaseDir, asset), archive, { mode: 0o600 });
  writeChecksum(releaseDir, asset, archive);
  verifyChecksum(releaseDir, asset);
  return { version: localVersion, asset, releaseDir };
}

function copyNativeRelease(distDir, info, releaseRoot) {
  const entries = fs.readdirSync(distDir);
  const suffix = `_${info.goos}_${info.goarch}.${info.extension}`;
  // Stable X.Y.Z or an exact prerelease X.Y.Z-suffix asset name.
  const asset = entries.find((entry) => entry.startsWith('mistral-review_') && entry.endsWith(suffix) && /^mistral-review_\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?_/.test(entry));
  if (!asset) throw new Error(`no native release asset for ${info.goos}/${info.goarch} in ${distDir}; refusing to substitute another binary`);
  const version = asset.slice('mistral-review_'.length, asset.indexOf(suffix));
  if (!/^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$/.test(version)) throw new Error(`invalid release version in ${asset}`);
  const releaseDir = path.join(releaseRoot, `v${version}`);
  fs.mkdirSync(releaseDir, { recursive: true, mode: 0o700 });
  fs.copyFileSync(path.join(distDir, asset), path.join(releaseDir, asset));
  fs.copyFileSync(path.join(distDir, 'checksums.txt'), path.join(releaseDir, 'checksums.txt'));
  verifyChecksum(releaseDir, asset);
  return { version, asset, releaseDir };
}

async function serveRelease(releaseRoot) {
  const server = http.createServer((req, res) => {
    try {
      if (req.method !== 'GET') {
        res.writeHead(405).end();
        return;
      }
      const pathname = decodeURIComponent(new URL(req.url, 'http://127.0.0.1').pathname);
      const relative = pathname.replace(/^\/+/, '');
      const filename = path.resolve(releaseRoot, relative);
      if (!filename.startsWith(`${path.resolve(releaseRoot)}${path.sep}`) || !fs.existsSync(filename) || !fs.statSync(filename).isFile()) {
        res.writeHead(404).end();
        return;
      }
      // API paths carry JSON release metadata (install.ps1 parses them with
      // Invoke-RestMethod, which needs the JSON content type); downloads stay
      // opaque bytes.
      const contentType = pathname.startsWith('/api/') ? 'application/json' : 'application/octet-stream';
      res.writeHead(200, { 'Content-Type': contentType });
      fs.createReadStream(filename).pipe(res);
    } catch {
      res.writeHead(400).end();
    }
  });
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolve);
  });
  const address = server.address();
  return { server, origin: `http://127.0.0.1:${address.port}` };
}

function installerEnv(info, homeDir, installDir, tmpDir, baseURL) {
  // Allowlist only the variables the installer needs. In particular, do not
  // inherit a developer's MISTRAL_API_KEY, GitHub token, or cloud credentials.
  const env = {
    PATH: process.env.PATH ?? '',
    HOME: homeDir,
    LOCALAPPDATA: path.join(homeDir, 'LocalAppData'),
    MISTRAL_REVIEW_BASE_URL: baseURL,
    // The installers verify an explicit pin against the official release
    // metadata before downloading; serve that metadata from the same
    // loopback origin (writeReleaseMetadata below).
    MISTRAL_REVIEW_API_URL: `${baseURL}/api/repos/mistral-review/cli`,
    MISTRAL_REVIEW_INSTALL_DIR: installDir,
    MISTRAL_REVIEW_VERSION: '',
    MISTRAL_REVIEW_OS: info.goos,
    MISTRAL_REVIEW_ARCH: info.goarch,
    MISTRAL_REVIEW_TMPDIR: tmpDir,
    TMPDIR: tmpDir,
    NO_COLOR: '1'
  };
  if (info.goos === 'windows') {
    env.SYSTEMROOT = process.env.SYSTEMROOT ?? 'C:\\Windows';
    env.COMSPEC = process.env.COMSPEC ?? 'C:\\Windows\\system32\\cmd.exe';
    env.PATHEXT = process.env.PATHEXT ?? '.COM;.EXE;.BAT;.CMD';
  }
  return env;
}

function writeReleaseMetadata(releaseRoot, version) {
  // The installers verify an explicit pin against the official release
  // metadata before downloading: the exact tag must exist and match, drafts
  // are refused, and the prerelease flag must be consistent with the version
  // suffix. Serve consistent metadata from the loopback release root; the
  // file server maps the URL path onto these files.
  const metaDir = path.join(releaseRoot, 'api', 'repos', 'mistral-review', 'cli', 'releases', 'tags');
  fs.mkdirSync(metaDir, { recursive: true, mode: 0o700 });
  const prerelease = version.includes('-');
  fs.writeFileSync(
    path.join(metaDir, `v${version}`),
    `${JSON.stringify({ tag_name: `v${version}`, draft: false, prerelease })}\n`,
    { mode: 0o600 }
  );
}

async function installRelease(info, release, releaseRoot, installDir, homeDir, tmpDir) {
  const { server, origin } = await serveRelease(releaseRoot);
  try {
    const env = installerEnv(info, homeDir, installDir, tmpDir, origin);
    env.MISTRAL_REVIEW_VERSION = release.version;
    if (info.goos === 'windows') {
      await runAsync('pwsh', ['-NoProfile', '-File', path.join(repoRoot, 'install.ps1'), '-Version', release.version, '-InstallDir', installDir, '-NoPathUpdate'], { env, timeout: 120_000 });
    } else {
      await runAsync('sh', [path.join(repoRoot, 'install.sh'), '--version', release.version], { env, timeout: 120_000 });
    }
  } finally {
    await new Promise((resolve) => server.close(resolve));
  }
}

export async function prepareRuntime() {
  const info = platformInfo();
  assertExpectedTarget(info);
  fs.rmSync(workRoot, { recursive: true, force: true });
  const buildDir = path.join(workRoot, 'build');
  const installDir = path.join(workRoot, 'installed');
  const homeDir = path.join(workRoot, 'installer-home');
  const tmpDir = path.join(workRoot, 'tmp');
  const releaseRoot = path.join(workRoot, 'release');
  for (const dir of [buildDir, installDir, homeDir, tmpDir, releaseRoot]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });

  const stubBinary = path.join(buildDir, info.stubName);
  run('go', ['build', '-trimpath', '-o', stubBinary, './tests/e2e/stubcmd']);

  // Test-only fixture helper (tests/e2e/legacystate): materializes the
  // synthetic legacy state home through the production state store so the
  // fixture carries the installer's exact user-only permissions — on Windows
  // a protected DACL, which Node's mode/chmod cannot express.
  const legacyStateHelper = path.join(buildDir, info.goos === 'windows' ? 'legacy-state-fixture.exe' : 'legacy-state-fixture');
  run('go', ['build', '-trimpath', '-o', legacyStateHelper, './tests/e2e/legacystate']);

  let release;
  const distOverride = process.env.E2E_RELEASE_DIR;
  if (distOverride) {
    const distDir = path.isAbsolute(distOverride) ? distOverride : path.resolve(repoRoot, distOverride);
    release = copyNativeRelease(distDir, info, releaseRoot);
  } else {
    const cliBinary = path.join(buildDir, info.binaryName);
    run('go', ['build', '-trimpath', '-ldflags', `-X github.com/mistral-review/cli/internal/cli.Version=${localVersion}`, '-o', cliBinary, './cmd/mistral-review']);
    release = packageLocalBinary(cliBinary, info, releaseRoot);
  }

  writeReleaseMetadata(releaseRoot, release.version);
  await installRelease(info, release, releaseRoot, installDir, homeDir, tmpDir);
  const binary = path.join(installDir, info.binaryName);
  if (!fs.existsSync(binary)) throw new Error(`installer did not create ${binary}`);
  const versionResult = run(binary, ['version'], {
    env: { PATH: process.env.PATH ?? '', HOME: homeDir, NO_COLOR: '1' },
    timeout: 30_000
  });
  if (!versionResult.stdout.includes(`mistral-review ${release.version}`)) {
    throw new Error(`installed binary version mismatch: ${safeOutput(versionResult)}`);
  }

  const runtime = {
    binary,
    stubBinary,
    legacyStateHelper,
    version: release.version,
    asset: release.asset,
    releaseArchive: path.join(release.releaseDir, release.asset),
    releaseDir: release.releaseDir,
    installDir,
    workRoot,
    repoRoot,
    goos: info.goos,
    goarch: info.goarch,
    releaseEquivalent: Boolean(distOverride),
    installer: info.goos === 'windows' ? 'install.ps1' : 'install.sh'
  };
  fs.writeFileSync(runtimePath, `${JSON.stringify(runtime, null, 2)}\n`, { mode: 0o600 });
  return runtime;
}

export function readRuntime() {
  if (!fs.existsSync(runtimePath)) throw new Error('e2e runtime is not prepared; run Playwright global setup first');
  return JSON.parse(fs.readFileSync(runtimePath, 'utf8'));
}
