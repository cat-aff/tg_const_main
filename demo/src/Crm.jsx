import React, { useCallback, useEffect, useState } from 'react';
import { ChevronLeft, ChevronRight, Send } from 'lucide-react';
import { BotSelect, Button, DataTable, Empty, Field, Modal, PageHeader, SearchField, Status } from './ui';
import { useLiveResource } from './live-resource';
import { ResourceState } from './LiveAccounts';
import { copy, crmPath, crmError, messageLink, timestamp } from './CrmCopy';
import './Crm.css';

const name = user => [user.firstName, user.lastName].filter(Boolean).join(' ') || user.username || user.userId;
const subscribed = user => user.isSubscribed && !user.notificationsDisabled;

function Delivery({ user }) {
  return <Status value={subscribed(user) ? 'active' : 'draft'}
    label={copy(!user.isSubscribed ? 'unsubscribed' : user.notificationsDisabled ? 'muted' : 'subscribed')} />;
}

export default function Crm({ bot, bots, setBot, notify, actor, request, query }) {
  const [term, setTerm] = useState('');
  const [tag, setTag] = useState('');
  const [filters, setFilters] = useState({ search: '', tag: '' });
  const [pages, setPages] = useState(['']);
  const [selected, setSelected] = useState(() => new URLSearchParams(query).get('user'));
  const path = crmPath(bot.id) + '/users';
  useEffect(() => {
    const timer = setTimeout(() => {
      setFilters({ search: term.trim(), tag: tag.trim() });
      setPages(['']);
    }, 300);
    return () => clearTimeout(timer);
  }, [term, tag]);
  const params = new URLSearchParams({ ...filters, before: pages.at(-1) }).toString();
  const result = useLiveResource(useCallback(signal => request(path + '?' + params, { signal }), [path, params, request]));
  const rows = result.data?.users ?? [];
  const detail = useLiveResource(useCallback(signal => selected
    ? request(path + '/' + encodeURIComponent(selected), { signal }) : Promise.resolve(null), [path, selected, request]));

  return <>
    <PageHeader title={copy('crm')}><BotSelect bots={bots} value={bot.id} onChange={setBot} /></PageHeader>
    <section className="panel">
      <div className="panel-inset crm-tools">
        <SearchField label={copy('search')} placeholder={copy('search')} value={term} onChange={setTerm} />
        <SearchField label={copy('filter')} placeholder={copy('filter')} value={tag} onChange={setTag} />
      </div>
      {!result.data ? <ResourceState resource={result} /> : !rows.length ? <Empty /> :
        <DataTable label={copy('crm')} headings={['person', 'source', 'last', 'notifications', ''].map(copy)}>
          {rows.map(user => <tr key={user.userId}>
            <td><strong>{name(user)}</strong><small className="crm-meta">{user.username && '@' + user.username + ' · '}{user.userId}</small></td>
            <td>{user.firstSource || '—'}</td><td>{timestamp(user.lastActivityTime)}</td>
            <td><Delivery user={user} /></td>
            <td><Button onClick={() => setSelected(user.userId)}>{copy('profile')}</Button></td>
          </tr>)}
        </DataTable>}
      <div className="panel-inset crm-tools">
        <Button icon={ChevronLeft} disabled={pages.length === 1} onClick={() => setPages(pages.slice(0, -1))}>{copy('previous')}</Button>
        <span>{pages.length}</span>
        <Button icon={ChevronRight} disabled={!result.data?.next} onClick={() => setPages([...pages, result.data.next])}>{copy('next')}</Button>
      </div>
    </section>
    {Boolean(selected) && <Modal wide title={detail.data ? name(detail.data.user) : copy('person')} detail={'Telegram ID ' + selected} close={() => setSelected(null)}>
      {!detail.data ? <ResourceState resource={detail} /> :
        <Profile key={selected} data={detail.data} bot={bot} actor={actor} notify={notify}
          save={json => request(path + '/' + selected, { method: 'PATCH', json })} refresh={result.reload} />}
    </Modal>}
  </>;
}

function Profile({ data, bot, actor, notify, save, refresh }) {
  const { user } = data;
  const [revision, setRevision] = useState(user.crmRevision ?? 0);
  const [tags, setTags] = useState(user.crmTags?.join(', ') ?? '');
  const [note, setNote] = useState(user.crmNote ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  async function submit(event) {
    event.preventDefault();
    if (busy) return;
    setBusy(true);
    setError('');
    try {
      const saved = await save({ revision, tags: tags.split(',').map(t => t.trim()).filter(Boolean), note });
      setRevision(saved.revision);
      refresh();
      notify(copy('saved'));
    } catch (e) { setError(e.status === 409 ? copy('conflict') : crmError(e)); }
    finally { setBusy(false); }
  }
  const facts = [
    ['joined', timestamp(user.firstSubscribedAt || user.firstSourceDate)], ['last', timestamp(user.lastActivityTime)],
    ['sessions', user.totalSessions ?? 0], ['days', user.loyaltyDays ?? '—'], ['loyalty', timestamp(user.loyaltyStartedAt)],
    ['source', user.firstSource || '—'], ['UTM', ['medium', 'campaign', 'content'].map(k => user.sourceDetails?.[k]).filter(Boolean).join(' · ') || '—'],
  ];
  return <div className="stack crm-detail">
    <div className="crm-tools"><Delivery user={user} />
      {actor?.role === 'superadmin' && subscribed(user) && <a className="button primary" href={messageLink(bot.id, { user: user.userId })}>
        <Send size={15} />{copy('write')}</a>}</div>
    <dl className="crm-facts">{facts.map(([key, value]) => <div key={key}><dt>{copy(key)}</dt><dd>{value}</dd></div>)}</dl>
    <form onSubmit={submit} className="stack tight">
      <Field label={copy('tags')}><input value={tags} onChange={e => setTags(e.target.value)} /></Field>
      <Field label={copy('note')}><textarea rows={3} value={note} maxLength={2000} onChange={e => setNote(e.target.value)} /></Field>
      {error && <p role="alert">{error}</p>}
      <Button type="submit" variant="primary" disabled={busy}>{copy('save')}</Button>
    </form>
    <div><small>{copy('recent')}</small>
      {Object.entries(historyRows).map(([key, describe]) => <details key={key} className="crm-history">
        <summary>{copy(key)} · {data[key].length}</summary>
        {data[key].map((item, i) => <div key={i}><span>{describe(item)}</span><small>{timestamp(item.timestamp || item.completedAt || item.activatedAt || item.createdAt)}</small></div>)}
      </details>)}
    </div>
  </div>;
}

const historyRows = {
  usernavigationpaths: item => [item.blockName, item.buttonText].filter(Boolean).join(' → '),
  quizstats: item => (item.quizName || item.blockId) + ' · ' + (item.percentage ?? 0) + '%',
  triviastats: item => item.blockId + (item.success ? ' ✓' : ' ×'),
  giveaways: item => item.name,
  promocodes: item => item.quizId + ' · ' + item.code,
  loyaltypromocodes: item => item.period + ' · ' + item.code,
};
