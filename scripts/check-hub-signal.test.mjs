import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import http from 'node:http';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

const exec = promisify(execFile);
const script = fileURLToPath(new URL('./check-hub-signal.mjs', import.meta.url));

test('live Signal check passes only when the hub reports linked', async () => {
  let response;
  let status = 200;
  const server = http.createServer((req, res) => {
    res.writeHead(status, { 'Content-Type': 'application/json' });
    res.end(typeof response === 'string' ? response : JSON.stringify(response));
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const url = `http://127.0.0.1:${server.address().port}/signal-status`;
  try {
    response = { signal: 'linked' };
    const result = await exec(process.execPath, [script, url]);
    assert.match(result.stdout, /Signal is linked/);
    const failures = [
      [200, { signal: 'unlinked' }, /Signal is unlinked, not linked/],
      [200, { signal: 'disabled' }, /Signal is disabled, not linked/],
      [503, { signal: 'unreachable' }, /HTTP 503/],
      [200, { status: 'ok' }, /no signal field/],
      [200, null, /no signal field/],
      [200, 'not JSON', /JSON/],
      [401, { error: 'unauthorized' }, /HTTP 401/],
    ];
    for (const [code, body, error] of failures) {
      status = code;
      response = body;
      await assert.rejects(exec(process.execPath, [script, url]), result => {
        assert.equal(result.code, 1);
        assert.match(result.stderr, error);
        return true;
      });
    }
  } finally {
    await new Promise(resolve => server.close(resolve));
  }
});
