// Temporary boundary for migrating one bot at a time. Both writers must
// share the database and Node-compatible allocation keys.
const { createGoClient } = require('./goClient');

const botList = value => new Set((value || '').split(',').map(id => id.trim()).filter(Boolean));

function createGoRewards(env) {
  const bots = botList(env.GO_REWARDS_BOTS);
  if (!bots.size) return null;
  const post = createGoClient(env);
  const sweepBots = botList(env.GO_SWEEP_BOTS);
  return {
    enabled: botId => bots.has(String(botId)),
    sweepEnabled: botId => bots.has(String(botId)) && sweepBots.has(String(botId)),
    sweepBatch: (botId, batchSize) => post('/loyalty/sweep', { botId, batchSize }),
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
