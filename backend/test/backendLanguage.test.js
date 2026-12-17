const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const root = path.resolve(__dirname, '../..');
const { checkBlock, prepare, displayPerson, ukrainian } = require('../botLanguage');
const rules = require('../../backend-go/internal/botcopy/rules.json');

test('legacy routing and rendered labels use the same Russian copy', () => {
  const block = { id: 'start', buttons: [{ text: 'Продовжити', id: 8, url: 'https://example.org/акції' }] };
  const quiz = { id: 'quiz', type: 'quiz', questions: [{ options: ['Так', 'Ні'] }], failure: 'Спробуй ще раз.' };
  const state = { blocks: [block], studio: { blocks: [quiz, { id: 'b', text: 'Отримати подарунок' }] } };
  prepare(state);
  assert.deepEqual(block.buttons, [{ text: 'Продолжить', id: 8, url: 'https://example.org/акції' }]);
  assert.deepEqual(quiz.questions[0].options, ['Да', 'Нет']);
  assert.equal(quiz.failure, '');
  assert.equal(state.studio.blocks[1].text, rules.unavailable);
  assert.equal(displayPerson({ firstName: 'Іван', username: 'test' }).firstName, '');
  assert.equal(checkBlock({ replyKeyboard: { input_field_placeholder: 'Введіть відповідь' } }), false);
  assert.equal(checkBlock({ answer: 'Київ', text: 'Как получить бонус?' }), true);
  for (const text of [...Object.values(rules.replacements), rules.unavailable, rules.validation]) {
    assert.equal(ukrainian(text), false, text);
  }
});
test('editor titles never replace valid Telegram command descriptions or block English labels', () => {
  const block = { command: 'bonuses', title: 'Повідомлення 2', description: 'Бонусы', buttons: [{ label: 'Weekly бонусы' }] };
  assert.equal(checkBlock(block), true);
  assert.equal(block.description, 'Бонусы');
  const legacy = { command: '/bonuses', name: 'Повідомлення 2', message: 'Выбери бонус' };
  prepare({ blocks: [legacy] });
  assert.equal(legacy.description, 'bonuses');
  assert.equal(legacy.message, 'Выбери бонус');
  assert.equal(checkBlock({ ...block, buttons: [{ label: 'Отримати бонус' }] }), false);
});

const oldReplies = rules.oldResults;
const acceptedInputs = {
  'demo/src/bot-copy.js': oldReplies,
};

// Heuristic for accidentally reintroducing Ukrainian copy, including words
// spelled entirely with letters shared by both languages.
const markers = /[іїєґ]|вдалося|спробуй|повернув|завантаж|посилання|налашту|не знайдено|запит|некоректн|джерело|обмежено|подарунок|завдання|користувач|помилк|продовжити|недоступний|учасник|переможець|вимкнено|тимчасово/iu;

function* sources(folder) {
  for (const entry of fs.readdirSync(path.join(root, folder), { withFileTypes: true })) {
    const file = folder + '/' + entry.name;
    if (entry.isDirectory() && !['test', 'testdata', 'node_modules', 'build', 'uploads', 'backups', 'vendor'].includes(entry.name)) {
      yield* sources(file);
    } else if (entry.isFile() && /\.(js|go)$/.test(file) && !file.endsWith('_test.go')) {
      yield file;
    }
  }
}

test('backend templates and system buttons use Russian', () => {
  const issues = [];
  const files = [...sources('backend'), ...sources('backend-go'), 'demo/src/bot-copy.js',
    ...sources('demo/server/projection'), 'demo/server/snapshot-summary.js'];
  for (const file of files) {
    let source = fs.readFileSync(path.join(root, file), 'utf8');
    // Allow each old phrase once in its input adapter.
    for (const phrase of acceptedInputs[file] ?? []) source = source.replace(phrase, '');
    source.split('\n').forEach((line, i) => {
      if (!line.trimStart().startsWith('//') && markers.test(line)) issues.push(file + ':' + (i + 1));
    });
  }
  assert.deepEqual(issues, []);
});
