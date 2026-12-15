import assert from 'node:assert/strict';
import test from 'node:test';
import { createStudioApi } from '../src/studio-api.js';
import { errorText } from '../src/i18n.js';
import { createGiveawayApi } from '../src/giveaway-api.js';

const response = (body, status = 200) => Response.json(body, { status });

test('giveaway errors remain translatable with both API versions', async () => {
  for (const error of ['Розыгрыш не найден.', 'Giveaway not found']) {
    const api = createStudioApi(async () => response({ error }, 404));
    await assert.rejects(createGiveawayApi(api.request).load('bot', 'missing'), failure => {
      assert.equal(errorText(failure, 'uk'), 'Розіграш не знайдено.');
      assert.equal(errorText(failure, 'ru'), 'Розыгрыш не найден.');
      assert.equal(errorText(failure, 'en'), 'Giveaway not found.');
      return true;
    });
  }
});

test('the administration shares one CSRF session across login, settings and sign-out', async () => {
  const user = { id: 'account', name: 'Operator', role: 'admin' };
  const api = createStudioApi(async (path, options) => {
    if (path === '/api/auth/login') return response({ user, csrfToken: 'login-token' });
    assert.equal(options.credentials, 'same-origin');
    assert.equal(options.headers.get('X-Requested-With'), 'admin-ui');
    if (path === '/api/auth/password') {
      assert.equal(options.headers.get('X-CSRF-Token'), 'login-token');
      return response({ user, csrfToken: 'changed-token' });
    }
    assert.equal(options.headers.get('X-CSRF-Token'), 'changed-token');
    return response({ success: true });
  });
  const identity = [];
  api.subscribeSession(user => identity.push(user?.id ?? null));
  await api.login({ login: 'operator', password: 'fixture-login' });
  await api.changePassword({ newPassword: 'fixture-password' });
  await api.request('/bots/1/settings', { method: 'PUT', json: { name: 'New' } });
  await api.logout();
  assert.deepEqual(identity, ['account', 'account', null]);
});

test('an expired request from a previous session does not sign the current user out', async () => {
  let complete;
  const waiting = new Promise(resolve => { complete = resolve; });
  const first = { id: 'first' };
  const second = { id: 'second' };
  const api = createStudioApi(async (path, options) => {
    if (path === '/api/auth/login') {
      const user = JSON.parse(options.body).login === 'first' ? first : second;
      return response({ user, csrfToken: user.id });
    }
    return waiting;
  });
  const observed = [];
  api.subscribeSession(user => observed.push(user?.id ?? null));
  await api.login({ login: 'first' });
  const pending = assert.rejects(api.request('/studio/bots'), { status: 401 });
  await api.login({ login: 'second' });
  complete(response({ error: 'Expired' }, 401));
  await pending;
  assert.deepEqual(observed, ['first', 'second']);
});
