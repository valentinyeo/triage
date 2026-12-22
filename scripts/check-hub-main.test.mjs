import assert from 'node:assert/strict';
import { execFile, execFileSync } from 'node:child_process';
import { mkdtemp, rm } from 'node:fs/promises';
import http from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

const exec = promisify(execFile);
const script = fileURLToPath(new URL('./check-hub-main.mjs', import.meta.url));

test('live provenance accepts main history and rejects drift or missing stamps', async () => {
  const cwd = await mkdtemp(join(tmpdir(), 'hub-main-'));
  const git = (...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim();
  let response;
  let status = 200;
  const server = http.createServer((req, res) => {
    res.writeHead(status, { 'Content-Type': 'application/json' });
    res.end(typeof response === 'string' ? response : JSON.stringify(response));
  });
  try {
    git('init', '--quiet');
    git('config', 'user.name', 'Automation');
    git('config', 'user.email', 'automation@example.invalid');
    git('commit', '--quiet', '--allow-empty', '-m', 'base');
    const base = git('rev-parse', 'HEAD');
    git('commit', '--quiet', '--allow-empty', '-m', 'main');
    const main = git('rev-parse', 'HEAD');
    git('update-ref', 'refs/remotes/origin/main', main);
    git('commit', '--quiet', '--allow-empty', '-m', 'ticket');
    const ticket = git('rev-parse', 'HEAD');
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
    const url = `http://127.0.0.1:${server.address().port}/version`;
    for (const commit of [base, main]) {
      response = { commit, dirty: false };
      const result = await exec(process.execPath, [script, url], { cwd });
      assert.match(result.stdout, /is an ancestor of origin\/main/);
    }
    const failures = [
      [{ commit: ticket, dirty: false }, /not a known ancestor/],
      [{ commit: 'f'.repeat(40), dirty: false }, /not a known ancestor/],
      [{ commit: main, dirty: true }, /dirty/],
      [{ commit: main }, /clean build stamp/],
      [{ commit: '--help', dirty: false }, /full commit field/],
      [{ commit: main.slice(0, 7), dirty: false }, /full commit field/],
      [{ status: 'ok' }, /full commit field/],
      [null, /full commit field/],
      ['not JSON', /JSON/],
    ];
    for (const [body, error] of failures) {
      response = body;
      await assert.rejects(exec(process.execPath, [script, url], { cwd }), result => {
        assert.equal(result.code, 1);
        assert.match(result.stderr, error);
        return true;
      });
    }
    status = 401;
    await assert.rejects(exec(process.execPath, [script, url], { cwd }), result => {
      assert.equal(result.code, 1);
      assert.match(result.stderr, /HTTP 401/);
      return true;
    });
  } finally {
    await new Promise(resolve => server.close(resolve));
    await rm(cwd, { recursive: true, force: true });
  }
});
