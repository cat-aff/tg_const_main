const { createGoClient, botList } = require('./goClient');
const { availableFiles, sendTelegramMessage } = require('./telegramScenario');

const singleMedia = new Set(['replyWithPhoto', 'replyWithVideo', 'replyWithAudio', 'replyWithDocument']);

// Resolve the plan against files approved by Node before the first send.
// Neither paths nor arbitrary Telegraf methods can be supplied by a plan.
function prepare(plan, files) {
  const sources = new Map(files.map(({ filename, path }) => [filename, { filename, source: path }]));
  function operation({ method, text, media, options, timeoutMs }, textOnly) {
    if (method === 'reply' && typeof text === 'string') {
      return { invoke: ctx => ctx.reply(text, options), timeoutMs };
    }
    if (textOnly || !media?.length) throw new Error('Invalid Telegram operation');
    const items = media.map(({ type, filename }) => {
      if (!sources.has(filename)) throw new Error('Unknown Telegram upload');
      return { type, media: sources.get(filename) };
    });
    if (method === 'replyWithMediaGroup') {
      return { invoke: ctx => ctx.replyWithMediaGroup(items), timeoutMs, media: true };
    }
    if (!singleMedia.has(method) || items.length !== 1) throw new Error('Invalid Telegram method');
    return { invoke: ctx => ctx[method](items[0].media, options), timeoutMs, media: true };
  }
  if (!plan.operations?.length) throw new Error('Empty Telegram plan');
  const operations = plan.operations.map(op => operation(op, false));
  const fallback = (plan.fallback || []).map(op => operation(op, true));
  if (operations.some(op => op.media) && !fallback.length) throw new Error('Missing media fallback');
  return { operations, fallback };
}

// Only send the displayed question's choices. Preserve the index for the
// callback hash without forwarding correct answers or the rest of the quiz.
function renderInput(input) {
  if (!input.navigation) return input;
  const { block, revision, options } = input.navigation;
  const { id, buttons, keyboardMode, systemKeyboardMode, keyboardColumns,
    replyColumns, inlineColumns, replyKeyboard, successTarget, returnToStart } = block;
  const questions = [];
  const index = options.questionIndex;
  if (index !== undefined) questions[index] = { options: block.questions[index].options };
  return { ...input, navigation: { revision, options, block: {
    id, buttons, keyboardMode, systemKeyboardMode, keyboardColumns, replyColumns, inlineColumns,
    replyKeyboard, successTarget, returnToStart, questions,
  } } };
}

function createGoTelegram(env, botId) {
  if (!botList(env.GO_TELEGRAM_BOTS).has(String(botId))) return null;
  const post = createGoClient(env, 2000);
  return {
    async render(input) {
      try {
        const result = await post('/telegram/render', renderInput(input));
        const layout = result.navigation;
        if (typeof result.html !== 'string' || (input.navigation &&
            (!Array.isArray(layout?.keyboard) || !Array.isArray(layout?.inlineKeyboard) ||
             layout.inlineKeyboard.flat().some(button => button.callback_data && !layout.callbacks?.[button.callback_data])))) {
          throw new Error('Invalid Telegram render');
        }
        return result;
      } catch {
        console.warn('Telegram rendering unavailable, using Node');
        return null;
      }
    },
    async send(ctx, html, files, transport) {
      const { keyboard, inlineKeyboard, replyOptions, removeReply, uploadsDir, send = fn => fn() } = transport;
      let plan;
      try {
        const verified = availableFiles(files, uploadsDir);
        const result = await post('/telegram/plan', { html, keyboard, inlineKeyboard, replyOptions, removeReply,
          files: verified.map(({ filename, mimetype }) => ({ filename, mimetype })) });
        plan = prepare(result, verified);
      } catch {
        console.warn('Telegram planning unavailable, using Node');
        return sendTelegramMessage(ctx, html, files, transport);
      }
      // Never restart a delivery after a partial send. A rejected upload may
      // switch to text exactly once, just as in sendTelegramMessage.
      const execute = op => send(() => op.invoke(ctx), op.timeoutMs);
      for (const op of plan.operations) {
        try {
          await execute(op);
        } catch (error) {
          if (!op.media || error.response?.error_code !== 400) throw error;
          for (const message of plan.fallback) await execute(message);
          return;
        }
      }
    },
  };
}

module.exports = { createGoTelegram };
