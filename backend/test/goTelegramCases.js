const { test } = require('node:test');
const assert = require('node:assert/strict');
const { tmpdir } = require('node:os');
const { join } = require('node:path');
const { mkdtemp, writeFile, rm } = require('node:fs/promises');
const { createGoTelegram } = require('../goTelegram');
const { createStudioRuntime, formatLegacyMessage, sendTelegramMessage } = require('../telegramScenario');
const { dependencies, replayStudioQuiz, telegramRecorder } = require('./studioQuizFixture');

const botId = 'pilot';
const config = () => ({ ...process.env, GO_TELEGRAM_BOTS: 'other, pilot' });
const bridge = () => createGoTelegram(config(), botId);

function registerTelegramCases() {
  test('published Studio quiz uses Go render and delivery plans with the existing Telegram handler', async t => {
    assert.equal(createGoTelegram({}, botId), null);
    assert.equal(createGoTelegram({ GO_TELEGRAM_BOTS: 'other' }, botId), null);
    const warnings = t.mock.method(console, 'warn', () => {});
    const fixture = { botId, claimQuizPromoCode: async () => 'TEST-CODE' };
    const baseline = await replayStudioQuiz(fixture);
    const result = await replayStudioQuiz({ ...fixture, env: config() });
    assert.deepEqual(result.updates, baseline.updates);
    assert.equal(warnings.mock.callCount(), 0, 'unexpected Node fallback');
  });

  test('Go matches mixed keyboard layout, URLs, legacy HTML and callback descriptors', async t => {
    const warnings = t.mock.method(console, 'warn', () => {});
    const go = bridge();
    const [rules, { messageParts }] = await dependencies;
    const block = { id: 'меню<&>\u2028', replyColumns: 1, inlineColumns: 3, systemKeyboardMode: 'inline',
      replyKeyboard: { one_time_keyboard: true }, returnToStart: true, successTarget: 'ok',
      questions: [{ options: ['Так', 'Ні'] }, { options: ['Ще', 'Далі'] }], buttons: [
        { id: 'quiz', label: 'Квіз', placement: 'inline', target: 'q', style: 'primary', icon_custom_emoji_id: '42' },
        { id: 'app', label: 'Грати', action: 'web_app', url: 'https://example.test/грати' },
        { id: 'link', label: 'Сайт', action: 'url', url: 'https://example.test?utm=one&token=%2f#top',
          referral: { replace: true, parameters: [{ key: 'utm', value: 'тест + 2' }] } },
        { id: 'copy', label: 'Копіювати', action: 'copy_text', value: 'TEST-CODE' },
        { id: 'later', label: 'Згодом', action: 'disabled' },
      ] };
    const runtime = () => createStudioRuntime({ blocks: [block], revision: 42 }, rules, messageParts);
    const node = runtime(), migrated = runtime();
    const text = '**Тут [перейти](https://приклад.укр/1?x=а&y=2) _тест_**';
    for (const options of [{ questionIndex: 0 }, { questionIndex: 1 }, { back: true, onComplete: true, succeeded: true }]) {
      const result = await migrated.render(block, options, text, true, go);
      assert.deepEqual(result.navigation, node.keyboard(block, options));
      assert.equal(result.html, node.format(text, true));
      for (const { callback_data: key } of result.navigation.inlineKeyboard.flat()) {
        if (key) assert.deepEqual(migrated.callback(key), node.callback(key));
      }
    }
    const legacy = '[Клік](example.test) <код> [x](data:text/html,hi)';
    assert.equal((await go.render({ text: legacy, legacy: true })).html, formatLegacyMessage(legacy));
    assert.equal(warnings.mock.callCount(), 0);
  });

  test('Go and Node plan identical Telegraf messages, media groups, timeouts and partial failures', async t => {
    const warnings = t.mock.method(console, 'warn', () => {});
    const uploadsDir = await mkdtemp(join(tmpdir(), 'telegram-plan-'));
    t.after(() => rm(uploadsDir, { recursive: true, force: true }));
    const files = await Promise.all(['image/png', 'video/mp4', 'audio/mpeg', 'text/plain'].map(async (mimetype, i) => {
      const filename = 'файл-' + i;
      await writeFile(join(uploadsDir, filename), '');
      return { filename, mimetype };
    }));
    const go = bridge();
    const mixed = { keyboard: [[{ text: 'Тест' }]], inlineKeyboard: [[{ text: 'OK', callback_data: 'test' }]],
      replyOptions: { selective: true, force_reply: true, resize_keyboard: false, input_field_placeholder: '🎁'.repeat(70) } };
    const plain = { keyboard: [], inlineKeyboard: [] };
    const invalid = [{ filename: '../other' }, { filename: 'missing' }, { filename: '..' }];
    for (const [html, media, options, failAt, code] of [
      ['<b>Тест</b>', files.slice(0, 1), mixed],
      ['<i>' + '🎁'.repeat(512) + '</i>', files.slice(2, 3), plain],
      ['🎁'.repeat(513), files.slice(1, 2), mixed],
      ['<b>' + 'x'.repeat(4095) + '🎁&amp;</b>', invalid, { ...plain, removeReply: true }],
      ['', [...Array(11).fill(files[0]), ...files], plain],
      ['Альбом', files, mixed, 3, 400],
      ['Альбом', files, mixed, 2, 403],
      ['Текст', [], mixed, 2, 400],
      ['Текст', files, mixed, 3, 500],
    ]) {
      async function record(deliver) {
        const { ctx, calls } = telegramRecorder();
        const timeouts = [];
        const send = async (fn, timeout) => {
          timeouts.push(timeout);
          await fn();
          if (calls.length === failAt) throw Object.assign(new Error('Telegram'), { response: { error_code: code } });
        };
        let errorCode;
        try {
          await deliver(ctx, html, media, { ...options, uploadsDir, send });
        } catch (error) {
          errorCode = error.response.error_code;
        }
        return { calls, timeouts, errorCode };
      }
      assert.deepEqual(await record(go.send), await record(sendTelegramMessage));
    }
    assert.equal(warnings.mock.callCount(), 0);
  });

  test('unavailable planner falls back before sending and uses original callback keys', async t => {
    const warnings = t.mock.method(console, 'warn', () => {});
    const env = { ...config(), GO_REWARDS_KEY: 'wrong'.repeat(10) };
    await replayStudioQuiz({ botId, env, claimQuizPromoCode: async () => 'TEST-CODE' });
    assert.ok(warnings.mock.callCount() >= 2);
  });
}

module.exports = { registerTelegramCases };
