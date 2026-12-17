const assert = require('node:assert/strict');
const { test, before, after } = require('node:test');
const mongoose = require('mongoose');
const { MongoMemoryServer } = require('mongodb-memory-server');
const { randomUUID } = require('node:crypto');
const { User } = require('../models');
const { createPromos, configurePromos, client } = require('../dailyPromo');
const { readDraft, toEditorState } = require('../studioScenario');
const { sendTelegramMessage } = require('../telegramScenario');

let mongo;
before(async () => {
  if (!process.env.PROMO_TEST_MONGO) mongo = await MongoMemoryServer.create();
  await mongoose.connect(process.env.PROMO_TEST_MONGO || mongo.getUri(), { dbName: 'promo_' + randomUUID() });
});
after(async () => {
  await mongoose.disconnect();
  await mongo?.stop();
});

test('only message blocks persist the flag and use native video by Telegram file ID', async () => {
  const block = { title: 'Promo', text: 'Fallback', buttons: [], questions: [], x: 0, y: 1, dailyPromo: true, promoChatId: "-111" };
  const draft = readDraft({ blocks: [{ ...block, id: 'start', type: 'start' }, { ...block, id: 'offer', type: 'message' }] });
  const state = toEditorState(draft.blocks, {}, 2);
  assert.equal(state.studio.blocks[0].dailyPromo, undefined);
  assert.equal(state.studio.blocks[1].dailyPromo, true);
  assert.equal(state.studio.blocks[1].promoChatId, "-111");
  const manual = readDraft({ blocks: [draft.blocks[0], { ...draft.blocks[1], promoManual: true }] });
  assert.equal(manual.blocks[1].promoManual, true);
  assert.equal(manual.blocks[1].dailyPromo, undefined);
  assert.equal(manual.blocks[1].promoChatId, '-111');
  let video;
  await sendTelegramMessage({ replyWithVideo(id, options) { video = { id, options }; } }, 'Promo',
    [{ telegramId: 'native_video', kind: 'video' }], { keyboard: [], inlineKeyboard: [] });
  assert.equal(video.id, 'native_video');
  assert.equal(video.options.caption, 'Promo');
});

test('no implicit integration, HTTPS only, key scoped to chosen bot', async () => {
  assert.equal(configurePromos({ botId: 'A' }, {}), undefined);
  assert.throws(() => client('http://unsafe/', 'a'.repeat(32), 'a'));
  const api = client('https://approver.test/api/promo-delivery/', 'a'.repeat(32), 'bot', async (url, opts) => {
    assert.equal(url.pathname, '/api/promo-delivery/current');
    assert.equal(JSON.parse(opts.body).bot_id, 'bot');
    assert.equal(opts.headers.authorization, 'Bearer ' + 'a'.repeat(32));
    return { ok: true, json: async () => ({ job: null }) };
  });
  assert.deepEqual(await api('current'), { job: null });
});

async function setup({ sendVideo, allowSubscribers = false, ...overrides } = {}) {
  const botId = randomUUID();
  await User.create([1, 2, 3, 4, 5].map(userId => ({ botId, userId, isSubscribed: userId !== 3, promoOptOut: userId === 4 })));
  const job = {
    request_id: randomUUID().replaceAll('-', ''), delivery: 'both', audience: 'test', completed: [],
    message: 'Send', page: 'Page', buttons: [{ label: 'Go', url: 'https://example.test/' }],
    media_kind: 'video', media_id: 'VideoFile', lease_until: new Date(Date.now() + 39000).toISOString(),
    expires_at: new Date(Date.now() + 120000).toISOString(),
  };
  const reports = [], sent = [];
  const db = mongoose.connection.db;
  const args = { botId, User, db, allowSubscribers, rate: 20,
    testers: [1, 2, 3, 4], blocks: [{ type: 'message', dailyPromo: true }],
    bot: { telegram: { sendVideo: async (...params) => { sent.push(params); await sendVideo?.(...params); } } },
    api: async (method, body) => method === 'current' ? { job } : reports.push(body), ...overrides };
  return { job, sent, reports, args, db, service: createPromos(args) };
}

test('test users only, opt-out, separate page and notification, replay after restart', async () => {
  const { job, sent, reports, args, service } = await setup();
  await service.refresh();
  assert.equal((await service.page(1)).page, 'Page');
  assert.equal(await service.page(3), null);
  assert.equal(await service.page(5), null);
  assert.deepEqual(sent.map(([id]) => id), [1, 2]);
  assert.equal(sent[0][1], 'VideoFile');
  assert.equal(sent[0][2].reply_markup.inline_keyboard[0][0].text, 'Go');
  assert.equal(reports.at(-1).sent, 2);
  assert.equal(reports.at(-1).result, 'done');
  await createPromos(args).refresh();
  assert.equal(sent.length, 2);
  job.expires_at = new Date(Date.now() - 10).toISOString();
  assert.equal(await service.page(1), null);
});

test('no subscriber broadcast unless enabled, missing page blocks combined delivery', async () => {
  const { service, job, sent, args, reports } = await setup();
  job.audience = 'subscribers';
  await service.refresh();
  assert.equal(await service.page(1), null);
  await createPromos({ ...args, allowSubscribers: true, blocks: [] }).refresh();
  assert.equal(reports.at(-1).result, 'missing');
  assert.deepEqual(sent, []);
});

test('429 resumes only rejected recipient, blocked and ambiguous outcomes never replay', async () => {
  let first = true;
  const { service, sent, reports, args, db } = await setup({ sendVideo(id) {
    if (first) { first = false; throw { response: { error_code: 429, parameters: { retry_after: 12 } } }; }
    if (id === 2) throw { response: { error_code: 403 } };
    throw Error('timeout');
  } });
  await service.refresh();
  await service.refresh();
  assert.equal(sent.length, 1);
  await db.collection('promoRuns').updateMany({ retryAt: { $exists: true } }, { $set: { retryAt: new Date(0) } });
  await service.refresh();
  await createPromos(args).refresh();
  assert.deepEqual(sent.map(([id]) => id), [1, 1, 2]);
  assert.equal(reports.at(-1).unknown, 1);
  assert.equal(reports.at(-1).blocked, 1);
  assert.equal(reports.at(-1).result, 'partial');
});

test('a concurrent poll cannot skip the throttled user or advance a live cursor', async () => {
  let release;
  const wait = new Promise(resolve => { release = resolve; });
  let entered;
  const first = new Promise(resolve => { entered = resolve; });
  let throttled = false;
  const { args, db, service, job, sent, reports } = await setup({
    async sendVideo(user) {
      if (user === 1 && !throttled) {
        entered();
        await wait;
        throttled = true;
        throw { response: { error_code: 429, parameters: { retry_after: 30 } } };
      }
    },
  });
  const id = JSON.stringify([args.botId, job.request_id]);
  const a = service.refresh();
  await first;
  try {
    await createPromos(args).refresh();
    assert.equal(sent.length, 1);
    assert.equal((await db.collection('promoRuns').findOne({ _id: id })).cursor, undefined);
  } finally { release(); await a; }
  await createPromos(args).refresh();
  assert.equal(sent.length, 1);
  await db.collection('promoRuns').updateOne({ _id: id }, { $set: { retryAt: new Date(0) } });
  await createPromos(args).refresh();
  assert.deepEqual(sent.map(([user]) => user), [1, 1, 2]);
  assert.equal(reports.at(-1).sent, 2);
});

test('a new worker takes over an expired lock but does not replay an unknown send', async () => {
  const { args, db, job, sent, reports } = await setup();
  const id = JSON.stringify([args.botId, job.request_id]);
  const last = await User.findOne({ botId: args.botId }).sort({ _id: -1 }).lean();
  await db.collection('promoRuns').insertOne({ _id: id, through: last._id, owner: 'stale', leaseUntil: new Date(0) });
  await db.collection('promoRecipients').insertOne({ _id: JSON.stringify([id, 1]), run: id, state: 'unknown' });
  await createPromos(args).refresh();
  assert.deepEqual(sent.map(([user]) => user), [2]);
  assert.equal(reports.at(-1).result, 'partial');
  assert.equal(reports.at(-1).unknown, 1);
});

test('readiness includes only aggregate Studio capabilities, even with no jobs', async () => {
  const { args } = await setup();
  const calls = [];
  await createPromos({ ...args, api: async (method, body) => { calls.push([method, body]); return { job: null }; } }).refresh();
  assert.deepEqual(calls, [['current', { capabilities: { has_page: true, testers: 4, subscribers: false } }]]);
});

test('page-only bots never broadcast, even for a stale combined campaign with subscriber access', async () => {
  const { service, job, sent, reports } = await setup({ pageOnly: true, allowSubscribers: true });
  job.audience = 'subscribers';
  for (const mode of ['both', 'broadcast', 'page']) {
    job.delivery = mode;
    await service.refresh();
  }
  assert.deepEqual(sent, []);
  assert.deepEqual(reports.map(r => [r.action, r.result]), [['page', 'done']]);
  assert.equal((await service.page(5)).page, 'Page');
});

test('existing start menu blocks are scoped to their bot and pilot audience', async () => {
  for (const [id, other] of [[1785315850296, 1794917639172], [1794917639172, 1785315850296]]) {
    const blocks = [{ id, type: 'message' }, { id: other, type: 'message', dailyPromo: true }];
    const { service, job, args, sent } = await setup({ blocks, pageBlockId: String(id), fallback: 'Expired' });
    assert.equal(service.matches(blocks[0]), true);
    assert.equal(service.matches(blocks[1]), false);
    assert.equal(service.matches({ id, type: 'quiz' }), false);
    await User.updateOne({ botId: args.botId, userId: 2 }, { $set: { notificationsDisabled: true } });
    await service.refresh();
    assert.equal((await service.page(1)).request_id, job.request_id);
    assert.deepEqual(sent.map(([userId]) => userId), [1]);
    assert.equal(await service.page(5), null);
    job.lease_until = new Date(0).toISOString();
    assert.equal((await service.page(1)).page, 'Expired');
    assert.equal(await service.page(5), null);
  }
});

test('managed bot binding requires a single published project and uses a scoped credential', () => {
  const { managedEntry } = require('../dailyPromo');
  const args = { botId: 'new', blocks: [{ type: 'message', dailyPromo: true, promoChatId: '-111', id: 'offer' }] };
  const env = { PROMO_STUDIO_SECRET: 'x'.repeat(32), PROMO_STUDIO_TESTERS: '[7]' };
  const entry = managedEntry(args, env);
  assert.equal(entry.key, 'ed7e8f1717bc42181c1ee6dc4d2fbc7ceba5176f7280b5634cbf2310b113e831');
  assert.equal(entry.pageOnly, true);
  assert.equal(entry.allowSubscribers, false);
  assert.equal(managedEntry(args, {}), undefined);
  args.blocks.push({ ...args.blocks[0], id: 'other' });
  assert.equal(managedEntry(args, env), undefined);
});

test('page upload is checked once and first real response supplies the bot-specific video ID', async () => {
  const { pageFiles } = require('../dailyPromo');
  const bytes = Buffer.from('mp4');
  const asset = require('node:crypto').createHash('sha256').update(bytes).digest('hex') + '.mp4';
  const { args, job } = await setup();
  Object.assign(job, { delivery: 'page', media_asset: asset, media_id: '' });
  let downloads = 0;
  const service = createPromos({ ...args, api: async (method, body) => {
    if (method === 'current') return { job: { ...job } };
    if (method === 'media') {
      assert.equal(body.request_id, job.request_id);
      assert.equal(body.asset, asset);
      downloads++;
      return bytes;
    }
  } });
  const sent = [];
  const ctx = { replyWithVideo(media) { sent.push(media); return { video: { file_id: 'saved-video' } }; } };
  for (const user of [1, 2]) {
    await service.refresh();
    const page = await service.page(user);
    await sendTelegramMessage(ctx, page.page, pageFiles(page), { keyboard: [], inlineKeyboard: [] });
  }
  assert.equal(downloads, 1);
  assert.equal(sent[0].source, bytes);
  assert.equal(sent[1], 'saved-video');
});
