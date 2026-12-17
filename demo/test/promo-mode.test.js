import { test } from 'node:test';
import assert from 'node:assert/strict';
import { promoIssue, promoMode, promoLabel } from '../src/promo-mode.js';

const block = { type: 'message', id: 'gift', dailyPromo: true, promoChatId: '-10042' };
const manual = { ...block, dailyPromo: false, promoManual: true };
const active = { blocks: ['gift'], state: 'subscribers' };

test('switching to manual changes only the draft until publication', () => {
  const draft = promoMode(manual, [block], active);
  assert.equal(draft.automatic, false);
  assert.equal(draft.changed, true);
  assert.equal(draft.state, 'subscribers');
  assert.equal(promoMode(manual, [manual], { blocks: [], state: 'unbound' }).state, 'manual');
  assert.equal(promoMode(block, [manual], { blocks: [], state: 'unbound' }).changed, true);
  assert.equal(promoMode(block, [], null).state, 'draft');
});

test('automatic mode is not proof that a promo is being shown', () => {
  for (const state of ['disabled', 'testOnly', 'test', 'waiting', 'offline', 'subscribers']) {
    const mode = promoMode(block, [block], { ...active, state });
    assert.equal(mode.state, state);
    assert.equal(mode.changed, false);
    assert.equal(mode.automatic, true);
    assert.ok(promoLabel(mode));
  }
  assert.equal(promoMode(block, [block], null).state, 'unknown');
  assert.equal(promoMode(block, [block], { blocks: [], state: 'unbound' }).state, 'unbound');
  assert.equal(promoMode({ ...block, promoChatId: '-2' }, [block], active).changed, true);
});

test('legacy bindings can be overridden and invalid or ambiguous automation is flagged', () => {
  const legacy = { id: 'gift', type: 'message' };
  assert.equal(promoMode(legacy, [legacy], active).automatic, true);
  assert.equal(promoMode(manual, [legacy], active).automatic, false);
  assert.equal(promoIssue(block, [block, { ...manual, id: 'other' }]), null);
  assert.equal(promoIssue(block, [block, { ...block, id: 'other' }]), 'duplicate');
  for (const promoChatId of ['', '0', '12x', '-00', '-12345678901234567890']) {
    assert.equal(promoIssue({ ...block, promoChatId }, []), 'id');
  }
});
