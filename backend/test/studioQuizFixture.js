const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { createRequire } = require('node:module');
const { dirname } = require('node:path');
const vm = require('node:vm');
const { createStudioRuntime } = require('../telegramScenario');

const dependencies = Promise.all([
  import('../../demo/src/telegram-keyboard.js'),
  import('../../demo/src/message-format.js'),
]);

function telegramRecorder() {
  const calls = [];
  const ctx = {};
  for (const method of ['reply', 'replyWithPhoto', 'replyWithVideo', 'replyWithAudio', 'replyWithDocument', 'replyWithMediaGroup']) {
    ctx[method] = async (...args) => {
      calls.push([method, ...args]);
    };
  }
  return { ctx, calls };
}

async function replayStudioQuiz({ botId, claimQuizPromoCode, quizStats, env = {} }) {
  const filename = require.resolve('../botProcess');
  const load = createRequire(filename);
  const stats = [];
  const user = {
    firstSource: 'website', isSubscribed: true, loyaltyStartedAt: new Date(),
    async save() {},
  };
  const models = {
    User: { findOne: async () => user, updateOne: async () => ({ matchedCount: 1 }) },
    LoyaltyConfig: { exists: async () => null },
    QuizStats: {
      exists: async query => quizStats?.exists(query),
      async updateOne(query, result, options) {
        stats.push({ query, result });
        await quizStats?.updateOne(query, result, options);
      },
    },
  };
  const module = { exports: {} };
  const noNetwork = () => assert.fail('Offline runtime test attempted to open a service connection');
  const mockModules = {
    telegraf: { Telegraf: class { constructor() { noNetwork(); } } },
    mongoose: { connect: noNetwork },
    './models': models,
    './quizPromoCodes': { claimQuizPromoCode },
    './statisticsUtils': new Proxy({}, { get: () => async () => {} }),
    './loyaltyRuntime': {},
  };
  vm.runInNewContext(readFileSync(filename, 'utf8'), {
    module, require: name => Object.hasOwn(mockModules, name) ? mockModules[name] : load(name),
    __dirname: dirname(filename), process: { env, argv: ['node', filename, botId], exit: noNetwork },
    console: { log() {}, error: (...items) => assert.fail(items.join(' ')) },
    setInterval: () => undefined, setImmediate, setTimeout, clearTimeout,
  }, { filename });

  const base = { assets: [], questions: [], text: '', buttons: [], command: '', answer: '', x: 0, y: 0 };
  const start = { ...base, id: 'start', title: 'Старт', type: 'start', text: '**Вітаю**', textFormatted: true,
    replyKeyboard: { input_field_placeholder: '' },
    buttons: [
      { id: 'open-quiz', label: 'Квіз', target: 'quiz-1', placement: 'inline' },
      { id: 'open-message', label: 'Довідка', target: 'done', placement: 'reply' },
    ],
  };
  const quiz = { ...base, id: 'quiz-1', title: 'Квіз', type: 'quiz',
    questions: [{ text: '**Перше питання**', formatted: true, options: ['Так', 'Ні'], correct: 0, assets: [] }],
    success: 'Чудово! Завдання виконано.', successTarget: 'done', systemKeyboardMode: 'inline',
  };
  const done = { ...base, id: 'done', title: 'Фініш', type: 'message', text: 'Дякую' };
  const { toEditorState } = require('../studioScenario');
  const state = toEditorState([start, quiz, done], {}, 4);
  const commands = new Map();
  const updates = new Map();
  const handler = { command: (name, fn) => commands.set(name, fn), on: (name, fn) => updates.set(name, fn) };
  const [rules, { messageParts }] = await dependencies;
  module.exports.setupBotHandlers(handler, state.blocks, state.connections, createStudioRuntime(state.studio, rules, messageParts));

  const { ctx, calls } = telegramRecorder();
  Object.assign(ctx, { from: { id: 123 }, chat: { id: 123 }, answerCbQuery: async () => {} });
  ctx.message = { text: '/start' };
  await commands.get('start')(ctx);
  assert.equal(calls[1][1], '<b>Вітаю</b>');
  assert.equal(calls[0][2].reply_markup.resize_keyboard, true);
  const openQuiz = calls[1][2].reply_markup.inline_keyboard[0][0].callback_data;
  delete ctx.message;
  ctx.callbackQuery = { data: openQuiz };
  await updates.get('callback_query')(ctx);
  assert.equal(calls.at(-1)[1], '<b>Перше питання</b>');
  const answer = calls.at(-1)[2].reply_markup.inline_keyboard[0][0].callback_data;
  const beforeStale = calls.length;
  await updates.get('callback_query')(ctx);
  assert.equal(calls.length, beforeStale);

  ctx.callbackQuery = { data: answer };
  await updates.get('callback_query')(ctx);
  assert.match(calls.at(-1)[1], /^Поздравляем! Вы успешно прошли квиз!\nВажно: бонус доступен для игроков с 5\+ депозитами и пополнением от 2000р за текущий или предыдущий месяц\.[\s\S]*<code>TEST-CODE<\/code>/);
  assert.equal(stats.length, 1);
  assert.equal(stats[0].query.blockId, quiz.id);
  assert.equal(stats[0].result.correctAnswers, 1);
  const next = calls.at(-1)[2].reply_markup.inline_keyboard.flat().find(button => button.text === 'Продолжить');
  ctx.callbackQuery = { data: next.callback_data };
  await updates.get('callback_query')(ctx);
  assert.equal(calls.at(-1)[1], 'Дякую');
  return {
    editorState: state,
    updates: [{ text: '/start' }, ...[openQuiz, openQuiz, answer, next.callback_data].map(callbackData => ({ callbackData }))],
  };
}

module.exports = { dependencies, telegramRecorder, replayStudioQuiz };
