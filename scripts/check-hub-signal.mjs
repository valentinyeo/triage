try {
  const response = await fetch(process.argv[2] ?? process.env.TRIAGE_HUB_SIGNAL_URL ?? 'https://hub.example.com/signal-status', {
    signal: AbortSignal.timeout(20000),
    redirect: 'error',
    cache: 'no-store',
  });
  if (!response.ok) throw new Error(`hub signal status returned HTTP ${response.status}`);
  const status = await response.json();
  if (!status || typeof status.signal !== 'string') throw new Error('hub signal status has no signal field');
  if (status.signal !== 'linked') throw new Error(`hub Signal is ${status.signal}, not linked: Wazig shows no Signal chats until the device is linked again`);
  console.log('hub Signal is linked');
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
