const { spawn } = require('node:child_process');
const { once } = require('node:events');
const { mkdtemp, rm } = require('node:fs/promises');
const { createServer } = require('node:net');
const { tmpdir } = require('node:os');
const { join, resolve } = require('node:path');
const { setTimeout: delay } = require('node:timers/promises');

async function availableAddress() {
  const host = '127.0.0.1';
  const probe = createServer().listen(0, host);
  await once(probe, 'listening');
  const { port } = probe.address();
  const closed = once(probe, 'close');
  probe.close();
  await closed;
  return `${host}:${port}`;
}

async function main(binary, version) {
  if (!binary || !version || version === 'dev') {
    throw new Error('Expected a binary path and a release or commit version');
  }
  const addr = await availableAddress();
  const dir = await mkdtemp(join(tmpdir(), 'shiki-version-'));
  const server = spawn(resolve(binary), ['-listen', addr, '-data', join(dir, 'data')], {
    stdio: 'inherit',
  });
  let launchError;
  const closed = new Promise((resolve) => server.once('close', resolve));
  server.on('error', (error) => { launchError = error; });
  try {
    await once(server, 'spawn');
    const deadline = Date.now() + 30_000;
    while (Date.now() < deadline) {
      if (launchError) throw launchError;
      if (server.exitCode !== null) throw new Error(`Shiki exited with status ${server.exitCode}`);
      let response;
      try {
        response = await fetch(`http://${addr}/api/v1/info`, { signal: AbortSignal.timeout(1000) });
      } catch {
        await delay(100);
        continue;
      }
      if (!response.ok) throw new Error(`/api/v1/info returned HTTP ${response.status}`);
      const info = await response.json();
      if (info.version !== version) {
        throw new Error(`/api/v1/info returned version ${info.version}, expected ${version}`);
      }
      console.log(`Verified /api/v1/info version ${version}`);
      return;
    }
    throw new Error('Shiki did not start within 30 seconds');
  } finally {
    if (server.pid) {
      server.kill();
      const forceExit = setTimeout(() => server.kill('SIGKILL'), 10_000);
      await closed;
      clearTimeout(forceExit);
    }
    await rm(dir, { recursive: true, force: true });
  }
}

main(...process.argv.slice(2)).catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
