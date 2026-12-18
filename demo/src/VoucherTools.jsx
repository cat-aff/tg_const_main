import React, { useCallback, useState } from 'react';
import { Check, History, Search } from 'lucide-react';
import { Button, DataTable, Field, Modal, Status } from './ui';
import { useLiveResource } from './live-resource.js';
import { t } from './i18n.js';
import { number } from './data';
import { voucherApi } from './voucher-api.js';
import { voucherDate as stamp, voucherLabel as label } from './voucher-labels.js';
import { vouchersHref } from './voucher-pools.js';
import './voucher-tools.css';

export function StockLabel({ item, threshold }) {
  return <div className="stock-count">
    {number(item.available)}
    {item.active && (item.kind === 'loyalty' || item.threshold != null) && item.available <= (item.threshold ?? threshold) &&
      <Status value="paused" label={label(item.available ? 'low' : 'empty')} />}
  </div>;
}

export function VoucherState({ state }) {
  const display = { available: t('Доступний'), used: t('Видано'), protected: t('З історією видачі'), expired: label('expired') };
  return <Status value={state === 'available' ? 'active' : 'draft'} label={display[state]} />;
}

function SearchResult({ row, bots }) {
  const botName = id => bots.find(item => item.id === id)?.name ?? id;
  const scope = row.period || row.quizId;
  const kind = row.period ? 'loyalty' : row.kind;
  return <tr>
    <th scope="row">{botName(row.botId)}
      <div>{kind ? <a href={vouchersHref(row.botId, kind, scope)}>{row.title || t(scope)}</a> : scope}</div>
    </th>
    <td><VoucherState state={row.state} /></td>
    <td>
      {row.createdAt && <div>{label('imported')} · {stamp(row.createdAt)}</div>}
      {row.history?.map((event, index) => <div key={index}>
        {event.operation === 'moved' ? <>{label('movedFrom')} · {botName(event.botId)} / {event.quizId}</> :
          <>{event.operation === 'renewed' ? <>{label('renewed')} · {botName(event.botId)} / {event.quizId}</> : label('released')}
            {event.usedBy != null && <> · ID {event.usedBy}</>} · {stamp(event.usedAt)}</>} · {stamp(event.at)}
      </div>)}
      {(row.usedBy || row.usedAt) && <div>{t('Видано')} · {row.usedBy && <>ID {row.usedBy} · </>}{stamp(row.usedAt)}</div>}
      {row.expiresAt && <div>{label('expiry')} · {stamp(row.expiresAt)}</div>}
    </td>
  </tr>;
}

function Matches({ code, bots }) {
  const load = useCallback(signal => voucherApi.search(code, signal), [code]);
  const { data, error } = useLiveResource(load);
  if (error) return <p role="alert">{label('failed')}</p>;
  if (!data) return <p role="status">{t('Завантажуємо…')}</p>;
  return <>
    <DataTable label={label('issueHistory')} headings={[label('pool'), t('Статус'), label('issueHistory')]} empty={!data.rows.length}>
      {data.rows.map(row => <SearchResult key={row.id} row={row} bots={bots} />)}
    </DataTable>
    {data.truncated && <p>{label('first100')}</p>}
  </>;
}

export function VoucherLookup({ bots }) {
  const [open, setOpen] = useState(false);
  const [input, setInput] = useState('');
  const [code, setCode] = useState('');
  function close() {
    setOpen(false);
    setCode('');
    setInput('');
  }
  return <>
    <Button icon={Search} onClick={() => setOpen(true)}>{label('byCode')}</Button>
    {open && <Modal title={label('byCode')} close={close} wide>
      <div className="stack">
        <form className="voucher-control" onSubmit={event => { event.preventDefault(); setCode(input.trim()); }}>
          <Field label={label('exact')}><input autoFocus autoComplete="off" maxLength={256} value={input}
            onChange={event => { setInput(event.target.value); setCode(''); }} /></Field>
          <Button type="submit" icon={Search} variant="primary" disabled={!input.trim()}>{t('Пошук')}</Button>
        </form>
        {code && <Matches code={code} bots={bots} />}
      </div>
    </Modal>}
  </>;
}

function Batches({ target, close }) {
  const [page, setPage] = useState(1);
  const { botId, type, scope } = target;
  const load = useCallback(signal => voucherApi.imports(botId, type, scope, page, signal), [botId, type, scope, page]);
  const { data, error } = useLiveResource(load);
  return <Modal title={label('batches')} close={close} wide>
    {error ? <p role="alert">{label('failed')}</p> : !data ? <p role="status">{t('Завантажуємо…')}</p> :
      <DataTable label={label('batches')} empty={!data.rows.length}
        headings={[t('Дата'), label('operation'), label('accepted'), label('moved'), label('skipped'), label('expiry')]}>
        {data.rows.map(row => <tr key={row._id}>
          <th scope="row" title={row._id}>{stamp(row.createdAt)}</th>
          <td>{label(row.operation)}</td>
          {row.status !== 'complete' ? <td colSpan="3">{label('incomplete')}</td> :
            <><td>{number(row.added)}</td><td>{number(row.moved)}</td><td>{number(row.total - row.added - row.moved)}</td></>}
          <td>{stamp(row.expiresAt)}</td>
        </tr>)}
      </DataTable>}
    {(page > 1 || data?.more) && <div className="dialog-actions">
      <Button disabled={page <= 1} onClick={() => setPage(page - 1)}>{t('Попередня')}</Button>
      <Button disabled={!data?.more} onClick={() => setPage(page + 1)}>{t('Наступна')}</Button>
    </div>}
  </Modal>;
}

export function StockControls({ remote, expiry, setExpiry, pending }) {
  const [batches, setBatches] = useState(false);
  const [threshold, setThreshold] = useState(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState(false);
  const current = remote.data?.threshold;
  async function save(event) {
    event.preventDefault();
    if (saving || current == null || threshold == null) return;
    setSaving(true);
    setError(false);
    try {
      const { botId, type, scope } = remote;
      await voucherApi.threshold(botId, type, scope, Number(threshold));
      setThreshold(null);
      remote.reload();
    } catch { setError(true); }
    finally { setSaving(false); }
  }
  return <div className="stock-controls">
    <Field label={label('expiryInput')} help={label('expiryHint')}>
      <input type="datetime-local" value={expiry} onChange={event => setExpiry(event.target.value)} disabled={pending} />
    </Field>
    <form className="voucher-control" onSubmit={save}>
      <Field label={label('threshold')} help={label('thresholdHint')}>
        <input type="number" min="0" max="1000000" required disabled={current == null || saving}
          value={threshold ?? current ?? ''} onChange={event => setThreshold(event.target.value)} />
      </Field>
      <Button type="submit" icon={Check} disabled={saving || current == null || threshold == null || Number(threshold) === current}>{t('Зберегти')}</Button>
    </form>
    <Button icon={History} onClick={() => setBatches(true)}>{label('batches')}</Button>
    {error && <span role="alert">{label('failed')}</span>}
    {batches && <Batches target={remote} close={() => setBatches(false)} />}
  </div>;
}
