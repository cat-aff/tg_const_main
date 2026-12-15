const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const root = path.resolve(__dirname, '../..');
const buttons = ['Продовжити', '🎁 СИСТЕМА ЛОЯЛЬНОСТІ'];
const oldReplies = ['Чудово! Завдання виконано.', 'Спробуй ще раз.'];
const acceptedInputs = {
  'backend/telegramScenario.js': buttons,
  'backend-go/internal/scenario/replay.go': buttons,
  'backend-go/internal/studio/projection.go': oldReplies,
  'demo/src/bot-copy.js': oldReplies,
};

// Heuristic for accidentally reintroducing Ukrainian copy, including words
// spelled entirely with letters shared by both languages.
const ukrainian = /[іїєґ]|вдалося|спробуй|повернув|завантаж|посилання|налашту|не знайдено|запит|некоректн|джерело|обмежено|подарунок|завдання|користувач|помилк|продовжити|недоступний|учасник|переможець|вимкнено|тимчасово/iu;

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

test('backend templates use Russian and keep legacy input compatibility', () => {
  const issues = [];
  const files = [...sources('backend'), ...sources('backend-go'), 'demo/src/bot-copy.js',
    ...sources('demo/server/projection'), 'demo/server/snapshot-summary.js'];
  for (const file of files) {
    let source = fs.readFileSync(path.join(root, file), 'utf8');
    // Allow each old phrase once in its input adapter.
    for (const phrase of acceptedInputs[file] ?? []) source = source.replace(phrase, '');
    source.split('\n').forEach((line, i) => {
      if (!line.trimStart().startsWith('//') && ukrainian.test(line)) issues.push(file + ':' + (i + 1));
    });
  }
  assert.deepEqual(issues, []);
});
