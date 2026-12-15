const { test } = require('node:test');
const assert = require('node:assert/strict');
const express = require('express');
const { once } = require('node:events');
const mongoose = require('mongoose');
const models = require('../models');

const start = '2026-01-01', end = '2026-01-30';
const byDate = report => ({ ...report, daily: [...report.daily].sort((a, b) => a.when.localeCompare(b.when)) });

async function seed(t) {
  const db = mongoose.connection.db;
  const data = {
    dailyuseractivities: [
      ['a', 1, '2026-01-01'], ['a', 1, '2026-01-29'], ['a', 2, '2026-01-17'],
      ['b', 1, '2026-01-24'], ['b', 3, '2026-01-03'], ['b', 4, '2026-01-31'],
    ].map(([botId, userId, when]) => ({ botId, userId, date: new Date(when) })),
    dailyactivitystats: [
      { botId: 'a', date: new Date(end), activeUsers: 5, totalCommands: 8, totalButtonClicks: 13 },
      { botId: 'b', date: new Date(end), activeUsers: 2, totalCommands: 3 },
    ],
    quizstats: [{ botId: 'a', userId: 1, blockId: 'q', completedAt: new Date(start) }],
    triviastats: [{ botId: 'b', userId: 1, completedAt: new Date(end + 'T23:59:59.999Z') }],
    promocodes: [
      { botId: 'a', activated: false, activatedAt: new Date(end) },
      { botId: 'a', activated: true, activatedAt: new Date('2026-01-31') },
      { botId: 'a', activated: true, activatedBy: 1, activatedAt: new Date('2026-01-20') },
    ],
    loyaltypromocodes: [{ botId: 'b', activated: true, activatedAt: new Date(end) }],
  };
  t.after(() => Promise.all([...Object.keys(data), 'admin_overview_cache'].map(name => db.collection(name).deleteMany({}))));
  await Promise.all(Object.entries(data).map(([name, rows]) => db.collection(name).insertMany(rows)));
  return db;
}

function registerReportCases() {
  test('Go and Node agree on distinct bot/user pairs, UTC bounds, every metric and all presets', async t => {
    const db = await seed(t);
    const { createReportEngine } = require('../reportEngine');
    const go = createReportEngine(process.env), node = createReportEngine({});
    for (const bot of ['', 'a', 'b', 'empty']) {
      const expected = await node.summary(db, start, end, bot);
      const actual = await go.summary(db, start, end, bot);
      assert.deepEqual(actual, byDate(expected));
    }
    const presets = await go.overview(db, end);
    const reference = await node.overview(db, end);
    for (const [from, count] of [['2026-01-24', 2], ['2026-01-17', 3], [start, 4]]) {
      assert.deepEqual(presets[from], byDate(reference[from]));
      assert.equal(presets[from].active, count);
    }
    assert.equal(presets[start].attempts, 2);
    assert.equal(presets[start].vouchers, 2);
    await assert.rejects(go.summary(db, '2026-02-31', end), { status: 400 });
    await assert.rejects(go.summary(db, start, end, 'a'.repeat(101)), { status: 400 });
  });

  test('Studio API reads Go totals, shares refreshes, restores snapshots and preserves errors', async t => {
    const db = await seed(t);
    const { createOverviewReports } = require('../overviewReports');
    const clock = () => Date.parse(end + 'T12:00Z');
    const overview = createOverviewReports(() => db, { clock });
    const running = overview.refresh();
    assert.equal(overview.refresh(), running);
    const snapshot = await running;
    await db.collection('dailyuseractivities').deleteMany({});
    const restored = createOverviewReports(() => db, { clock });
    const router = require('../adminReportRoutes').createAdminReportRouter(models, restored);
    const server = express().use('/reports', router).listen(0, '127.0.0.1');
    await once(server, 'listening');
    t.after(() => { server.close(); server.closeAllConnections(); });
    const get = path => fetch('http://127.0.0.1:' + server.address().port + '/reports/' + path);
    const range = '?start=' + start + '&end=' + end;
    const cached = await (await get('overview' + range)).json();
    assert.deepEqual(cached, snapshot.reports[start]);
    assert.equal(cached.active, 4);
    assert.equal((await (await get('a/activity' + range)).json()).active, 0);
    assert.equal((await (await get('overview?start=2026-01-02&end=' + end)).json()).attempts, 1);
    assert.equal((await get('overview?start=bad&end=' + end)).status, 400);
    assert.equal((await get('a/activity?start=bad&end=' + end)).status, 400);
    await restored.refresh();
    assert.equal((await restored.read({ start, end })).active, 0);
  });
}

module.exports = { registerReportCases };
