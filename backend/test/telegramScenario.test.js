const assert = require('node:assert/strict');
const { mkdtemp, rm, writeFile } = require('node:fs/promises');
const { tmpdir } = require('node:os');
const { join } = require('node:path');
const { test } = require('node:test');
const {
  callbackMatches, createStudioRuntime, formatLegacyMessage, formatStudioMessage, isSystemLabel, sendTelegramMessage, telegramResultMessage,
} = require('../telegramScenario');
const { formatLoyaltyMessage, loyaltyNavigation } = require('../telegramLoyalty');

const { dependencies, telegramRecorder, replayStudioQuiz } = require('./studioQuizFixture');

test('renders authored styles and URL labels without letting HTML or unsafe URLs escape', async () => {
  const [, { messageParts }] = await dependencies;
  assert.equal(formatStudioMessage('**жирний _курсив_ `<код>`**', true, messageParts),
    '<b>жирний </b><b><i>курсив</i></b><b> </b><code>&lt;код&gt;</code>');
  assert.equal(formatStudioMessage('++підкреслено++ ~~видалено~~ [<мітка>](https://example.test?q=a&z=b)', true, messageParts),
    '<u>підкреслено</u> <s>видалено</s> <a href="https://example.test/?q=a&amp;z=b">&lt;мітка&gt;</a>');
  assert.equal(formatStudioMessage('**plain** <b> [bad](javascript:alert)', false, messageParts),
    '**plain** &lt;b&gt; [bad](javascript:alert)');
  assert.equal(formatLegacyMessage('[Перейти](example.test) [x](data:text/plain,a) <b>'),
    '<a href="https://example.test/">Перейти</a> [x](data:text/plain,a) &lt;b&gt;');
});

test('builds valid Telegram button payloads and stays within the callback byte limit', async () => {
  const [rules, { messageParts }] = await dependencies;
  const block = {
    id: '🎁'.repeat(60),
    inlineColumns: 3,
    replyColumns: 1,
    systemKeyboardMode: 'inline',
    replyKeyboard: { resize_keyboard: false, one_time_keyboard: true },
    questions: [{ options: ['відповідь', 'друга відповідь'] }, { options: ['ще питання'] }],
    buttons: [
      { id: 'reply', label: 'Меню', action: 'transition', target: 'start', style: 'primary' },
      { id: 'link', label: 'Інший сайт', url: 'https://example.test', target: 'url', style: 'success', icon_custom_emoji_id: '123' },
      { id: 'inline', label: 'Перейти', action: 'transition', target: 'quiz', placement: 'inline', style: 'danger' },
      { id: 'copy', label: 'Код', action: 'copy_text', value: 'welcome' },
      { id: 'mini', label: 'Mini', action: 'web_app', url: 'https://example.test/app', placement: 'reply' },
      { id: 'login', label: 'Вхід', action: 'login_url', url: 'https://example.test/oauth', loginBot: '@samplebot',
        forwardText: 'Переслано', requestWriteAccess: true },
      { id: 'switch', label: 'Чати', action: 'switch_inline_query_chosen_chat', query: 'slovo', chatTypes: { allow_user_chats: true } },
      { id: 'disabled', label: 'Пізніше', action: 'disabled' },
    ],
  };
  const runtime = createStudioRuntime({ blocks: [block], revision: 42 }, rules, messageParts);
  const { keyboard, inlineKeyboard, replyOptions } = runtime.keyboard(block, { questionIndex: 0 });
  assert.deepEqual(keyboard, [[{ text: 'Меню', style: 'primary' }], [{ text: 'Mini', web_app: { url: 'https://example.test/app' } }]]);
  assert.deepEqual(replyOptions, { resize_keyboard: false, one_time_keyboard: true });
  const [firstAnswer, , link, transition, copy, login, selection, disabled] = inlineKeyboard.flat();
  assert.deepEqual(link, { text: 'Інший сайт', style: 'success', icon_custom_emoji_id: '123', url: 'https://example.test/' });
  assert.equal(transition.style, 'danger');
  assert.ok(Buffer.byteLength(transition.callback_data, 'utf8') <= 64);
  assert.deepEqual(runtime.callback(transition.callback_data), { type: 'transition', blockId: block.id, buttonId: 'inline', target: 'quiz' });
  assert.deepEqual(copy.copy_text, { text: 'welcome' });
  assert.deepEqual(login.login_url, { url: 'https://example.test/oauth', bot_username: 'samplebot',
    forward_text: 'Переслано', request_write_access: true });
  assert.deepEqual(selection.switch_inline_query_chosen_chat, { query: 'slovo', allow_user_chats: true });
  assert.equal(runtime.callback(disabled.callback_data).type, 'disabled');
  const answer = runtime.callback(firstAnswer.callback_data);
  assert.equal(callbackMatches(answer, block.id, { blockId: block.id, currentQuestionIndex: 0 }), true);
  assert.equal(callbackMatches(answer, block.id, { blockId: block.id, currentQuestionIndex: 1 }), false);
  assert.equal(callbackMatches(answer, 'other', { blockId: block.id, currentQuestionIndex: 0 }), false);
  const republished = createStudioRuntime({ blocks: [block], revision: 43 }, rules, messageParts);
  republished.keyboard(block);
  assert.equal(republished.callback(transition.callback_data), undefined);
});

test('sends Reply and Inline in separate Telegram objects and preserves preferences', async () => {
  const { ctx, calls } = telegramRecorder();
  await sendTelegramMessage(ctx, '<b>Вітаю</b>', [], {
    keyboard: [[{ text: 'Звичайна' }]],
    inlineKeyboard: [[{ text: 'Сайт', url: 'https://example.test/' }]],
    replyOptions: { resize_keyboard: false, one_time_keyboard: true, force_reply: true, input_field_placeholder: 'Напишіть' },
    uploadsDir: tmpdir(),
  });
  assert.equal(calls.length, 3);
  assert.deepEqual(calls[0][2].reply_markup, { keyboard: [[{ text: 'Звичайна' }]],
    resize_keyboard: false, one_time_keyboard: true, input_field_placeholder: 'Напишіть' });
  assert.equal(calls[1][1], '<b>Вітаю</b>');
  assert.equal(calls[0][1], 'Клавиатура');
  assert.deepEqual(calls[1][2].reply_markup, { inline_keyboard: [[{ text: 'Сайт', url: 'https://example.test/' }]] });
  assert.deepEqual(calls[2][2].reply_markup, { force_reply: true, input_field_placeholder: 'Напишіть' });
});

test('loyalty message separates the status and rewards and escapes voucher codes', () => {
  const periods = [
    { id: '1d', name: 'Старт & бонус', duration: { amount: 1, unit: 'day' }, threshold: 1440 * 60000,
      enabled: true, message: '"Награда <тут>\nУсловие "бонус"\n[Условия](https://example.test/)\n"' },
    { id: '7d', duration: { amount: 7, unit: 'day' }, threshold: 7 * 1440 * 60000, enabled: true },
  ];
  const message = formatLoyaltyMessage({
    elapsed: 1441 * 60000, isSubscribed: true, periods,
    vouchers: [{ period: '1d', code: 'A<&>', activatedAt: '2026-12-10T12:00:00.000Z' }],
  });
  assert.match(message, /<b>🎁 Система лояльности<\/b>\n\n📅 Вы с нами: <b>1 день, 1 минута<\/b>\nСтатус: 🟢 Подписан/);
  assert.match(message, /Следующий бонус · 7 дней<\/b>\nОсталось: 5 дней, 23 часа, 59 минут/);
  assert.match(message, /<b>Старт &amp; бонус<\/b> · 10\.12\.2026\nНаграда &lt;тут&gt;\nУсловие "бонус"\n<a href="https:\/\/example\.test\/">Условия<\/a>\n🎫 Промокод: <code>A&lt;&amp;&gt;<\/code>/);
  assert.doesNotMatch(message, /^"$/m);
});

test('loyalty sends one message and reuses the existing Reply keyboard when available', async () => {
  const navigation = {
    keyboard: [[{ text: 'Бонусы' }]], inlineKeyboard: [[{ text: 'Сайт', url: 'https://example.test/' }]],
    replyOptions: { force_reply: true },
  };
  for (const keepReply of [false, true]) {
    const { ctx, calls } = telegramRecorder();
    await sendTelegramMessage(ctx, '<b>Система лояльности</b>', [], loyaltyNavigation(navigation, keepReply));
    assert.equal(calls.length, 1);
    assert.equal(calls[0][1], '<b>Система лояльности</b>');
    assert.deepEqual(calls[0][2].reply_markup, keepReply
      ? { inline_keyboard: navigation.inlineKeyboard }
      : { keyboard: navigation.keyboard, resize_keyboard: true });
  }
});

test('splits long formatted text without breaking an entity or attaching the keyboard twice', async () => {
  const { ctx, calls } = telegramRecorder();
  const text = '<b>' + 'x'.repeat(4095) + '🎁&amp;</b>';
  const inlineKeyboard = [[{ text: 'Сайт', url: 'https://example.test/' }]];
  await sendTelegramMessage(ctx, text, [], { keyboard: [], inlineKeyboard, uploadsDir: tmpdir() });
  assert.equal(calls.length, 2);
  assert.equal(calls[0][1], '<b>' + 'x'.repeat(4095) + '</b>');
  assert.equal(calls[0][2].reply_markup, undefined);
  assert.equal(calls[1][1], '<b>🎁&amp;</b>');
  assert.deepEqual(calls[1][2].reply_markup, { inline_keyboard: inlineKeyboard });
});

test('keeps captions and buttons with single media and sends albums without unsupported markup', async t => {
  const uploadsDir = await mkdtemp(join(tmpdir(), 'studio-media-'));
  t.after(() => rm(uploadsDir, { recursive: true, force: true }));
  const media = [
    { filename: 'photo.jpg', mimetype: 'image/jpeg' },
    { filename: 'video.mp4', mimetype: 'video/mp4' },
    { filename: 'audio.mp3', mimetype: 'audio/mpeg' },
  ];
  await Promise.all(media.map(file => writeFile(join(uploadsDir, file.filename), 'mock')));
  const options = { uploadsDir, keyboard: [], inlineKeyboard: [[{ text: 'Відкрити', url: 'https://example.test/' }]] };
  const single = telegramRecorder();
  await sendTelegramMessage(single.ctx, 'Підпис', media.slice(0, 1), options);
  assert.equal(single.calls[0][0], 'replyWithPhoto');
  assert.equal(single.calls[0][2].caption, 'Підпис');
  assert.deepEqual(single.calls[0][2].reply_markup, { inline_keyboard: options.inlineKeyboard });

  const multiple = telegramRecorder();
  await sendTelegramMessage(multiple.ctx, 'Підпис', media, options);
  assert.deepEqual(multiple.calls.map(call => call[0]), ['replyWithMediaGroup', 'replyWithAudio', 'reply']);
  assert.equal(multiple.calls[0].length, 2);
  assert.equal(multiple.calls[2][1], 'Підпис');
  assert.deepEqual(multiple.calls[2][2].reply_markup, { inline_keyboard: options.inlineKeyboard });

  const missing = telegramRecorder();
  await sendTelegramMessage(missing.ctx, 'Підпис', [{ filename: '../outside', mimetype: 'image/jpeg' }], options);
  assert.deepEqual(missing.calls.map(call => call[0]), ['reply']);
});

test('a published Studio scenario handles a Telegram quiz and its completion callback without a live client', async () => {
  await replayStudioQuiz({ botId: 'fixture-bot', claimQuizPromoCode: async () => 'TEST-CODE' });
});

test('Studio uses Russian results and rejects old Ukrainian system labels', async () => {
  assert.equal(await telegramResultMessage('trivia', 'success', 'Чудово! Завдання виконано.'), 'Отлично! Задание выполнено.');
  assert.equal(await telegramResultMessage('quiz', 'failure', 'Спробуй ще раз.'), '❌ Квест завершен. Попробуйте еще раз!');
  assert.match(await telegramResultMessage('quiz', 'success', 'Мій текст для квізу'), /^Поздравляем!/);
  assert.equal(await telegramResultMessage('quiz', 'success', 'Мой текст'), 'Мой текст');
  assert.equal(isSystemLabel('continue', 'Продовжити'), false);
  assert.equal(isSystemLabel('continue', 'Продолжить'), true);
  assert.equal(isSystemLabel('loyalty', '🎁 СИСТЕМА ЛОЯЛЬНОСТІ'), false);
  assert.equal(isSystemLabel('loyalty', '🎁 СИСТЕМА ЛОЯЛЬНОСТИ'), true);
});
