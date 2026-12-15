const http = require('node:http');
const mongoose = require('mongoose');

const botList = value => new Set((value || '').split(',').map(id => id.trim()).filter(Boolean));

function createGoClient(env, timeout = 30000) {
  const port = Number(env.GO_REWARDS_PORT);
  const key = env.GO_REWARDS_KEY || '';
  if (!Number.isInteger(port) || port < 1 || port > 65535 || key.length < 32) {
    throw new Error('Invalid private Go configuration');
  }
  const agent = new http.Agent({ keepAlive: true, maxSockets: 32 });
  return async function post(path, payload, database = mongoose.connection.name) {
    const body = JSON.stringify(payload);
    const response = await new Promise((resolve, reject) => {
      const request = http.request({
        hostname: '127.0.0.1', port, agent, method: 'POST', path, signal: AbortSignal.timeout(timeout),
        headers: {
          authorization: 'Bearer ' + key, 'content-type': 'application/json',
          'content-length': Buffer.byteLength(body), 'x-rewards-db': database,
        },
      }, resolve);
      request.on('error', reject);
      request.end(body);
    });
    response.setEncoding('utf8');
    let text = '';
    for await (const chunk of response) text += chunk;
    if (response.statusCode !== 200) {
      throw Object.assign(new Error('Private Go request failed'), { code: 'REWARDS_' + response.statusCode, statusCode: response.statusCode });
    }
    return JSON.parse(text);
  };
}

module.exports = { createGoClient, botList };
