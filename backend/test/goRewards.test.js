// Run explicitly after building backend-go. No production URI or Telegram access.
const { test, before, after, beforeEach } = require('node:test');
const assert = require('node:assert/strict');
const { spawn } = require('node:child_process');
const { randomBytes } = require('node:crypto');
const { once } = require('node:events');
const { resolve } = require('node:path');
const mongoose = require('mongoose');
const { MongoMemoryServer } = require('mongodb-memory-server');
const models = require('../models');
const { User, PromoCode, Loyalty, LoyaltyPromoCode } = models;
const { createLoyaltyService } = require('../loyaltyService');
const node = createLoyaltyService(models);
const botId = 'pilot';
const userId = 5000000001;
const period = 'period-0123456789abcdef01234567';
const config = {
  isEnabled: true, messages: { '1m': { enabled: true } },
  periodSettings: { [period]: { enabled: true, duration: { unit: 'minute', amount: 2 } } },
};
const binary = resolve(__dirname, '../../backend-go/build/rewards' + (process.platform === 'win32' ? '.exe' : ''));
const key = randomBytes(32).toString('hex');
let mongo, child, url, go, nodeClaim, claim;

function start() {
  return spawn(binary, [], {
    stdio: ['ignore', 'pipe', 'pipe'],
    env: { ...process.env, MONGO_URI: mongo.getUri('compare'), GO_REWARDS_DB: 'compare',
      GO_REWARDS_PORT: '0', GO_REWARDS_KEY: key, GO_REWARDS_TELEGRAM: 'disabled' },
  });
}

before(async () => {
  mongo = await MongoMemoryServer.create({ binary: { version: '7.0.14' } });
  // Missing unique indexes must stop the service before it opens a port.
  child = start();
  assert.equal((await once(child, 'exit'))[0], 1);
  await mongoose.connect(mongo.getUri('compare'));
  await Promise.all(Object.values(models).map(model => model.init()));
  child = start();
  child.stderr.pipe(process.stderr, { end: false });
  const address = await Promise.race([
    once(child.stdout, 'data').then(([chunk]) => chunk.toString().trim()),
    once(child, 'exit').then(() => { throw new Error('Go service exited before readiness'); }),
  ]);
  assert.match(address, /^127\.0\.0\.1:\d+$/);
  url = 'http://' + address;
  delete process.env.GO_REWARDS_BOTS;
  nodeClaim = require('../quizPromoCodes').claimQuizPromoCode;
  delete require.cache[require.resolve('../quizPromoCodes')];
  delete require.cache[require.resolve('../goRewards')];
  Object.assign(process.env, { GO_REWARDS_BOTS: botId, GO_REWARDS_KEY: key, GO_REWARDS_PORT: address.split(':')[1] });
  claim = require('../quizPromoCodes').claimQuizPromoCode;
  go = require('../loyaltyRuntime').service;
}, { timeout: 90000 });

after(async () => {
  let exit = child?.exitCode;
  if (child && exit === null && !child.signalCode) {
    const stopped = once(child, 'exit');
    child.kill();
    [exit] = await stopped;
  }
  await mongoose.disconnect();
  await mongo?.stop();
  if (url && process.platform !== 'win32') assert.equal(exit, 0, 'Go exited abnormally');
});
beforeEach(async () => {
  const fixtures = [User, PromoCode, Loyalty, LoyaltyPromoCode, models.Bot,
    models.LoyaltyConfig, models.LoyaltyCheckJob, models.QuizStats];
  await Promise.all(fixtures.map(model => model.deleteMany({})));
});
async function user(id = userId) {
  return (await User.create({ botId, userId: id, isSubscribed: true, loyaltyStartedAt: new Date(Date.now() - 300000) })).toObject();
}
const stock = (count, id = '1m') => LoyaltyPromoCode.insertMany(
  Array.from({ length: count }, (_, n) => ({ botId, period: id, code: id + '-' + n })));

test('private service rejects other databases, invalid credentials and malformed requests', async () => {
  for (const [auth, db, status] of [['wrong', 'compare', 401], [key, 'different', 409], [key, 'compare', 400]]) {
    const response = await fetch(url + '/quiz', { method: 'POST', body: '{}',
      headers: { authorization: 'Bearer ' + auth, 'x-rewards-db': db } });
    assert.equal(response.status, status);
  }
  const { createGoRewards, goRewards } = require('../goRewards');
  assert.equal(createGoRewards({}), null);
  assert.throws(() => createGoRewards({ GO_REWARDS_BOTS: botId }));
  assert.equal(goRewards.enabled(botId), true);
  assert.equal(goRewards.enabled('other'), false);
  await PromoCode.create({ botId: 'other', quizId: 'q', code: 'local' });
  assert.equal(await claim('other', 'q', userId), 'local');
});

test('same loyalty decisions as Node for disabled, paused, missing, unsubscribed and out-of-stock users', async () => {
  const u = await user();
  for (const [fields, settings, selected] of [
    [{}, null], [{}, { ...config, isEnabled: false }], [{ loyaltyStartedAt: null }, config],
    [{ isSubscribed: false }, config], [{ pausedTime: 290000 }, config], [{}, config, period],
    [{}, config], [{}, { ...config, periodSettings: { '1m': { duration: { unit: 'hour', amount: 1 } } } }],
  ]) {
    const args = [botId, { ...u, ...fields }, settings, selected];
    assert.deepEqual(await go.checkUser(...args), await node.checkUser(...args));
  }
  await assert.rejects(go.checkUser(botId, u, config, 'unknown'), { code: 'REWARDS_400' });
  assert.equal(await Loyalty.countDocuments(), 0);
});

test('Go prevents awards if membership cannot be checked and never falls back to Node', async () => {
  await stock(1);
  const c = { ...config, channelSettings: { isRequired: true, channelId: '100123' } };
  await assert.rejects(go.checkUser(botId, await user(), c), { code: 'REWARDS_503' });
  assert.equal(await LoyaltyPromoCode.countDocuments({ activated: true }), 0);
});

test('concurrent Go and Node quiz claims respect history, bot scope, last stock and legacy assignments', async () => {
  const quizId = 'Квіз<&>\u2028\\u2029';
  const items = ['activatedAt', 'activatedBy', 'allocationKey'].map((field, i) => ({
    botId, quizId, code: 'protected-' + i, [field]: [new Date(), 17, 'old'][i],
  }));
  await PromoCode.insertMany([...items, ...['first', 'second'].map(code => ({ botId, quizId, code })),
    { botId, quizId: 'old', code: 'old', activatedBy: userId, activated: true }]);
  assert.equal(await claim(botId, 'old', userId), 'old');
  const results = await Promise.all(Array.from({ length: 24 }, (_, i) =>
    (i % 2 ? nodeClaim : claim)(botId, quizId, userId)));
  assert.deepEqual([...new Set(results)], ['first']);
  assert.equal((await PromoCode.findOne({ code: 'first' })).allocationKey, JSON.stringify([botId, quizId, userId]));
  const last = await Promise.all([claim(botId, quizId, 7), nodeClaim(botId, quizId, 8)]);
  assert.deepEqual(last.sort(), ['', 'second']);
  assert.equal(await PromoCode.countDocuments({ activated: true, quizId }), 2);
});

test('one loyalty allocation in a 24-way mixed race, then no duplicate when switching engines', async () => {
  const u = await user();
  await stock(24);
  const results = await Promise.all(Array.from({ length: 24 }, (_, i) =>
    (i % 2 ? node : go).checkUser(botId, u, config, '1m')));
  assert.equal(results.reduce((sum, r) => sum + r.issued, 0), 1);
  assert.equal(results.reduce((sum, r) => sum + r.alreadyIssued, 0), 23);
  assert.equal(await LoyaltyPromoCode.countDocuments({ activated: true }), 1);
  const fresh = await User.findOne({ botId, userId }).lean();
  assert.equal(fresh.loyaltyRewards['1m'], true);
  assert.deepEqual(await go.checkUser(botId, fresh, config), await node.checkUser(botId, fresh, config));
});

test('custom refill repairs flags and preserves Node-compatible identity and allocation keys', async () => {
  const u = await user();
  assert.equal((await go.checkUser(botId, u, config, period)).noStock, 1);
  await stock(2, period);
  assert.equal((await go.checkUser(botId, u, config, period)).issued, 1);
  const issued = await LoyaltyPromoCode.findOne({ activated: true }).lean();
  assert.equal(issued.allocationKey, JSON.stringify([botId, userId, period]));
  assert.equal((await Loyalty.findOne().lean()).identityKey, JSON.stringify([botId, userId]));
  await User.updateOne({ userId }, { $unset: { customLoyaltyRewards: 1 } });
  await Loyalty.deleteOne({ userId });
  assert.equal((await go.checkUser(botId, u, config, period)).alreadyIssued, 1);
  const fresh = await User.findOne({ userId }).lean();
  assert.equal(fresh.customLoyaltyRewards[period], true);
  assert.equal((await Loyalty.findOne().lean()).customRewards[period], true);
  assert.equal((await node.checkUser(botId, fresh, config, period)).alreadyIssued, 1);
  assert.equal(await LoyaltyPromoCode.countDocuments({ activated: true }), 1);
});

test('last loyalty code has exactly one owner even for two different engines', async () => {
  const a = await user(1), b = await user(2);
  await stock(1);
  const results = await Promise.all([go.checkUser(botId, a, config, '1m'), node.checkUser(botId, b, config, '1m')]);
  assert.deepEqual(results.map(r => r.issued).sort(), [0, 1]);
  assert.deepEqual(results.map(r => r.noStock).sort(), [0, 1]);
});

test('published Studio quiz records the result and displays the actual Go voucher before continuing', async () => {
  const { replayStudioQuiz } = require('./studioQuizFixture');
  const { goRewards } = require('../goRewards');
  await PromoCode.create({ botId, quizId: 'quiz-1', code: 'TEST-CODE' });
  await replayStudioQuiz({ botId, claimQuizPromoCode: goRewards.claimQuizPromoCode, quizStats: models.QuizStats });
  const result = await models.QuizStats.findOne({ botId, blockId: 'quiz-1', userId: 123 }).lean();
  assert.equal(result.correctAnswers, 1);
  assert.equal(result.percentage, 100);
  assert.equal(await PromoCode.countDocuments({ botId, activatedBy: 123, activated: true }), 1);
});

test('Go outage before or after commit cannot lose or duplicate a quiz voucher', async t => {
  const { goRewards } = require('../goRewards');
  const native = goRewards.claimQuizPromoCode;
  t.after(() => { goRewards.claimQuizPromoCode = native; });
  await PromoCode.insertMany(['first', 'second', 'spare'].map(code => ({ botId, quizId: 'q', code })));
  goRewards.claimQuizPromoCode = async () => { throw new Error('offline'); };
  assert.equal(await claim(botId, 'q', userId), 'first');
  let committed;
  goRewards.claimQuizPromoCode = async (...args) => {
    committed = await native(...args);
    throw new Error('lost response');
  };
  assert.equal(await claim(botId, 'q', 2), 'second');
  assert.equal(committed, 'second');
  assert.equal(await PromoCode.countDocuments({ activated: true }), 2);
});

test('manual jobs and automatic sweeps share the same Go rewards and progress counters', async () => {
  const { createLoyaltyJobs } = require('../loyaltyJobs');
  const { createLoyaltySweep } = require('../loyaltySweep');
  await models.Bot.create({ id: botId, token: 'test-1' });
  await models.LoyaltyConfig.create({ botId, ...config });
  await user();
  await stock(2);
  await stock(2, period);
  let progress;
  const sweep = createLoyaltySweep({ ...models, service: go, botId, publish: state => { progress = state; } });
  await sweep.runBatch();
  assert.equal(progress.status, 'completed');
  assert.equal(progress.checked, 1);
  assert.equal(progress.errors, 0);
  assert.equal(await LoyaltyPromoCode.countDocuments({ activated: true }), 2);
  const callbacks = [];
  const jobs = createLoyaltyJobs({ ...models, service: go, schedule: fn => callbacks.push(fn) });
  await jobs.start(botId, period);
  await callbacks[0]();
  const job = await jobs.latest(botId);
  assert.equal(job.status, 'completed');
  assert.equal(job.alreadyIssued, 1);
  assert.equal(job.issued, 0);
  assert.equal(await LoyaltyPromoCode.countDocuments({ activated: true }), 2);
});
