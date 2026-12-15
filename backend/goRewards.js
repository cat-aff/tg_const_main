// Temporary boundary for migrating one bot at a time. Both writers must
// share the database and Node-compatible allocation keys.
const http = require('node:http');
const mongoose = require('mongoose');

function createGoRewards(env) {
  const bots = new Set((env.GO_REWARDS_BOTS || '').split(',').map(id => id.trim()).filter(Boolean));
  if (!bots.size) return null;
  const port = Number(env.GO_REWARDS_PORT);
  const key = env.GO_REWARDS_KEY || '';
  if (!Number.isInteger(port) || port < 1 || port > 65535 || key.length < 32) {
    throw new Error('Invalid Go rewards configuration');
  }
  const agent = new http.Agent({ keepAlive: true, maxSockets: 32 });
  async function post(path, payload) {
    const body = JSON.stringify(payload);
    const response = await new Promise((resolve, reject) => {
      const request = http.request({
        hostname: '127.0.0.1', port, agent, method: 'POST', path, signal: AbortSignal.timeout(30000),
        headers: {
          authorization: 'Bearer ' + key, 'content-type': 'application/json',
          'content-length': Buffer.byteLength(body), 'x-rewards-db': mongoose.connection.name,
        },
      }, resolve);
      request.on('error', reject);
      request.end(body);
    });
    response.setEncoding('utf8');
    let text = '';
    for await (const chunk of response) text += chunk;
    if (response.statusCode !== 200) {
      throw Object.assign(new Error('Go rewards unavailable'), { code: 'REWARDS_' + response.statusCode });
    }
    return JSON.parse(text);
  }
  return {
    enabled: botId => bots.has(String(botId)),
    async claimQuizPromoCode(botId, quizId, userId) {
      const result = await post('/quiz', { botId, quizId: String(quizId), userId: Number(userId) });
      if (typeof result.code !== 'string') throw new Error('Invalid Go reward response');
      return result.code;
    },
    checkUser(botId, user, config, selectedPeriod) {
      const { userId, isSubscribed, loyaltyStartedAt, lastUnsubscribedAt, pausedTime,
        loyaltyRewards, customLoyaltyRewards } = user;
      return post('/loyalty', {
        botId, selectedPeriod, config,
        user: { userId, isSubscribed, loyaltyStartedAt, lastUnsubscribedAt, pausedTime,
          loyaltyRewards, customLoyaltyRewards },
      });
    },
  };
}

module.exports = { createGoRewards, goRewards: createGoRewards(process.env) };
