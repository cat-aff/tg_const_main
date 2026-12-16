import assert from 'node:assert/strict';
import test from 'node:test';
import { getLanguage, setLanguage } from '../src/i18n.js';
import { expiryValue, voucherDate, voucherLabel } from '../src/voucher-labels.js';
import { voucherPools } from '../src/voucher-pools.js';

test('expiry remains optional and converts a future browser time to UTC', () => {
  assert.equal(expiryValue(''), undefined);
  assert.equal(expiryValue('2099-01-01T12:00'), new Date(2099, 0, 1, 12).toISOString());
  assert.throws(() => expiryValue('2000-01-01T12:00'));
  assert.throws(() => expiryValue('not a date'));
  assert.equal(voucherDate(null), '—');
});

test('voucher controls follow the admin interface language', () => {
  const previous = getLanguage();
  try {
    for (const [locale, expected] of [['uk', 'Прострочено'], ['en', 'Expired'], ['ru', 'Истёк срок']]) {
      setLanguage(locale);
      assert.equal(voucherLabel('expired'), expected);
    }
  } finally { setLanguage(previous); }
});

test('live stock forecasts respect exact bot and pool keys, including a zero threshold', () => {
  const quiz = { id: 'q', type: 'quiz', title: 'Quiz' };
  const bot = { id: 'one', status: 'active', blocks: [quiz], published: [quiz] };
  const totals = { interactive: [{ id: 'q', available: 7, issued7d: 14, daysLeft: 3.5, threshold: 0 }], loyalty: [] };
  const item = voucherPools(bot, {}, [], totals).find(pool => pool.id === 'q');
  assert.equal(item.active, true);
  assert.equal(item.available, 7);
  assert.equal(item.daysLeft, 3.5);
  assert.equal(item.threshold, 0);
});
