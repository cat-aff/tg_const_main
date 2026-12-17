// Same rules as the Go worker. Only display strings are checked.
const rules = require('../backend-go/internal/botcopy/rules.json');
const letters = new RegExp('[' + rules.letters + ']', 'iu');
const words = new Set(rules.words.split(' '));

function ukrainian(text) {
  if (typeof text !== 'string') return false;
  return Object.hasOwn(rules.replacements, text.trim()) || letters.test(text) ||
    (text.toLowerCase().match(/[а-яё]+/gu) || []).some(word => words.has(word));
}

function safe(text, fallback = '') {
  return ukrainian(text) ? fallback : text;
}

function checkBlock(block, legacy = false) {
  let valid = true;
  function check(text) {
    if (typeof text !== 'string') return text;
    if (legacy && Object.hasOwn(rules.replacements, text.trim())) return rules.replacements[text.trim()];
    if (ukrainian(text)) valid = false;
    return text;
  }
  function fields(row, ...keys) {
    for (const key of keys) {
      if (typeof row?.[key] === 'string') row[key] = check(row[key]);
    }
  }
  for (const key of ['success', 'failure', 'successMessage', 'failureMessage', 'finalSuccessMessage', 'finalFailureMessage']) {
    if (legacy && ukrainian(block[key])) block[key] = '';
    else fields(block, key);
  }
  // Internal block titles are not messages. Publish only a safe menu label.
  if (block.command) {
    block.description = [block.description, block.name, block.title].find(
      label => typeof label === 'string' && label.trim() && !ukrainian(label)
    ) || String(block.command).trim().replace(/^\//, '');
  }
  fields(block.replyKeyboard, 'input_field_placeholder');
  for (const row of [block, ...(block.questions || [])]) {
    fields(row, 'text', 'message');
    for (const button of row.buttons || []) fields(button, 'text', 'label', 'forwardText', 'value', 'query');
    if (Array.isArray(row.options)) row.options = row.options.map(check);
  }
  return valid;
}

// Work only on the worker's private copy. Keep the same IDs and commands
// when a legacy block needs editing, without executing a broken quiz.
function prepare(state) {
  for (const source of [state, state.studio]) {
    if (!Array.isArray(source?.blocks)) continue;
    source.blocks = source.blocks.map(block => checkBlock(block, true) ? block : {
      id: block.id, command: block.command, type: block.id === 'start' ? 'start' : 'message',
      text: rules.unavailable, message: rules.unavailable, buttons: [], questions: [],
    });
  }
}

function displayPerson(person) {
  const display = { ...person, project: safe(person.project), username: safe(person.username) };
  if (ukrainian(person.firstName) || ukrainian(person.lastName)) display.firstName = display.lastName = '';
  return display;
}

module.exports = { displayPerson, ukrainian, safe, prepare, checkBlock, validation: rules.validation };
