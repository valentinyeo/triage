import { execFileSync } from 'node:child_process';

try {
  const response = await fetch(process.argv[2] ?? process.env.TRIAGE_HUB_VERSION_URL ?? 'https://hub.example.com/version', {
    signal: AbortSignal.timeout(20000),
    redirect: 'error',
    cache: 'no-store',
  });
  if (!response.ok) throw new Error(`hub version returned HTTP ${response.status}`);
  const version = await response.json();
  if (!version || typeof version.commit !== 'string' || !/^[0-9a-f]{40}$/.test(version.commit)) {
    throw new Error('hub version has no full commit field');
  }
  if (version.dirty !== false) throw new Error('hub build is dirty or has no clean build stamp');
  try {
    execFileSync('git', ['cat-file', '-e', `${version.commit}^{commit}`], { stdio: 'pipe' });
    execFileSync('git', ['merge-base', '--is-ancestor', version.commit, 'origin/main'], { stdio: 'pipe' });
  } catch {
    throw new Error(`hub commit ${version.commit} is not a known ancestor of origin/main`);
  }
  console.log(`hub commit ${version.commit} is an ancestor of origin/main`);
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
