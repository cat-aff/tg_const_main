import test from 'node:test';
import assert from 'node:assert/strict';
import { activeScenario } from '../src/campaign-archive.js';
import { reachableScenario } from '../src/flow-links.js';
import { buttonProblem, firstButtonProblem } from '../src/telegram-keyboard.js';
import { t } from '../src/i18n.js';

test('the unfinished button is reported instead of the working bonus link', () => {
  const bonus = { id: 'bonus', label: '➡️ Бонусы', target: '2', action: 'transition' };
  const extra = { id: 'extra', label: 'Новая кнопка', target: '' };
  const blocks = [
    { id: 'start', type: 'start', buttons: [bonus, { label: 'Old', target: 'archived' }, extra] },
    { id: '2', title: 'Повідомлення 2', type: 'message', buttons: [] },
    { id: 'archived', type: 'message', buttons: [] },
    { id: 'orphan', type: 'message', buttons: [{ label: '' }] },
  ];
  const active = reachableScenario(activeScenario(blocks, { archived: {} }));
  const targets = new Set(active.map(block => block.id)).add('loyalty');
  const issue = firstButtonProblem(active, targets);
  assert.equal(issue.block.id, 'start');
  assert.equal(issue.button.id, 'extra');
  assert.match(t(issue.reason, {}, 'ru'), /Выберите блок/);
  assert.match(t(issue.reason, {}, 'en'), /destination block/);
  extra.target = 'loyalty';
  assert.equal(firstButtonProblem(active, targets), undefined);
  assert.equal(bonus.target, '2');
});

test('button feedback respects actions without a scenario destination', () => {
  const label = 'Weekly бонусы';
  const targets = new Set();
  assert.equal(buttonProblem({ label, target: 'url', url: 'https://example.com' }, targets), '');
  assert.equal(buttonProblem({ label, action: 'disabled' }, targets), '');
  assert.equal(buttonProblem({ label, action: 'copy_text', value: '123' }, targets), '');
  assert.equal(buttonProblem({ label: '  ' }, targets), 'Введіть текст кнопки.');
  assert.equal(buttonProblem({ label, action: 'web_app', url: 'http://example.com' }, targets), 'Перевірте посилання кнопки.');
});
