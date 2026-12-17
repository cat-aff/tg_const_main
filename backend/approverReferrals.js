const https = require('node:https');
const { lookupWithPublicFallback } = require('./providerDns');
const { studioError, referralChannelPattern, referralIdPattern } = require('./studioScenario');

const defaultEndpoint = 'https://approverbot-backend.titanteam.org/mcp/technical/';
const unavailable = 'ApproverBot временно недоступен. Попробуйте ещё раз.';
const maxResponseBytes = 2 * 1024 * 1024;
const catalogCacheMs = 10 * 60 * 1000;
const approverAgent = new https.Agent({ keepAlive: true, lookup: lookupWithPublicFallback });

function requestApprover(url, { method, headers, signal, body, limit = maxResponseBytes }) {
  return new Promise((resolve, reject) => {
    const request = https.request(url, { method, headers: { ...headers, 'content-length': Buffer.byteLength(body) },
      signal, agent: approverAgent, rejectUnauthorized: true },
      async response => {
        try {
          const chunks = [];
          let size = 0;
          for await (const chunk of response) {
            size += chunk.length;
            if (size > limit) throw new Error('ApproverBot response is too large');
            chunks.push(chunk);
          }
          const status = response.statusCode;
          resolve({
            status,
            ok: status >= 200 && status < 300,
            headers: { get: name => response.headers[name.toLowerCase()] ?? null },
            bytes: () => Buffer.concat(chunks),
            json: async () => JSON.parse(Buffer.concat(chunks).toString('utf8')),
          });
        } catch (error) {
          reject(error);
        }
      });
    request.once('error', reject);
    request.end(body);
  });
}

function readChannels(raw) {
  if (!raw) return new Map();
  const entries = JSON.parse(raw);
  if (!entries || typeof entries !== 'object' || Array.isArray(entries)
    || Object.entries(entries).some(([id, name]) => !referralChannelPattern.test(id) || typeof name !== 'string' || !name.trim())) {
    throw new Error('APPROVER_MCP_CHANNELS must map channel IDs to names');
  }
  return new Map(Object.entries(entries));
}

function createApproverReferrals({ endpoint = process.env.APPROVER_MCP_URL || defaultEndpoint,
  key, channels = new Map(), fetcher = requestApprover } = {}) {
  const url = new URL(endpoint);
  if (url.protocol !== 'https:' || url.username || url.password || url.search || url.hash) {
    throw new Error('APPROVER_MCP_URL must be an HTTPS endpoint');
  }
  const configured = Boolean(key && channels.size);
  const lifetime = new AbortController();
  let protocol = '2025-03-26';
  let sessionId;
  let initialization;
  let discovery;
  let catalogRequest;
  let refreshCatalogAt = 0;
  let titles = new Map();
  let id = 0;

  async function rpc(method, params, notification = false) {
    lifetime.signal.throwIfAborted();
    const headers = { 'content-type': 'application/json', accept: 'application/json, text/event-stream',
      authorization: 'Bearer ' + key, 'mcp-protocol-version': protocol };
    if (sessionId) headers['mcp-session-id'] = sessionId;
    const requestId = notification ? undefined : ++id;
    let response;
    try {
      response = await fetcher(url, { method: 'POST', headers, redirect: 'error',
        signal: AbortSignal.any([lifetime.signal, AbortSignal.timeout(8000)]),
        body: JSON.stringify({ jsonrpc: '2.0', id: requestId, method, params }) });
    } catch {
      lifetime.signal.throwIfAborted();
      throw studioError(503, unavailable);
    }
    if ([401, 403].includes(response.status)) throw studioError(422, 'ApproverBot отклонил Bearer-ключ.');
    if (!response.ok) throw studioError(response.status === 429 ? 429 : 503, unavailable);
    if (method === 'initialize') sessionId = response.headers.get('mcp-session-id');
    if (notification) return undefined;
    const reply = await response.json().catch(() => null);
    if (reply?.id !== requestId || !reply.result || reply.error) {
      throw studioError(503, 'ApproverBot не вернул результат запроса.');
    }
    return reply.result;
  }

  function ready() {
    if (!key) throw studioError(409, 'Подключение к ApproverBot ещё не настроено.');
    initialization ??= (async () => {
      const result = await rpc('initialize', { protocolVersion: protocol, capabilities: {},
        clientInfo: { name: 'Brandbot', version: '1.0.0' } });
      if (typeof result.protocolVersion !== 'string') throw studioError(503, 'ApproverBot не подтвердил протокол MCP.');
      protocol = result.protocolVersion;
      await rpc('notifications/initialized', {}, true);
    })().catch(error => {
      initialization = undefined;
      sessionId = undefined;
      throw error;
    });
    return initialization;
  }

  async function call(name, args) {
    await ready();
    const result = await rpc('tools/call', { name, arguments: args });
    if (result.isError) {
      let code;
      try { code = JSON.parse(result.content?.[0]?.text).code; } catch { /* Provider did not return a structured error. */ }
      if (code === 'not_found') throw studioError(404, 'Реферальная ссылка больше недоступна в ApproverBot.');
      if (code === 'forbidden') throw studioError(403, 'Доступ к ссылке ApproverBot ограничен.');
      throw studioError(503, 'Не удалось получить ссылку из ApproverBot.');
    }
    if (!result.structuredContent) throw studioError(503, 'ApproverBot вернул некорректные данные ссылки.');
    return result.structuredContent;
  }

  function requireChannel(chatId) {
    if (!channels.has(chatId)) throw studioError(403, 'Этот канал ApproverBot недоступен.');
  }

  function tools() {
    discovery ??= (async () => {
      await ready();
      return (await rpc('tools/list', {})).tools ?? [];
    })().catch(error => { discovery = undefined; throw error; });
    return discovery;
  }

  async function loadTitles() {
    if (!(await tools()).some(tool => tool.name === 'dataset_catalog')) return;
    const updated = new Map();
    let cursor;
    // The catalog contains at most 1,000 channels and can have empty intermediate pages.
    for (let page = 0; page < 10; page++) {
      const result = await call('dataset_catalog', { limit: 100, ...(cursor && { after_chat_id: cursor }) });
      for (const { chat_id: id, title } of result.channels) {
        if (channels.has(id) && typeof title === 'string' && title.trim()) updated.set(id, title.trim());
      }
      const next = result.channels_next_after_id;
      if (!next) {
        titles = updated;
        return;
      }
      if (typeof next !== 'string' || !referralChannelPattern.test(next) || next === cursor) return;
      cursor = next;
    }
  }

  async function listChannels() {
    if (!configured) return [];
    if (Date.now() >= refreshCatalogAt) {
      catalogRequest ??= loadTitles().then(() => {
        refreshCatalogAt = Date.now() + catalogCacheMs;
      }).catch(() => {
        // A temporary catalog error must not block link lookup with saved channel names.
        refreshCatalogAt = Date.now() + 60_000;
      }).finally(() => { catalogRequest = undefined; });
      await catalogRequest;
    }
    return [...channels].map(([id, name]) => ({ id, name: titles.get(id) ?? name }))
      .sort((a, b) => a.name.localeCompare(b.name, 'uk', { sensitivity: 'base', numeric: true }));
  }

  function item(row, chatId) {
    if (row?.chat_id !== chatId || typeof row.referral_link_id !== 'string' || !referralIdPattern.test(row.referral_link_id)) {
      throw studioError(503, 'ApproverBot вернул некорректные данные ссылки.');
    }
    return { chatId, linkId: row.referral_link_id,
      name: String(row.name || row.description || row.referral_link_id).slice(0, 500),
      description: String(row.description || '').slice(0, 500), url: row.url };
  }

  return {
    configured,
    listChannels,
    allows: chatId => channels.has(chatId),
    close: () => lifetime.abort(),
    async check() {
      const names = new Set((await tools()).map(tool => tool.name));
      if (!names.has('referral_links_list') || !names.has('referral_link_get')) {
        throw studioError(422, 'Ключу нужны права referral_links_list и referral_link_get.');
      }
      if (!names.has('mcp_capabilities_get')) {
        if (!channels.size) throw studioError(422, 'Укажите ID каналов или предоставьте ключу право mcp_capabilities_get.');
        for (const chatId of channels.keys()) await call('referral_links_list', { chat_id: chatId, limit: 1 });
        return channels;
      }
      const result = await call('mcp_capabilities_get', {});
      const granted = new Set(Array.isArray(result.channels) ? result.channels.filter(id =>
        typeof id === 'string' && referralChannelPattern.test(id)) : []);
      if (!granted.size) throw studioError(422, 'У ключа ApproverBot нет доступных каналов.');
      if (!channels.size) return new Map([...granted].map(id => [id, id]));
      if ([...channels.keys()].some(id => !granted.has(id))) {
        throw studioError(422, 'У ключа ApproverBot нет доступа к одному или нескольким указанным каналам.');
      }
      return channels;
    },
    async search(chatId, query, cursor) {
      requireChannel(chatId);
      if (typeof query !== 'string' || query.length > 200
        || (cursor !== undefined && (typeof cursor !== 'string' || !referralIdPattern.test(cursor)))) {
        throw studioError(400, 'Некорректные параметры поиска.');
      }
      const exactSearch = !query || Boolean((await tools()).find(tool => tool.name === 'referral_links_list')?.inputSchema?.properties?.q);
      const terms = query.toLowerCase().split(/\s+/).filter(Boolean);
      let nextCursor = cursor;
      for (let page = 0; page < 3; page++) {
        const result = await call('referral_links_list', { chat_id: chatId, limit: 25,
          ...(nextCursor && { after_id: nextCursor }), ...(query && exactSearch && { q: query }) });
        const rows = result.items.map(row => item(row, chatId));
        nextCursor = result.next_after_id;
        const items = exactSearch ? rows : rows.filter(row =>
          terms.every(term => [row.name, row.description, row.url].some(value => String(value).toLowerCase().includes(term))));
        if (items.length || !nextCursor) return { items, nextCursor };
      }
      return { items: [], nextCursor };
    },
    async get(chatId, id) {
      requireChannel(chatId);
      if (typeof id !== 'string' || !referralIdPattern.test(id)) throw studioError(400, 'Некорректный ID ссылки.');
      const link = item(await call('referral_link_get', { chat_id: chatId, referral_link_id: id }), chatId);
      if (link.linkId !== id) throw studioError(503, 'ApproverBot вернул другую ссылку.');
      return link;
    },
  };
}

module.exports = { createApproverReferrals, readChannels, requestApprover };
