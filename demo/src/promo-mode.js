import { t } from './i18n.js';

// A published block can also be bound by a server-side pageBlockId.
export function promoMode(block, published, runtime) {
  const live = published?.find(item => item.id === block.id);
  const bound = runtime?.blocks?.includes(String(block.id));
  const legacy = !!(bound && !live?.dailyPromo && !live?.promoManual);
  const automatic = !block.promoManual && !!(block.dailyPromo || legacy);
  const publishedAuto = !!(live && !live.promoManual && (live.dailyPromo || legacy));
  const changed = automatic !== publishedAuto || (automatic && block.promoChatId !== live?.promoChatId);
  let state = 'manual';
  if (!live) state = 'draft';
  else if (runtime?.state === 'stopped' || runtime?.state === 'updating') state = runtime.state;
  else if (publishedAuto) state = !runtime ? 'unknown' : !bound ? 'unbound' : runtime.state;
  return { automatic, publishedAuto, changed, state, legacy };
}

export function promoIssue(block, blocks) {
  if (!block.dailyPromo || block.promoManual) return null;
  if (!/^-?[1-9][0-9]{0,18}$/.test(block.promoChatId || '')) return 'id';
  if (blocks.some(other => other.id !== block.id && other.type === 'message' && other.dailyPromo && !other.promoManual)) return 'duplicate';
  return null;
}

export function promoLabel(mode) {
  const source = mode.automatic ? t('Автопромокод') : t('Вручну');
  if (mode.changed) return source + ' · ' + t('Чернетка');
  if (mode.automatic && mode.state === 'disabled') return t('Автопоказ вимкнено');
  if (mode.automatic && ['offline', 'unbound'].includes(mode.state)) return t('Авто · немає зв’язку');
  if (mode.automatic && ['testOnly', 'test'].includes(mode.state)) return t('Авто · лише тест');
  return source;
}
