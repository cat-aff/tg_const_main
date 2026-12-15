const { test } = require('node:test');
const assert = require('node:assert/strict');
const mongoose = require('mongoose');
const { Bot, QuizStats, TriviaStats, PromoCode } = require('../models');
const { createGoClient } = require('../goClient');
const { startLocalGo } = require('../scripts/localGo');
const { replayStudioQuiz } = require('./studioQuizFixture');

const actor = { botId: 'pilot', userId: 5000000001, chatId: -10000000001 };
const sessions = () => mongoose.connection.collection('go_scenario_sessions');
const advance = (post, updateId, update, changes) => post('/scenario/advance', { ...actor, updateId, update, ...changes });

async function publish() {
  const input = await replayStudioQuiz({ botId: actor.botId, claimQuizPromoCode: async () => 'TEST-CODE' });
  await Bot.create({ id: actor.botId, isActive: true, editorState: input.editorState });
  return input;
}

function registerSessionCases(uri) {
  test('navigation persists across Go processes, with atomic duplicate checks and no awards', async t => {
    const { updates } = await publish();
    const post = createGoClient(process.env);
    const worker = startLocalGo(uri(), 'compare', { sessions: true });
    t.after(() => worker.stop());
    const other = createGoClient(await worker.ready());
    await PromoCode.create({ botId: actor.botId, quizId: 'quiz-1', code: 'untouched' });
    async function race(index) {
      const results = await Promise.all(Array.from({ length: 16 }, (_, i) =>
        advance(i % 2 ? post : other, index, updates[index])));
      assert.equal(results.filter(r => r.duplicate).length, 15);
      return results.find(r => r.step).step;
    }
    assert.equal((await race(0)).blockId, 'start');
    assert.equal((await advance(other, 1, updates[1])).step.questionIndex, 0);
    assert.equal((await advance(post, 2, updates[2])).step.kind, 'ignored');
    for (const change of [{ chatId: 123 }, { userId: 123 }]) {
      assert.equal((await advance(post, 3, updates[3], change)).step.kind, 'ignored');
    }
    assert.equal((await race(3)).percentage, 100);
    await worker.stop();
    const restarted = startLocalGo(uri(), 'compare', { sessions: true });
    t.after(() => restarted.stop());
    const fresh = createGoClient(await restarted.ready());
    assert.deepEqual(await advance(fresh, 3, updates[3]), { duplicate: true });
    assert.equal((await advance(fresh, 4, updates[4])).step.blockId, 'done');
    assert.equal((await advance(fresh, 5, { text: '/start ref:quiz-1' })).step.kind, 'already_completed');
    assert.equal(await sessions().countDocuments(), 3);
    assert.equal(await QuizStats.countDocuments(), 0);
    assert.equal(await PromoCode.countDocuments({ activated: true }), 0);
    assert(!JSON.stringify(await sessions().find({}).toArray()).includes('/start'));
  });

  test('sessions require opt-in and valid input, ignore drafts and invalidate old callbacks on publish', async t => {
    const { updates } = await publish();
    const post = createGoClient(process.env);
    const disabled = startLocalGo(uri(), 'compare');
    t.after(() => disabled.stop());
    await assert.rejects(advance(createGoClient(await disabled.ready()), 1, updates[0]), { statusCode: 404 });
    for (const fields of [{ updateId: undefined }, { userId: 0 }, { chatId: 0 }, { update: {} },
      { update: { text: 'a', callbackData: 'b' } }, { botId: 'absent' }]) {
      await assert.rejects(advance(post, 1, updates[0], fields), { statusCode: 400 });
    }
    assert.equal(await sessions().countDocuments(), 0);
    await advance(post, 1, updates[0]);
    await Bot.updateOne({}, { studioDraft: { blocks: [] } });
    assert.equal((await advance(post, 2, updates[1])).step.kind, 'question');
    await Bot.updateOne({}, { $inc: { 'editorState.studio.revision': 1 } });
    assert.equal((await advance(post, 3, updates[3])).step.kind, 'ignored');
    await advance(post, 4, updates[0]);
    assert.equal((await advance(post, 5, updates[1])).step.kind, 'ignored');
    await Bot.updateOne({}, { isActive: false });
    await assert.rejects(advance(post, 6, updates[0]), { statusCode: 400 });
    assert.equal((await sessions().findOne()).last, 5);
  });

  test('legacy checkpoints honor existing results and allow a new Telegram sequence after inactivity', async () => {
    const { botId, userId } = actor;
    const post = createGoClient(process.env);
    const editorState = { blocks: [{ id: 'start' }, { id: 21, type: 'quiz' },
      { id: 22, type: 'trivia' }, { id: 23, type: 'trivia' }, { id: 1757925142179, type: 'message' }] };
    await Bot.create({ id: botId, isActive: true, editorState, updatedAt: new Date() });
    await QuizStats.create({ botId, userId, blockId: '21', correctAnswers: 0, percentage: 0, totalQuestions: 1, completionTime: 1 });
    await TriviaStats.insertMany([22, 23].map(id => ({ botId, userId, blockId: String(id), success: id === 22 })));
    const open = id => advance(post, id, { text: '/start ' + id });
    assert.equal((await open(21)).step.kind, 'already_completed');
    assert.equal((await open(22)).step.kind, 'already_completed');
    assert.equal((await open(23)).step.blockId, '23');
    assert.deepEqual(await open(20), { duplicate: true });
    await sessions().updateOne({}, { $set: { updated: new Date(0) } });
    assert.equal((await open(20)).step.blockId, 'start');
    assert.equal((await advance(post, 24, { text: '/start 1757925142179' })).step.blockId, '1757925142179');
  });
}

module.exports = { registerSessionCases };
