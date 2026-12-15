// Shared by the disposable integration database and the offline clone check.
const { spawn } = require('node:child_process');
const { randomBytes } = require('node:crypto');
const { once } = require('node:events');
const { resolve } = require('node:path');

const binary = resolve(__dirname, '../../backend-go/build/rewards' + (process.platform === 'win32' ? '.exe' : ''));

function startLocalGo(uri, database, { sessions = false } = {}) {
  const key = randomBytes(32).toString('hex');
  const child = spawn(binary, [], {
    stdio: ['ignore', 'pipe', 'pipe'],
    env: { ...process.env, MONGO_URI: uri, GO_REWARDS_DB: database,
      GO_SCENARIO_SESSIONS: sessions ? 'enabled' : 'disabled', GO_REWARDS_PORT: '0', GO_REWARDS_KEY: key, GO_REWARDS_TELEGRAM: 'disabled' },
  });
  async function ready() {
    child.stderr.pipe(process.stderr, { end: false });
    const address = await Promise.race([
      once(child.stdout, 'data').then(([chunk]) => chunk.toString().trim()),
      once(child, 'exit').then(() => { throw new Error('Go service exited before readiness'); }),
    ]);
    if (!/^127\.0\.0\.1:\d+$/.test(address)) throw new Error('Invalid local address');
    return { GO_REWARDS_PORT: address.split(':')[1], GO_REWARDS_KEY: key };
  }
  async function stop() {
    if (child.exitCode !== null || child.signalCode) return child.exitCode;
    const stopped = once(child, 'exit');
    child.kill();
    return (await stopped)[0];
  }
  return { child, ready, stop };
}

module.exports = { startLocalGo };
