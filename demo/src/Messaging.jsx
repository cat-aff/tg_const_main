import React, { useCallback, useEffect, useState } from 'react';
import { RefreshCw, Send } from 'lucide-react';
import { BotSelect, Button, Confirm, Empty, Field, Modal, PageHeader, PanelHeader } from './ui';
import { ResourceState } from './LiveAccounts';
import { useLiveResource } from './live-resource';
import { copy, crmError, crmPath, timestamp } from './CrmCopy';
import './Crm.css';

const segments = ['user', 'tag', 'source', 'winners', 'all'];
const ongoing = job => job.status === 'queued' || job.status === 'running';
const audience = (job, giveaways) => {
  if (job.segment === 'promo') return job.value;
  const value = job.segment === 'winners' ? giveaways.find(item => item._id === job.value)?.name || job.value : job.value;
  return [copy(job.segment), value].filter(Boolean).join(' · ');
};

export default function Messaging(props) {
  if (props.actor?.role !== 'superadmin') return <Empty title={copy('restricted')} />;
  return <Workspace key={props.bot.id + props.query} {...props} />;
}

function Workspace({ bot, bots, setBot, request, notify, query }) {
  const path = crmPath(bot.id);
  const resource = useLiveResource(useCallback(signal => request(path + '/campaigns', { signal }), [path, request]));
  const [preview, setPreview] = useState(null);
  const [stopping, setStopping] = useState(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  const { campaigns = [], giveaways = [] } = resource.data ?? {};
  const refresh = resource.reload;
  useEffect(() => {
    if (!campaigns.some(ongoing)) return;
    const timer = setTimeout(refresh, 15000);
    return () => clearTimeout(timer);
  }, [resource.data]);
  async function act(url, json, success) {
    if (busy) return;
    setBusy(true);
    setError('');
    try {
      const result = await request(path + url, { method: 'POST', json });
      success(result);
    } catch (e) { setError(crmError(e)); }
    finally { setBusy(false); }
  }
  function submit(data) {
    act('/preview', data, result => {
      if (result.total > 0) setPreview(result);
      else setError(copy('noAudience'));
    });
  }
  function confirm() {
    act('/campaigns/' + (preview.id || preview._id) + '/confirm', { confirmed: true, total: preview.total }, () => {
      if (!preview._id) setRevision(value => value + 1);
      setPreview(null);
      refresh();
      notify(copy('queued'));
    });
  }
  return <>
    <PageHeader title={copy('messages')} description={copy('help')}>
      <BotSelect bots={bots} value={bot.id} onChange={setBot} />
    </PageHeader>
    {!preview && error && <p role="alert">{error}</p>}
    <div className="crm-compose">
      <Composer key={revision} giveaways={giveaways} query={query} busy={busy} submit={submit} />
      <section className="panel">
        <PanelHeader title={copy('history')}><Button icon={RefreshCw} onClick={refresh}>{copy('reload')}</Button></PanelHeader>
        {!resource.data ? <ResourceState resource={resource} /> : !campaigns.length ? <Empty /> :
          <div className="panel-inset">{campaigns.map(item =>
            <details key={item._id} className="crm-history">
              <summary>{copy(item.status)} · {audience(item, giveaways)} · {item.total}
                <small className="crm-meta">{timestamp(item.scheduledAt || item.created)}</small></summary>
              <p className="crm-message">{item.text}</p>
              {item.status !== 'draft' && <dl className="crm-facts">
                {['sent', 'skipped', 'failed', 'uncertain'].map(field => <div key={field}><dt>{copy(field)}</dt><dd>{item[field] || 0}</dd></div>)}
              </dl>}
              <div className="crm-tools">
                {item.status === 'draft' && <Button disabled={busy} onClick={() => { setError(''); setPreview(item); }}>{copy('review')}</Button>}
                {(ongoing(item) || item.status === 'draft') && <Button disabled={busy} onClick={() => setStopping(item._id)}>{copy('cancel')}</Button>}
              </div>
            </details>)}</div>}
      </section>
    </div>
    {stopping && <Confirm title={copy('cancel')} text={copy('stop')} close={() => setStopping(null)}
      confirmLabel={copy('stopAction')} onConfirm={() => act('/campaigns/' + stopping + '/cancel', {}, refresh)} />}
    {preview && <Review job={preview} bot={bot} giveaways={giveaways} busy={busy} error={error}
      confirm={confirm} close={() => setPreview(null)} />}
  </>;
}

function Composer({ query, giveaways, busy, submit }) {
  const params = new URLSearchParams(query);
  const [segment, setSegment] = useState(params.get('giveaway') ? 'winners' : 'user');
  const [value, setValue] = useState(params.get('giveaway') || params.get('user') || '');
  const [text, setText] = useState('');
  const [at, setAt] = useState('');
  const valid = text.trim() && (segment === 'all' || value.trim());
  return <form className="panel panel-inset stack" onSubmit={event => {
    event.preventDefault();
    if (valid) submit({ segment, value, text, scheduledAt: at ? new Date(at).toISOString() : null });
  }}>
    <Field label={copy('audience')}><select value={segment} onChange={e => { setSegment(e.target.value); setValue(''); }}>
      {segments.map(key => <option key={key} value={key}>{copy(key)}</option>)}
    </select></Field>
    {segment === 'winners' ? <Field label={copy('giveaways')}>
      <select value={value} required onChange={e => setValue(e.target.value)}>
        <option value="">—</option>
        {value && !giveaways.some(g => g._id === value) && <option value={value}>{value}</option>}
        {giveaways.map(item => <option key={item._id} value={item._id}>{item.name}</option>)}
      </select>
    </Field> : segment !== 'all' && <Field label={copy(segment)}>
      <input value={value} required onChange={e => setValue(e.target.value)} pattern={segment === 'user' ? '[0-9]+' : undefined} />
    </Field>}
    <Field label={copy('message')} help={text.length + ' / 4000'}>
      <textarea value={text} rows={7} maxLength={4000} required onChange={e => setText(e.target.value)} />
    </Field>
    <Field label={copy('schedule')} help={copy('scheduleHelp')}>
      <input type="datetime-local" value={at} onChange={e => setAt(e.target.value)} />
    </Field>
    <Button type="submit" variant="primary" disabled={busy || !valid}>{copy('preview')}</Button>
  </form>;
}

function Review({ job, bot, giveaways, confirm, close, busy, error }) {
  const [checked, setChecked] = useState(false);
  return <Modal title={copy('preview')} detail={bot.name + ' · ' + audience(job, giveaways)} close={close}>
    <div className="stack crm-detail">
      <dl className="crm-facts">
        <div><dt>{copy('audience')}</dt><dd>{job.total}</dd></div>
        <div><dt>{copy('schedule')}</dt><dd>{job.scheduledAt ? timestamp(job.scheduledAt) : copy('now')}</dd></div>
      </dl>
      <p className="crm-message">{job.text}</p>
      {job.promo?.media_id && <p>{job.promo.media_kind} · <code>{job.promo.media_id}</code></p>}
      {job.promo?.buttons?.map(({ label, url }, index) => <p key={index}>{label} · {url}</p>)}
      <label className="crm-check"><input type="checkbox" checked={checked} onChange={e => setChecked(e.target.checked)} />{copy('check')}</label>
      {error && <p role="alert">{error}</p>}
    </div>
    <div className="dialog-actions">
      <Button disabled={busy} onClick={close}>{copy('close')}</Button>
      <Button variant="primary" icon={Send} disabled={!checked || busy} onClick={confirm}>{copy('confirm')}</Button>
    </div>
  </Modal>;
}
