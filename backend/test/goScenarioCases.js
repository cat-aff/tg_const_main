const { test } = require('node:test');
const assert = require('node:assert/strict');
const { createGoClient } = require('../goClient');
const { PromoCode, QuizStats } = require('../models');
const { replayStudioQuiz } = require('./studioQuizFixture');

function registerScenarioCases() {
  test('replay the exact callbacks captured from the Node Telegram handler without side effects', async () => {
    const post = createGoClient(process.env);
    const input = await replayStudioQuiz({ botId: 'pilot', claimQuizPromoCode: async () => 'TEST-CODE' });
    await PromoCode.create({ botId: 'pilot', quizId: 'quiz-1', code: 'offline' });
    const replay = data => post('/scenario/replay', data);
    const { steps } = await replay(input);
    assert.deepEqual(steps, [
      { kind: 'block', blockId: 'start' },
      { kind: 'question', blockId: 'quiz-1', questionIndex: 0 },
      { kind: 'ignored', blockId: 'quiz-1' },
      { kind: 'quiz', blockId: 'quiz-1', success: true, correctAnswers: 1, totalQuestions: 1, percentage: 100 },
      { kind: 'block', blockId: 'done' },
    ]);
    const repeated = await replay({ ...input, completedQuizzes: ['quiz-1'] });
    assert.equal(repeated.steps[1].kind, 'already_completed');
    input.editorState.studio.revision++;
    const changed = await replay(input);
    assert(changed.steps.slice(1).every(step => step.kind === 'ignored' && step.blockId === 'start'));
    assert.equal(await QuizStats.countDocuments(), 0);
    assert.equal(await PromoCode.countDocuments({ activated: true }), 0);
    await assert.rejects(replay({ editorState: {}, updates: [] }), { statusCode: 400 });
  });

  test('legacy numeric connections and Cyrillic trivia are replayable without Studio metadata', async () => {
    const post = createGoClient(process.env);
    const editorState = {
      blocks: [
        { id: 'start', type: 'start', buttons: [{ id: 17, text: 'Вопрос' }] },
        { id: 42, type: 'trivia', correctAnswerVariants: ['Київ', 'Киев'] },
      ],
      connections: [{ from: { blockId: 'start', buttonId: 17 }, to: 42 }],
    };
    const updates = ['/start', 'Вопрос', 'нет', '  КИЇВ  '].map(text => ({ text }));
    const { steps } = await post('/scenario/replay', { editorState, updates });
    assert.equal(steps[1].blockId, '42');
    assert.equal(steps[2].success, false);
    assert.equal(steps[3].success, true);
    assert.equal(steps[3].blockId, 'start');
  });
}

module.exports = { registerScenarioCases };
