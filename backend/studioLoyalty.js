const express = require('express');
const botLanguage = require('./botLanguage');
const { randomBytes } = require('node:crypto');
const { durationMs, isBuiltInPeriod, isCustomPeriod, loyaltyPeriods } = require('./loyaltyPeriods');
const { studioError } = require('./studioScenario');

function asConfig(config) {
  const channel = config?.channelSettings;
  return {
    enabled: config?.isEnabled === true,
    auto: config?.autoCheck !== false,
    requires: channel?.isRequired === true,
    channel: channel?.channelId ?? '',
    channelUsername: channel?.channelUsername ?? '',
    channelTitle: channel?.channelTitle ?? '',
    missing: channel?.notSubscribedMessage ?? '',
    rewards: Object.fromEntries(loyaltyPeriods(config).map(period => [period.id, period]))
  };
}

function text(value, limit) {
  if (typeof value !== 'string' || value.length > limit || value.includes('\0')) {
    throw studioError(422, 'Проверьте значения полей.');
  }
  return value.trim();
}

function checked(value) {
  if (typeof value !== 'boolean') throw studioError(422, 'Проверьте значения полей.');
  return value;
}

function configUpdate(body = {}) {
  if (botLanguage.ukrainian(body.missing)) throw studioError(422, botLanguage.validation);
  const isEnabled = checked(body.enabled);
  const isRequired = checked(body.requires);
  const channelId = text(body.channel, 128);
  if (isEnabled && isRequired && !channelId) throw studioError(422, 'Укажите Telegram-канал.');
  return {
    isEnabled,
    autoCheck: checked(body.auto),
    channelSettings: {
      isRequired, channelId,
      channelUsername: text(body.channelUsername, 128),
      channelTitle: text(body.channelTitle, 256),
      notSubscribedMessage: text(body.missing, 2000)
    }
  };
}

function periodUpdate(body = {}, id) {
  if ([body.name, body.message].some(botLanguage.ukrainian)) throw studioError(422, botLanguage.validation);
  const duration = { amount: body.amount, unit: body.unit };
  if (!durationMs(duration)) throw studioError(422, 'Укажите положительное целое число для длительности.');
  const reward = { enabled: checked(body.enabled), message: text(body.message, 2000) };
  const settings = { duration, name: text(body.name, 80) };
  return isBuiltInPeriod(id) ? { [`periodSettings.${id}`]: settings, [`messages.${id}`]: reward }
    : { [`periodSettings.${id}`]: { ...settings, ...reward } };
}

function createStudioLoyaltyRouter({ Bot, LoyaltyConfig }) {
  const router = express.Router();
  const run = handler => (req, res, next) => Promise.resolve(handler(req, res)).catch(next);

  async function ensureBot(id) {
    if (!await Bot.exists({ id })) throw studioError(404, 'Бот не найден.');
  }

  async function update(botId, values) {
    const options = { new: true, upsert: true, runValidators: true };
    return LoyaltyConfig.findOneAndUpdate({ botId }, { $set: { ...values, updatedAt: new Date() } }, options).lean();
  }

  router.get('/:botId', run(async (req, res) => {
    const { botId } = req.params;
    await ensureBot(botId);
    const config = await LoyaltyConfig.findOne({ botId }).lean();
    res.json({ config: asConfig(config) });
  }));

  router.put('/:botId', run(async (req, res) => {
    const { botId } = req.params;
    await ensureBot(botId);
    res.json({ config: asConfig(await update(botId, configUpdate(req.body))) });
  }));

  router.post('/:botId/periods', run(async (req, res) => {
    const { botId } = req.params;
    await ensureBot(botId);
    const periodId = 'period-' + randomBytes(12).toString('hex');
    res.status(201).json({ periodId, config: asConfig(await update(botId, periodUpdate(req.body, periodId))) });
  }));

  router.put('/:botId/periods/:periodId', run(async (req, res) => {
    const { botId, periodId } = req.params;
    await ensureBot(botId);
    if (!isBuiltInPeriod(periodId) &&
        (!isCustomPeriod(periodId) || !await LoyaltyConfig.exists({ botId, [`periodSettings.${periodId}`]: { $exists: true } }))) {
      throw studioError(404, 'Период не найден.');
    }
    res.json({ periodId, config: asConfig(await update(botId, periodUpdate(req.body, periodId))) });
  }));

  router.use((error, req, res, _next) => {
    if (error.status && error.status < 500) return res.status(error.status).json({ error: error.message });
    console.error('Studio loyalty failed:', error.name);
    res.status(503).json({ error: 'Не удалось загрузить настройки лояльности.' });
  });
  return router;
}

module.exports = { createStudioLoyaltyRouter };
