const { test } = require('node:test');
const assert = require('node:assert/strict');
const { createLoyaltySweep } = require('../loyaltySweep');

function registerSweepCases({ models, service, botId }) {
  const { Bot, LoyaltyConfig, User, LoyaltyPromoCode } = models;
  const started = () => new Date(Date.now() - 3 * 60_000);
  async function setup(batchSize = 50) {
    await Bot.create({ id: botId, token: 'test-1', isActive: true });
    await LoyaltyConfig.create({ botId, isEnabled: true, messages: { '1m': { enabled: true } } });
    const engine = service();
    assert.equal(engine.sweepEnabled(botId), true);
    let last;
    const sweep = createLoyaltySweep({
      botId, batchSize, service: engine, publish: progress => { last = progress; },
    });
    return async () => {
      await sweep.runBatch();
      assert.equal(last.errors, 0, JSON.stringify(last));
      assert.notEqual(last.status, 'error');
      return last;
    };
  }
  const user = (userId, fields = {}) => User.create({ botId, userId, isSubscribed: true, loyaltyStartedAt: started(), ...fields });
  const put = (period, code) => LoyaltyPromoCode.create({ botId, period, code });
  const issued = () => LoyaltyPromoCode.countDocuments({ botId, activated: true });

  test('Go sweep defers only verified users, retries empty stock, and repairs stale flags', async () => {
    const run = await setup();
    await user(1, { loyaltyRewards: { '1m': true } });
    assert.equal((await run()).deferred, 0);
    await put('1m', 'refill');
    assert.equal((await run()).deferred, 0);
    assert.equal(await issued(), 1);
    assert.equal((await run()).deferred, 1);
    await User.updateOne({ botId, userId: 1 }, { $unset: { 'loyaltyRewards.1m': 1 } });
    assert.equal((await run()).deferred, 0);
    assert.equal((await User.findOne({ botId }).lean()).loyaltyRewards['1m'], true);
    assert.equal(await issued(), 1);
  });

  test('Go sweep revisits changed clocks, paused users, custom periods and disabled schedules', async () => {
    const run = await setup();
    await user(1, { pausedTime: 180000 });
    await put('1m', 'built-in');
    await run();
    assert.equal((await run()).deferred, 1);
    assert.equal(await issued(), 0);
    await User.updateOne({ botId }, { pausedTime: 0 });
    assert.equal((await run()).deferred, 0);
    assert.equal(await issued(), 1);
    const period = 'period-0123456789abcdef01234567';
    await put(period, 'custom');
    await LoyaltyConfig.updateOne({ botId }, { $set: { ['periodSettings.' + period]: {
      duration: { unit: 'minute', amount: 2 }, enabled: true,
    } } });
    assert.equal((await run()).deferred, 0);
    assert.equal(await issued(), 2);
    await User.updateOne({ botId }, { isSubscribed: false });
    assert.equal((await run()).total, 0);
    await User.updateOne({ botId }, { isSubscribed: true });
    assert.equal((await run()).deferred, 0);
    assert.equal((await run()).deferred, 1);
    await LoyaltyConfig.updateOne({ botId }, { autoCheck: false });
    assert.equal((await run()).status, 'disabled');
    await LoyaltyConfig.updateOne({ botId }, { autoCheck: true });
    assert.equal((await run()).deferred, 0);
  });

  test('late ticks after bot deactivation never award new vouchers', async () => {
    const run = await setup();
    await user(1);
    await put('1m', 'paused');
    await Bot.updateOne({ id: botId }, { isActive: false });
    assert.equal((await run()).status, 'disabled');
    assert.equal(await issued(), 0);
    await Bot.updateOne({ id: botId }, { isActive: true });
    assert.equal((await run()).checked, 1);
    assert.equal(await issued(), 1);
  });

  test('Go skips malformed legacy records without blocking later eligible users', async () => {
    await setup();
    await User.collection.insertOne({ botId, userId: 1, isSubscribed: true, loyaltyStartedAt: 'bad-date' });
    await user(2);
    await put('1m', 'valid');
    const result = await service().sweepBatch(botId, 50);
    assert.equal(result.errors, 1);
    assert.equal(result.checked, 2);
    assert.equal(result.status, 'completed');
    assert.equal((await LoyaltyPromoCode.findOne().lean()).activatedBy, 2);
  });

  test('Go keyset sweep finishes a bounded cohort before processing new members', async () => {
    const run = await setup(2);
    for (const id of [1, 2, 3]) await user(id, { loyaltyStartedAt: new Date() });
    const first = await run();
    assert.equal(first.status, 'running');
    assert.equal(first.total, 3);
    assert.equal(first.checked, 2);
    await user(4, { loyaltyStartedAt: new Date() });
    const last = await run();
    assert.equal(last.status, 'completed');
    assert.equal(last.checked, 3);
    assert.equal(last.currentUser, 3);
    assert.equal((await run()).total, 4);
    assert.equal((await run()).deferred, 3);
  });
}

module.exports = { registerSweepCases };
