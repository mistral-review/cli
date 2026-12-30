import { spawn } from 'node:child_process';

export function redact(text, stack) {
  let result = String(text ?? '');
  const values = stack?.sensitiveValues?.() ?? [];
  for (const value of values.sort((a, b) => b.length - a.length)) {
    if (value) result = result.replaceAll(value, '[redacted]');
  }
  return result
    .replace(/-----BEGIN [^-]+PRIVATE KEY-----[\s\S]*?-----END [^-]+PRIVATE KEY-----/g, '[redacted private key]')
    .replace(/(name=["']token["']\s+value=["'])[^"']+(["'])/g, '$1[redacted]$2');
}

export class CliProcess {
  constructor(stack, args, options = {}) {
    this.stack = stack;
    this.stdout = '';
    this.stderr = '';
    this.exitCode = null;
    this.signal = null;
    this.spawnError = null;
    this.child = spawn(stack.runtime.binary, args, {
      cwd: stack.runtime.repoRoot,
      env: options.env ?? stack.childEnv(options.apiKey),
      stdio: ['pipe', 'pipe', 'pipe']
    });
    const append = (current, chunk) => `${current}${chunk}`.slice(0, 8 * 1024 * 1024);
    this.child.stdout.setEncoding('utf8');
    this.child.stderr.setEncoding('utf8');
    this.child.stdout.on('data', (chunk) => { this.stdout = append(this.stdout, chunk); });
    this.child.stderr.on('data', (chunk) => { this.stderr = append(this.stderr, chunk); });
    this.child.once('error', (error) => { this.spawnError = error; });
    this.exitPromise = new Promise((resolve) => {
      this.child.once('close', (code, signal) => {
        this.exitCode = code;
        this.signal = signal;
        resolve({ code, signal });
      });
    });
  }

  output() {
    return `${this.stdout}${this.stderr}`;
  }

  safeOutput() {
    return redact(this.output(), this.stack);
  }

  write(line = '') {
    if (this.exitCode !== null) throw new Error(`cannot write to exited CLI (${this.exitCode})`);
    this.child.stdin.write(`${line}\n`);
  }

  endInput() {
    this.child.stdin.end();
  }

  async waitFor(pattern, timeout = 20_000) {
    const deadline = Date.now() + timeout;
    while (Date.now() < deadline) {
      const output = this.output();
      const matched = typeof pattern === 'function' ? pattern(output) : pattern instanceof RegExp ? pattern.test(output) : output.includes(pattern);
      if (matched) return output;
      if (this.exitCode !== null || this.spawnError) throw new Error(`CLI exited before expected output ${String(pattern)}; exit=${this.exitCode}\n${this.safeOutput()}`);
      await new Promise((resolve) => setTimeout(resolve, 20));
    }
    throw new Error(`timed out waiting for ${String(pattern)}\n${this.safeOutput()}`);
  }

  async waitForExit(timeout = 30_000) {
    if (this.exitCode !== null) return { code: this.exitCode, signal: this.signal };
    let timer;
    try {
      return await Promise.race([
        this.exitPromise,
        new Promise((_, reject) => {
          timer = setTimeout(() => reject(new Error(`CLI did not exit within ${timeout}ms\n${this.safeOutput()}`)), timeout);
        })
      ]);
    } finally {
      clearTimeout(timer);
    }
  }

  assistantURL() {
    return this.output().match(/http:\/\/127\.0\.0\.1:\d+/)?.[0] ?? null;
  }

  registrationURL() {
    return this.output().match(/http:\/\/127\.0\.0\.1:\d+\/github\/manifest\/register\?id=[A-Za-z0-9_-]+/)?.[0] ?? null;
  }

  async stop(signal = 'SIGTERM') {
    if (this.exitCode !== null) return;
    this.child.kill(signal);
    let timer;
    const forced = setTimeout(() => {
      if (this.exitCode === null) this.child.kill('SIGKILL');
    }, 3_000);
    try {
      await Promise.race([
        this.exitPromise,
        new Promise((resolve) => { timer = setTimeout(resolve, 5_000); })
      ]);
    } finally {
      clearTimeout(forced);
      clearTimeout(timer);
    }
  }
}

export function assertNoSensitiveText(text, stack, label) {
  const leaks = stack.sensitiveValues().filter((value) => value && String(text).includes(value));
  if (leaks.length) throw new Error(`${label} contains ${leaks.length} sensitive fake value(s)`);
}
