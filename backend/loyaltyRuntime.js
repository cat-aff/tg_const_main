const { Telegraf } = require('telegraf');
const models = require('./models');
const { goRewards } = require('./goRewards');
const { createLoyaltyService } = require('./loyaltyService');
const agent = require('./telegramAgent');

function telegramClient(token) {
  const telegram = new Telegraf(token, { telegram: { agent } }).telegram;
  return {
    getChatMember: (channel, userId) => telegram.callApi('getChatMember', {
      chat_id: channel, user_id: userId
    }, { signal: AbortSignal.timeout(10000) })
  };
}

const nodeService = createLoyaltyService({ ...models, telegramForBot: async (botId) => {
  const bot = await models.Bot.findOne({ id: botId }).select('token').lean();
  if (!bot?.token) throw new Error('Токен бота не настроен');
  return telegramClient(bot.token);
} });

const service = {
  ...nodeService,
  sweepEnabled: goRewards?.sweepEnabled,
  sweepBatch: goRewards?.sweepBatch,
  checkUser(botId, user, config, selectedPeriod) {
    const engine = goRewards?.enabled(botId) ? goRewards : nodeService;
    return engine.checkUser(botId, user, config, selectedPeriod);
  },
};

module.exports = { service, telegramClient };
