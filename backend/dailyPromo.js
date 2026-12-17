'use strict';
const { setTimeout: sleep } = require('node:timers/promises');
const { randomUUID, createHmac, createHash } = require('node:crypto');
const { requestApprover } = require('./approverReferrals');

function client(endpoint, key, botId, transport = requestApprover) {
  const base = new URL(endpoint);
  if (base.protocol !== 'https:' || base.username || base.password || base.search || base.hash ||
      !base.pathname.endsWith('/') || typeof key !== 'string' || key.length < 32) throw Error('Invalid promo settings');
  return async (action, data = {}) => {
    const result = await transport(new URL(action, base), {
      method: 'POST', signal: AbortSignal.timeout(action === 'media' ? 12000 : 6000),
      ...(action === 'media' && { limit: 50 * 1024 * 1024 }),
      headers: { 'x-promo-media': '1', authorization: 'Bearer ' + key, 'content-type': 'application/json' },
      body: JSON.stringify({ ...data, bot_id: botId }),
    });
    if (!result.ok) throw Error('ApproverBot rejected promo request');
    return action === 'media' ? result.bytes() : result.json();
  };
}

function valid(job, now = Date.now()) {
  return !!job && /^[a-f0-9]{32}$/.test(job.request_id)
    && Date.parse(job.lease_until) > now && Date.parse(job.lease_until) <= now + 45000
    && Date.parse(job.expires_at) > now && ['test', 'subscribers'].includes(job.audience)
    && ['page', 'broadcast', 'both'].includes(job.delivery) && Array.isArray(job.completed)
    && typeof job.page === 'string' && typeof job.message === 'string'
    && Array.isArray(job.buttons) && job.buttons.every(b => typeof b.label === 'string' && /^https:\/\//.test(b.url));
}

async function send(telegram, userId, job) {
  const options = job.buttons.length ? {
    reply_markup: { inline_keyboard: job.buttons.map(b => [{ text: b.label, url: b.url }]) },
  } : {};
  if (!job.media_id) return telegram.sendMessage(userId, job.message, options);
  const method = { photo: 'sendPhoto', video: 'sendVideo', animation: 'sendAnimation' }[job.media_kind];
  return telegram[method](userId, job.media_id, { ...options, caption: job.message });
}

function createPromos({ botId, bot, User, db, blocks, api, testers, allowSubscribers, pageBlockId, pageOnly, fallback, managed, rate = 10 }) {
  const runs = db.collection('promoRuns');
  const recipients = db.collection('promoRecipients');
  const matches = block => block.type === 'message' && !block.promoManual &&
    (pageBlockId ? String(block.id) === pageBlockId : block.dailyPromo === true);
  const hasPage = blocks.some(matches);
  // Legacy blocks contain a literal code. Use neutral copy when the lease ends.
  const unavailable = pageBlockId && !managed ? { page: fallback || 'Сейчас нет активного промокода.', buttons: [] } : null;
  const delay = Math.ceil(1000 / Math.min(20, Math.max(1, Number(rate) || 10)));
  let current = null;
  let sending = null;
  const eligible = { botId, isSubscribed: true, notificationsDisabled: { $ne: true }, promoOptOut: { $ne: true } };
  const report = (job, action, result, stats) => api('receipt', { request_id: job.request_id, action, result, ...stats });

  async function page(userId) {
    const job = current;
    if (!hasPage || (!allowSubscribers && !testers.includes(userId))) return null;
    if (!valid(job) || job.delivery === 'broadcast') return unavailable;
    if (job.audience === 'test' && !testers.includes(userId)) return allowSubscribers ? unavailable : null;
    const user = await User.exists({ botId, userId, isSubscribed: true });
    return user && current === job && valid(job) ? job : unavailable;
  }

  async function broadcast(job) {
    const id = JSON.stringify([botId, job.request_id]);
    const live = () => valid(current) && current.request_id === job.request_id
      && !current.completed.includes('broadcast');
    const filter = { ...eligible, ...(job.audience === 'test' && { userId: { $in: testers } }) };
    if (!await runs.findOne({ _id: id }, { projection: { _id: 1 } })) {
      // Freeze an upper boundary. Each subscriber is checked again immediately before sending.
      const last = await User.findOne(filter).sort({ _id: -1 }).select('_id').lean();
      if (!last) return report(job, 'broadcast', 'missing');
      await runs.updateOne({ _id: id }, { $setOnInsert: { through: last._id, createdAt: new Date() } }, { upsert: true });
    }
    // Two bot processes can overlap during a rolling restart. Only the owner may
    // advance the cursor, including while a rejected Telegram call is deferred.
    const owned = { _id: id, owner: randomUUID() };
    const acquired = await runs.updateOne({
      _id: id, leaseUntil: { $not: { $gt: new Date() } }, retryAt: { $not: { $gt: new Date() } },
    }, { $set: { owner: owned.owner, leaseUntil: new Date(Date.now() + 60000) } });
    if (!acquired.matchedCount) return;
    try {
      const run = await runs.findOne(owned);
      if (!run || !live()) return;
      if (run.final) return await report(job, 'broadcast', run.final, run.counts);
      if (run.retryKey) {
        // A 429 proves Telegram rejected this attempt. Ambiguous sends remain reserved.
        await recipients.deleteOne({ _id: run.retryKey, claim: run.retryClaim, state: 'unknown', run: id });
        if (!(await runs.updateOne(owned, { $unset: { retryKey: '', retryAt: '', retryClaim: '' } })).matchedCount) return;
      }
      await processRecipients(job, run, owned, filter, live);
    } finally {
      await runs.updateOne(owned, { $unset: { owner: '', leaseUntil: '' } });
    }
  }

  async function processRecipients(job, run, owned, filter, live) {
    const id = run._id;
    await report(job, 'broadcast', 'running');
    while (live()) {
      const users = await User.find({ ...filter, _id: { $lte: run.through, ...(run.cursor && { $gt: run.cursor }) } })
        .sort({ _id: 1 }).limit(100).select('userId').lean();
      if (!users.length) break;
      for (const user of users) {
        if (!live()) return;
        const key = JSON.stringify([id, user.userId]);
        const found = await User.exists({ ...filter, _id: user._id, userId: user.userId });
        if (!found) continue;
        if (run.leaseUntil.getTime() < Date.now() + 30000) {
          run.leaseUntil = new Date(Date.now() + 60000);
          if (!(await runs.updateOne(owned, { $set: { leaseUntil: run.leaseUntil } })).matchedCount) return;
        }
        // An unknown response or crash after claiming must never cause a second send.
        const claim = await recipients.updateOne({ _id: key }, { $setOnInsert: {
          run: id, claim: owned.owner, state: 'unknown', createdAt: new Date(),
        } }, { upsert: true });
        if (!claim.upsertedCount) continue;
        if (!live() || run.leaseUntil <= new Date()) {
          await recipients.deleteOne({ _id: key, claim: owned.owner });
          return;
        }
        let state;
        try {
          await send(bot.telegram, user.userId, job);
          state = 'sent';
        } catch (error) {
          const code = error.response?.error_code;
          if (code === 429) {
            const retryAt = new Date(Date.now() + Math.max(1, Number(error.response.parameters?.retry_after) || 30) * 1000);
            await runs.updateOne(owned, { $set: { retryAt, retryKey: key, retryClaim: owned.owner } });
            return;
          }
          state = code === 403 ? 'blocked' : code >= 400 && code < 500 ? 'failed' : 'unknown';
        }
        await recipients.updateOne({ _id: key, claim: owned.owner }, { $set: { state } });
        await sleep(delay);
      }
      run.cursor = users.at(-1)._id;
      if (!(await runs.updateOne(owned, { $max: { cursor: run.cursor } })).matchedCount) return;
    }
    if (!live()) return;
    const totals = await recipients.aggregate([
      { $match: { run: id } }, { $group: { _id: '$state', count: { $sum: 1 } } },
    ]).toArray();
    const counts = Object.fromEntries(totals.map(({ _id, count }) => [_id, count]));
    const final = counts.unknown || counts.failed || !counts.sent ? 'partial' : 'done';
    if (!(await runs.updateOne(owned, { $set: { counts, final } })).matchedCount) return;
    await report(job, 'broadcast', final, counts);
  }

  async function refresh(background = false) {
    try {
      const { job } = await api('current', { capabilities: {
        ...(pageBlockId && { block_id: pageBlockId }), has_page: hasPage, testers: new Set(testers).size, subscribers: allowSubscribers === true,
      } });
      if (!valid(job) || (pageOnly && job.delivery !== 'page') ||
          (job.audience === 'test' ? !testers.length : !allowSubscribers)) {
        current = null;
        return;
      }
      if (job.media_asset) {
        if (!hasPage) { current = null; await report(job, 'page', 'missing'); return; }
        const asset = job.media_asset;
        const kind = { jpg: 'photo', png: 'photo', gif: 'animation', mp4: 'video' }[asset.slice(65)];
        if (job.delivery !== 'page' || job.media_id || !/^[0-9a-f]{64}\.(jpg|png|gif|mp4)$/.test(asset)
            || kind !== job.media_kind) throw Error('Invalid promo media');
        let upload = current?.media_asset === asset && current.upload;
        if (!upload) {
          const source = await api('media', { asset, request_id: job.request_id, block_id: pageBlockId || '' });
          if (!Buffer.isBuffer(source) || !source.length || createHash('sha256').update(source).digest('hex') !== asset.slice(0, 64)
              || !valid(job)) throw Error('Invalid promo upload');
          upload = { source, filename: asset, kind };
        }
        current = { ...job, upload };
      } else current = job;
      if (job.delivery !== 'broadcast') {
        if (!hasPage || !job.completed.includes('page')) await report(job, 'page', hasPage ? 'done' : 'missing');
        if (!hasPage) return;
      }
      if (!sending && job.delivery !== 'page' && !job.completed.includes('broadcast')) {
        sending = broadcast(job).catch(error => {
          if (current?.request_id === job.request_id) current = null;
          console.warn('Promo delivery unavailable', botId, error.name);
        }).finally(() => { sending = null; });
        if (!background) await sending;
      }
    } catch (error) {
      current = null;
      console.warn('Promo synchronization unavailable', botId, error.name);
    }
  }

  function start() {
    // Refresh stays independent of long broadcasts. A lost lease stops the queue.
    let fetching = false;
    const tick = async () => {
      if (fetching) return;
      fetching = true;
      try { await refresh(true); } finally { fetching = false; }
    };
    recipients.createIndex({ run: 1, state: 1 }).catch(() => console.warn('Promo index unavailable', botId));
    void tick();
    setInterval(tick, 15000).unref();
  }
  return { start, page, refresh, matches };
}

function managedEntry({ botId, blocks }, env) {
  const secret = env.PROMO_STUDIO_SECRET;
  if (!secret || secret.length < 32 || !/^[a-zA-Z0-9_-]{1,128}$/.test(botId)) return;
  const links = blocks.filter(b => b.type === 'message' && !b.promoManual && b.dailyPromo && b.promoChatId);
  if (links.length !== 1) return;
  const { id, promoChatId } = links[0];
  if (!/^-?[1-9][0-9]{0,18}$/.test(promoChatId) || !/^[a-zA-Z0-9_-]{1,128}$/.test(id)) return;
  const key = createHmac('sha256', secret).update(['promo-v1', botId, promoChatId, id].join(':')).digest('hex');
  return { key, pageBlockId: String(id), pageOnly: true, managed: true,
    testers: JSON.parse(env.PROMO_STUDIO_TESTERS || '[]'),
    allowSubscribers: env.PROMO_STUDIO_SUBSCRIBERS === 'true' };
}

function configurePromos(args, env = process.env) {
  if (!env.PROMO_API_URL) return;
  try {
    const entries = JSON.parse(env.PROMO_BOTS || '{}');
    const entry = Object.hasOwn(entries, args.botId) ? entries[args.botId] : managedEntry(args, env);
    if (!entry) return;
    const api = client(env.PROMO_API_URL, entry.key, args.botId);
    const testers = (entry.testers || []).filter(id => Number.isSafeInteger(id) && id > 0);
    if (entry.fallback != null && (typeof entry.fallback !== 'string' || entry.fallback.length > 4096)) throw Error();
    if (entry.pageBlockId != null && (typeof entry.pageBlockId !== 'string' || !entry.pageBlockId.trim())) throw Error();
    const promos = createPromos({ ...args, api, testers, managed: entry.managed, pageBlockId: entry.pageBlockId, pageOnly: entry.pageOnly,
      fallback: entry.fallback, rate: entry.rate, allowSubscribers: entry.allowSubscribers === true });
    if (entry.pageOnly) return promos;
    for (const [command, disabled] of [['stop_promos', true], ['start_promos', false]]) {
      args.bot.command(command, async ctx => {
        if (ctx.chat?.type !== 'private') return;
        await args.User.updateOne({ botId: args.botId, userId: ctx.from.id }, { $set: { promoOptOut: disabled } });
        await ctx.reply(disabled ? 'Проморассылка отключена.' : 'Проморассылка включена.');
      });
    }
    return promos;
  } catch {
    console.warn('Check promo configuration for bot', args.botId);
  }
}

function pageFiles(page, original = []) {
  if (page.upload && Buffer.isBuffer(page.upload.source)) return [{ upload: page.upload }];
  return page.media_id ? [{ telegramId: page.media_id, kind: page.media_kind }] : original;
}

module.exports = { pageFiles, managedEntry, createPromos, configurePromos, client };
