import React, { useEffect, useState } from 'react';
import { Activity, AlertTriangle, ChevronRight, RefreshCw } from 'lucide-react';
import { Button, DataTable, Empty, Field, PageHeader, PanelHeader, SearchField, Status } from './ui';
import { t, locale } from './i18n';
import { vouchersHref } from './voucher-pools';
import './operations.css';

const titles = {
  stock: 'Мало промокодів', deadline: 'Термін акції', media: 'Відсутні медіафайли',
  referral: 'Немає актуального посилання ApproverBot', empty: 'Немає доступних блоків',
  poll: 'Бот не отримує оновлення', telegram: 'Помилка Telegram', worker: 'Фоновий процес недоступний',
  scan: 'Застарілі дані перевірки', monitor: 'Моніторинг сервера недоступний', backup: 'Проблема з резервною копією',
  job: 'Завдання завершилося з помилкою', disk: 'Мало місця на диску', excel: 'Excel', video: 'Відео розіграшу', preview: 'Мініатюра',
  manual: 'Перевірка лояльності', mailing: 'Розсилки', running: 'Виконується', queued: 'Очікує',
  done: 'Завершено', completed: 'Завершено', failed: 'Помилка', interrupted: 'Помилка', cancelled: 'Скасовано',
  draft: 'Чернетка', scheduled: 'Заплановано', previewed: 'Чернетка',
};
const label = key => t(titles[key] || key);
const date = value => !value || String(value).startsWith('0001-') ? '—'
  : new Date(typeof value === 'number' ? value * 1000 : value).toLocaleString(locale(), { dateStyle: 'short', timeStyle: 'medium' });

function action({ type, bot, kind, scope }) {
  if (type === 'job') return '#system';
  if (type === 'stock') return vouchersHref(bot, kind, scope);
  if (['poll', 'telegram'].includes(type)) return '#bots';
  if (bot) return '#builder/' + encodeURIComponent(bot) + '?' + new URLSearchParams({ block: scope });
  return '#system';
}

function explanation(item) {
  if (item.type === 'stock') {
    const reason = item.critical ? t('Вичерпано запас') : item.expired ? t('Прострочені коди') : label('stock');
    return [reason, t('Доступно') + ' ' + item.available, item.expired ? t('Прострочені коди') + ' ' + item.expired : ''].filter(Boolean).join(' · ');
  }
  if (item.type === 'deadline') return t(item.critical ? 'Завершені акції' : 'Термін збігає') + ' · ' + date(item.until);
  if (item.type === 'referral' && item.reason === 'stale') return t('Синхронізація посилання затримується');
  return label(item.type) + (item.count ? ' · ' + item.count : '');
}

function Reminders({ targets, request, names, refresh, notify }) {
  const [key, setKey] = useState('');
  const [until, setUntil] = useState('');
  const [busy, setBusy] = useState(false);
  const active = targets.find(row => row.bot + '/' + row.scope === key);
  async function save(value) {
    if (busy || !active) return;
    setBusy(true);
    try {
      await request('/studio/operations/deadline', { method: 'PUT', json: {
        bot: active.bot, scope: active.scope, until: value && new Date(value).toISOString(),
      } });
      setUntil('');
      notify(t('Нагадування збережено'));
      refresh();
    } catch { notify(t('Перевірте блок і час завершення.')); }
    finally { setBusy(false); }
  }
  const tracked = targets.filter(row => row.until);
  return <details className="panel ops-deadlines">
    <summary>{t('Сповіщення про закінчення акції')} · {tracked.length}</summary>
    <p>{t('Попередимо за добу. Блок залишиться активним до ручної зміни.')}</p>
    <div className="ops-filters">
      <Field label={t('Опублікований блок')}><select value={key} onChange={e => { setKey(e.target.value); setUntil(''); }}>
        <option value="">{t('Оберіть блок')}</option>
        {targets.map(row => <option key={row.bot + '/' + row.scope} value={row.bot + '/' + row.scope}>
          {names[row.bot]} · {row.label || row.scope} {row.until && ' · ' + date(row.until)}
        </option>)}
      </select></Field>
      <Field label={t('Завершення за місцевим часом')}><input type="datetime-local" value={until} onChange={e => setUntil(e.target.value)} /></Field>
      <Button variant="primary" disabled={busy || !until || !active} onClick={() => save(until)}>{t('Зберегти нагадування')}</Button>
      {active?.until && <Button disabled={busy} onClick={() => save('')}>{t('Прибрати нагадування')}</Button>}
    </div>
    {tracked.map(row => <button type="button" key={row.bot + '/' + row.scope} className="button secondary" onClick={() => setKey(row.bot + '/' + row.scope)}>
      {names[row.bot]} · {row.label || row.scope} · {date(row.until)}</button>)}
  </details>;
}

function Issues({ data, names, ...props }) {
  const [bot, setBot] = useState('');
  const [term, setTerm] = useState('');
  const [critical, setCritical] = useState(false);
  const issues = data.issues.filter(row => (!bot || row.bot === bot) && (!critical || row.critical) &&
    [names[row.bot],row.label,explanation(row)].join(' ').toLowerCase().includes(term.trim().toLowerCase()))
    .sort((a,b) => Number(b.critical) - Number(a.critical));
  return <>
    <section className="panel">
      <PanelHeader title={t('Потрібна увага') + ' · ' + issues.length} detail={t('Перевірка сценаріїв') + ' · ' + date(data.checkedAt)}>
        <a className="button secondary" href="#system"><Activity size={16} />{t('Стан системи')}</a>
      </PanelHeader>
      <div className="ops-filters">
        <SearchField value={term} label={t('Пошук за назвою')} placeholder={t('Пошук за назвою')} onChange={setTerm} />
        <select className="select-control" aria-label={t('Бот')} value={bot} onChange={e => setBot(e.target.value)}>
          <option value="">{t('Усі боти')}</option>
          {(data.bots || []).map(row => <option value={row.id} key={row.id}>{row.name}</option>)}
        </select>
        <Button variant={critical ? 'primary' : 'secondary'} aria-pressed={critical} onClick={() => setCritical(!critical)}>
          {t('Критичні')} · {data.issues.filter(x => x.critical).length}
        </Button>
      </div>
      {!issues.length && <Empty title={t(date(data.checkedAt) === '—' ? 'Перша перевірка триває' : data.issues.length ? 'Нічого не знайдено' : 'Проблем не виявлено')} />}
      {issues.map((row,i) => <a key={[row.type,row.bot,row.scope,i].join(':')} className={'ops-issue ' + (row.critical ? 'urgent' : '')} href={action(row)}>
        <AlertTriangle size={18} /><strong>{names[row.bot] || t('Стан системи')}</strong>
        <span>{explanation(row)}<small>{row.type === 'job' ? date(row.when) : row.label || row.scope}</small></span>
        <span className="ops-action">{t('Відкрити')} <ChevronRight size={15} /></span>
      </a>)}
    </section>
    <Reminders {...props} names={names} targets={(data.targets || []).filter(row => !bot || row.bot === bot)} />
  </>;
}

function Journal({ data, names }) {
  const jobs = [
    ...data.jobs,
    ...data.loyalty.map(row => ({ ...row, kind: 'manual', created: row.createdAt, position: row.checked })),
    ...data.messages.map(row => ({ ...row, kind: 'mailing' })),
  ].sort((a,b) => String(b._id).localeCompare(String(a._id))).slice(0,30);
  return <>
    <section className="panel"><PanelHeader title={t('Останні завдання')} />
      <DataTable label={t('Останні завдання')} empty={!jobs.length} headings={['Завдання','Бот','Розпочато','Статус','Прогрес']}>
        {jobs.map(row => <tr key={row._id}><td>{label(row.kind)}</td><td>{names[row.botId] || '—'}</td>
          <td>{date(row.created || parseInt(row._id.slice(0,8),16))}</td><td>{label(row.status)}</td>
          <td>{row.total != null ? (row.position || 0) + ' / ' + row.total : t('Спроби') + ' · ' + (row.attempts || 0)}</td></tr>)}
      </DataTable>
    </section>
    <section className="panel"><PanelHeader title={t('Журнал проблем')} />
      <DataTable label={t('Журнал проблем')} empty={!data.history.length} headings={['Час','Бот','Проблема','Статус']}>
        {data.history.map(row => {
          const [bot, type] = row.key.split('/');
          return <tr key={row._id}><td>{date(row.when)}</td><td>{names[bot] || '—'}</td>
            <td>{label(type)}<small>{row.label}</small></td><td>{t(row.open ? 'Виявлено' : 'Усунено')}</td></tr>;
        })}
      </DataTable>
    </section>
  </>;
}

function System({ data, names }) {
  const { host, worker, bots = [] } = data;
  const cards = [
    ['Фоновий процес', t(worker ? 'Працює' : 'Недоступно'), !worker],
    ['CPU', host && host.cpu + '%'], ['Оперативна пам’ять', host && host.ram + '%'],
    ['Вільно на диску', host && host.free + ' GB'], ['Остання копія', host && date(host.backup), host && !host.backupOK],
  ];
  return <>
    <div className="ops-cards">{cards.map(([key,value,bad]) => <div className="panel" key={key}>
      <small>{t(key)}</small><strong className={bad ? 'urgent' : ''}>{value || '—'}</strong>
    </div>)}</div>
    <section className="panel"><PanelHeader title={t('Моніторинг ботів')} detail={t('Оновлюється кожні 30 секунд')}>
      <a className="button secondary" href="#issues">{t('Центр проблем')} · {data.issues.length}</a>
    </PanelHeader>
    <DataTable label={t('Моніторинг ботів')} empty={!bots?.length} headings={['Бот','Статус','Останній запит','Остання подія','Помилки за сеанс']}>
      {bots?.map(row => <tr key={row.id}><td><a href={'#crm/' + row.id}>{row.name}</a></td>
        <td><Status value={row.ok ? 'active' : 'draft'} label={t(row.ok ? 'Працює' : 'Недоступно')} /></td>
        <td>{date(row.poll)}</td><td>{date(row.event)}</td><td>{row.failures || 0}{row.status ? ' · HTTP ' + row.status : ''}</td></tr>)}
    </DataTable></section>
    <Journal data={data} names={names} />
  </>;
}

export default function Operations({ page, request, notify, bots }) {
  const [data, setData] = useState(null);
  const [error, setError] = useState(false);
  const [revision, setRevision] = useState(0);
  const refresh = () => setRevision(n => n+1);
  useEffect(() => {
    const controller = new AbortController();
    request('/studio/operations', { signal: controller.signal })
      .then(next => { if (!controller.signal.aborted) { setData(next); setError(false); } })
      .catch(() => { if (!controller.signal.aborted) setError(true); });
    const timer = setTimeout(refresh, 30000);
    return () => { controller.abort(); clearTimeout(timer); };
  }, [request, revision]);
  const names = Object.fromEntries(bots.map(bot => [bot.id,bot.name]));
  return <div className="stack operations">
    <PageHeader title={t(page === 'issues' ? 'Центр проблем' : 'Стан системи')}
        description={t(page === 'issues' ? 'Сценарії перевіряються кожні три хвилини.' : 'Оновлюється кожні 30 секунд')}>
      <Button icon={RefreshCw} onClick={refresh}>{t('Оновити')}</Button>
    </PageHeader>
    {error && <p role="alert">{t('Помилка оновлення')}</p>}
    {!error && !data && <p role="status">{t('Завантаження…')}</p>}
    {data && (page === 'issues' ? <Issues {...{ data,names,request,notify,refresh }} /> : <System data={data} names={names} />)}
  </div>;
}
