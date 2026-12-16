import { studioApi } from './studio-api.js';

const botPath = id => '/studio/vouchers/' + encodeURIComponent(id);
const poolPath = (id, kind, scope) => [botPath(id), encodeURIComponent(kind), encodeURIComponent(scope)].join('/');

export const voucherApi = {
  overview: (id, signal) => studioApi.request(botPath(id), { signal }),
  list: (id, kind, scope, filters, signal) =>
    studioApi.request(poolPath(id, kind, scope) + '?' + new URLSearchParams(filters), { signal }),
  exportHref: (id, kind, scope) => '/api' + poolPath(id, kind, scope) + '/export',
  add: (id, kind, scope, codes, moveUnused, expiresAt) =>
    studioApi.request(poolPath(id, kind, scope), { method: 'POST', json: { codes, moveUnused, expiresAt }, timeout: 120000 }),
  imports: (id, kind, scope, page, signal) =>
    studioApi.request(poolPath(id, kind, scope) + '/imports?page=' + page, { signal }),
  threshold: (id, kind, scope, threshold) =>
    studioApi.request(poolPath(id, kind, scope) + '/threshold', { method: 'PUT', json: { threshold } }),
  search: (code, signal) =>
    studioApi.request('/studio/voucher-search', { method: 'POST', json: { code }, signal }),
  remove: (id, kind, scope) =>
    studioApi.request(poolPath(id, kind, scope), { method: 'DELETE' }),
};
