// Read-only compatibility check for a local, token-replaced development copy.
// No live bot client or writes. Only aggregate counts go to stdout.
const { MongoClient } = require('mongodb');
const { isDeepStrictEqual } = require('node:util');
const { startLocalGo } = require('./localGo');
const { createGoClient } = require('../goClient');
const { studioBot, toEditorState } = require('../studioScenario');

const database = 'tg_const_main_clone';
const uri = 'mongodb://127.0.0.1:27017/' + database + '?directConnection=true';

async function compareReports(db, bots, post) {
  const { snapshotSummary, snapshotOverview } = await import('../../demo/server/snapshot-summary.js');
  const latest = await db.collection('dailyuseractivities').findOne({}, { sort: { date: -1 }, projection: { date: 1 } });
  const end = latest.date.toISOString().slice(0, 10);
  const reference = await snapshotOverview(db, end);
  const presets = await post('/reports/overview', { end });
  const counts = { end, checked: 0, differences: 0 };
  function compare(node, go) {
    counts.checked++;
    node.daily.sort((a, b) => a.when.localeCompare(b.when));
    if (!isDeepStrictEqual(node, go)) counts.differences++;
  }
  for (const [from, report] of Object.entries(reference)) compare(report, presets[from]);
  const start = Object.keys(reference).sort()[0];
  for (const bot of ['', ...bots.map(doc => doc.id)]) {
    const input = { start, end, bot };
    compare(await snapshotSummary(db, new URLSearchParams(input)), await post('/reports/summary', input));
  }
  return counts;
}

async function compareScenarios(bots, post) {
  const counts = {
    bots: bots.length, legacy: 0, studio: 0, opens: 0, transitions: 0, nested: 0,
    quizzes: 0, questions: 0, trivia: 0, negativeCases: 0, incomplete: 0, differences: 0,
  };
  for (const doc of bots) {
    const legacy = doc.editorState;
    const projected = await studioBot(doc);
    const variants = legacy.studio?.blocks?.length ? [legacy] :
      [legacy, toEditorState(projected.blocks, {}, 1)];
    for (const state of variants) {
      const blocks = state.studio?.blocks || state.blocks;
      const ids = new Set(blocks.map(b => String(b.id)));
      const connections = new Map(state.connections.map(c => [
        JSON.stringify([String(c.from.blockId), String(c.from.buttonId)]), String(c.to),
      ]));
      const updates = [{ text: '/start' }];
      const expected = ['start'];
      for (const block of blocks) {
        if (block.type === 'quiz' || block.type === 'trivia') continue;
        const seen = new Set();
        for (const button of block.buttons || []) {
          const label = button.label ?? button.text;
          if (!label || button.url || (button.action && button.action !== 'transition') ||
            (button.placement ?? block.keyboardMode) === 'inline' || seen.has(label)) continue;
          seen.add(label);
          const target = String(button.target ?? connections.get(JSON.stringify([String(block.id), String(button.id)])));
          if (!ids.has(target)) continue;
          updates.push({ text: '/start compare:' + block.id }, { text: label });
          expected.push(String(block.id), target);
          counts.transitions++;
          if (block.id !== 'start') counts.nested++;
        }
      }
      // Submit known correct answers offline, one independent deep link per block.
      const checks = [], failures = [], negative = [];
      for (const block of blocks) {
        if (!['quiz', 'trivia'].includes(block.type)) continue;
        const answers = block.type === 'trivia'
          ? [block.correctAnswerVariants?.[0] ?? block.answer?.split(',')[0]]
          : (block.questions || []).map(q => q.options?.[q.correct] ?? q.buttons?.find(b => b.isCorrect)?.text);
        if (!answers.length || answers.some(value => !value?.trim())) {
          counts.incomplete++;
          continue;
        }
        updates.push({ text: '/start compare:' + block.id }, ...answers.map(text => ({ text })));
        checks.push({ index: updates.length - 1, type: block.type, count: answers.length });
        const first = block.questions?.[0];
        const incorrect = block.type === 'trivia' ? 'no-such-answer-check'
          : first.options?.find((text, i) => i !== first.correct && text !== answers[0]) ??
            first.buttons?.find(button => !button.isCorrect && button.text !== answers[0])?.text;
        if (incorrect) {
          negative.push({ text: '/start compare:' + block.id }, { text: incorrect },
            ...answers.slice(1).map(text => ({ text })));
          failures.push({ index: negative.length - 1, type: block.type, correct: answers.length - 1 });
          counts.negativeCases++;
        } else counts.incomplete++;
        if (block.type === 'quiz') {
          counts.quizzes++;
          counts.questions += answers.length;
        } else counts.trivia++;
      }
      counts[state.studio ? 'studio' : 'legacy']++;
      try {
        const { steps } = await post('/scenario/replay', { editorState: state, updates });
        if (steps[0]?.kind === 'block' && steps[0].blockId === 'start') counts.opens++;
        counts.differences += expected.filter((id, i) => steps[i]?.blockId !== id).length;
        counts.differences += Math.abs(steps.length - updates.length);
        if (negative.length) {
          const failed = await post('/scenario/replay', { editorState: state, updates: negative });
          for (const check of failures) {
            const result = failed.steps[check.index];
            if (result?.kind !== check.type || result.success !== false ||
                check.type === 'quiz' && result.correctAnswers !== check.correct) counts.differences++;
          }
        }
        for (const check of checks) {
          const result = steps[check.index];
          if (result?.kind !== check.type || !result.success ||
              check.type === 'quiz' && (result.correctAnswers !== check.count || result.percentage !== 100)) {
            counts.differences++;
          }
        }
      } catch (error) {
        if (error.statusCode !== 400) throw error;
        counts.differences++;
      }
    }
  }
  return counts;
}

async function main() {
  const client = new MongoClient(uri, { serverSelectionTimeoutMS: 3000 });
  let server;
  try {
    const db = client.db(database);
    const collection = db.collection('bots');
    if (await collection.findOne({ token: { $not: /^test-\d+$/ } }, { projection: { _id: 1 } })) {
      throw new Error('Expected only test tokens');
    }
    const bots = await collection.find({}, { projection: { id: 1, editorState: 1, isActive: 1 } }).toArray();
    if (!bots.length) throw new Error('Empty copy');
    server = startLocalGo(uri, database);
    const send = createGoClient(await server.ready());
    const post = (path, input) => send(path, input, database);
    const scenarios = await compareScenarios(bots, post);
    console.log({ scenarios });
    const reports = await compareReports(db, bots, post);
    console.log({ reports });
    if (scenarios.incomplete || scenarios.differences || reports.differences || scenarios.opens !== scenarios.legacy + scenarios.studio) process.exitCode = 1;
  } finally {
    await server?.stop();
    await client.close();
  }
}

main().catch(error => {
  console.error('Clone check failed', error.name, error.code, error.stack?.split('\n')[1]?.trim());
  process.exitCode = 1;
});
