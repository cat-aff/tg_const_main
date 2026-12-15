const { createGoClient } = require('./goClient');
const { studioError } = require('./studioScenario');

// Do not repeat expensive aggregations on a timeout. The overview keeps its
// last good snapshot and a later refresh can retry with the configured engine.
function createReportEngine(env) {
  const post = env.GO_REPORTS === 'enabled' ? createGoClient(env) : null;

  async function read(db, path, input) {
    try {
      return await post(path, input, db.databaseName);
    } catch (error) {
      if (error.statusCode === 400) throw studioError(400, 'Некорректный период статистики.');
      if (error.statusCode === 504) error.code = 50;
      throw error;
    }
  }

  return {
    async summary(db, start, end, bot = '') {
      if (post) return read(db, '/reports/summary', { start, end, bot });
      const { snapshotSummary } = await import('../demo/server/snapshot-summary.js');
      return snapshotSummary(db, new URLSearchParams({ start, end, bot }));
    },
    async overview(db, end) {
      if (post) return read(db, '/reports/overview', { end });
      const { snapshotOverview } = await import('../demo/server/snapshot-summary.js');
      return snapshotOverview(db, end);
    },
  };
}

module.exports = { createReportEngine, ...createReportEngine(process.env) };
