import React, { useEffect, useState } from 'react';
import { PencilLine, RefreshCw } from 'lucide-react';
import { t } from './i18n.js';
import { Field } from './ui';
import { studioApi } from './studio-api.js';
import { productionStudio } from './workspace-mode.js';
import { promoIssue } from './promo-mode.js';

export function usePromoStatus(id, revision) {
  const [result, setResult] = useState(null);
  useEffect(() => {
    if (!productionStudio || !id) return;
    const controller = new AbortController();
    let timer;
    async function poll() {
      try {
        const data = await studioApi.request('/studio/bots/' + encodeURIComponent(id) + '/promo-status',
          { signal: controller.signal, timeout: 8000 });
        if (!controller.signal.aborted) setResult({ id, revision, data });
      } catch {
        if (!controller.signal.aborted) setResult(null);
      }
      if (!controller.signal.aborted) timer = setTimeout(poll, 15000);
    }
    poll();
    return () => { controller.abort(); clearTimeout(timer); };
  }, [id, revision]);
  if (!result || result.id !== id || result.revision !== revision) return null;
  const { data } = result;
  return data.revision != null && data.revision !== revision ? { state: 'updating' } : data;
}

const states = {
  manual: 'Вручну. Текст не змінюється автоматично.',
  draft: 'Блок ще не опубліковано.',
  stopped: 'Бот зупинено.',
  unknown: 'Не вдалося перевірити автооновлення.',
  updating: 'Версії сценарію відрізняються. Перевірте публікацію.',
  unbound: 'Автооновлення не працює. Перевірте прив’язку блоку.',
  offline: 'Немає підтвердження зв’язку з ApproverBot.',
  disabled: 'Автопоказ вимкнено. Користувачі бачать резервний текст.',
  testOnly: 'Лише тестовий режим. Підписники бачать резервний текст.',
  test: 'Промокод бачать лише тестувальники.',
  waiting: 'Активного промокоду немає. Показується резервний текст.',
  subscribers: 'Підписники бачать актуальний промокод з ApproverBot.',
};

export function promoWarning(issue) {
  if (issue === 'id') return t('Вкажіть числовий chat_id проєкту ApproverBot.');
  if (issue === 'duplicate') return t('Залиште автооновлення лише в одному блоці бота.');
}

export default function PromoSource({ bot, block, mode, update, publishable }) {
  const { automatic, changed, state, legacy } = mode;
  const warning = promoWarning(promoIssue(block, publishable));
  const reachable = publishable.some(item => item.id === block.id);
  function select(auto) {
    if (auto === automatic) return;
    update({ dailyPromo: auto, promoManual: !auto });
  }
  return <div className="promo-source">
    <div className="promo-switch" role="group" aria-label={t('Джерело повідомлення')}>
      <button type="button" aria-pressed={!automatic} onClick={() => select(false)}><PencilLine size={14}/>{t('Вручну')}</button>
      <button type="button" aria-pressed={automatic} onClick={() => select(true)}><RefreshCw size={14}/>{t('Автопромокод')}</button>
    </div>
    <div className="promo-current" role="status" data-state={state}>
      <strong>{t('Зараз у боті')}</strong> {t(states[state] || states.unknown)}
    </div>
    {!reachable && automatic ? <small className="promo-warning">{t('Додайте перехід до блоку, щоб його опублікувати.')}</small>
      : changed && <small className="promo-change">{automatic
        ? t('Після публікації джерелом стане ApproverBot.')
        : t('Після публікації бот завжди показуватиме ваш текст.')}</small>}
    {automatic && <>
      <small>{t('Погоджений промокод замінює текст у відповіді бота за розкладом. Резервний текст зберігається.')}</small>
      {legacy ? <small>{t('Прив’язку задано на сервері.')}</small> :
        <details open={!!warning} className="promo-binding">
          <summary>{t('Прив’язка до ApproverBot')}</summary>
          <Field label={t('ID проєкту ApproverBot')} help={t('Для нового підключення вкажіть chat_id та опублікуйте один блок на бота.')}>
            <input value={block.promoChatId || ''} maxLength={20} pattern="-?[1-9][0-9]{0,18}" aria-invalid={!!warning}
              onChange={event => update({ promoChatId: event.target.value.trim() })} />
          </Field>
          <small>Bot ID · {bot.id}<br />Block ID · {block.id}</small>
        </details>}
      {warning && <small role="alert" className="promo-warning">{warning}</small>}
    </>}
  </div>;
}
