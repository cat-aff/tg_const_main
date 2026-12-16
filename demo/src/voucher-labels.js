import { getLanguage, locale } from './i18n.js';

const labels = {
  operation: ['Операція', 'Операция', 'Operation'],
  byCode: ['Знайти код у всіх ботах', 'Найти код во всех ботах', 'Find a code across all bots'],
  exact: ['Повний код з урахуванням регістру', 'Полный код с учётом регистра', 'Exact code, case sensitive'],
  low: ['Мало кодів', 'Мало кодов', 'Low stock'],
  empty: ['Закінчилися', 'Закончились', 'Out of stock'],
  issued7d: ['Видано за 7 днів', 'Выдано за 7 дней', 'Issued in 7 days'],
  left: ['Запас у днях', 'Запас в днях', 'Days of stock'],
  basis: ['Залишки можуть оновлюватися до 15 с. Розраховано за кількістю виданих кодів за 7 днів. Прогноз не враховує, коли спливе строк дії кодів.', 'Остатки могут обновляться до 15 с. Расчёт по числу выданных кодов за 7 дней. Прогноз не учитывает, когда истечёт срок действия кодов.', 'Stock may lag by up to 15 s. Based on the last 7 days of issues. Future expirations are excluded from the estimate.'],
  threshold: ['Попереджати при залишку', 'Предупреждать при остатке', 'Notify at or below'],
  thresholdHint: ['0 — лише коли запас вичерпано', '0 — только при пустом запасе', '0 means empty stock only'],
  expiry: ['Діє до', 'Действует до', 'Expires at'],
  expiryInput: ['Строк дії нових кодів', 'Срок действия новых кодов', 'New codes expire at'],
  expiryHint: ['Місцевий час. Залиште порожнім для безстрокових кодів.', 'Местное время. Оставьте пустым для бессрочных кодов.', 'Local time. Leave blank for codes with no expiration.'],
  future: ['Виберіть майбутню дату й час.', 'Выберите будущую дату и время.', 'Choose a future date and time.'],
  expired: ['Прострочено', 'Истёк срок', 'Expired'],
  batches: ['Історія імпорту', 'История импорта', 'Import history'],
  imported: ['Імпортовано', 'Импортировано', 'Imported'],
  import: ['Поповнення', 'Пополнение', 'Import'],
  replace: ['Заміна CSV', 'Замена CSV', 'CSV replacement'],
  move: ['Перенесення', 'Перенос', 'Transfer'],
  skipped: ['Пропущено', 'Пропущено', 'Skipped'],
  accepted: ['Додано', 'Добавлено', 'Added'],
  moved: ['Перенесено', 'Перенесено', 'Transferred'],
  movedFrom: ['Перенесено із запасу', 'Перенесено из запаса', 'Transferred from'],
  kept: ['Перенесені коди зберігають початковий строк дії.', 'Перенесённые коды сохраняют исходный срок действия.', 'Transferred codes keep their original expiration.'],
  released: ['Скасовано дубль видачі', 'Отменена повторная выдача', 'Duplicate issuance reversed'],
  incomplete: ['Без підтвердження', 'Без подтверждения', 'Unconfirmed'],
  first100: ['Показано перші 100 збігів.', 'Показаны первые 100 совпадений.', 'Showing the first 100 matches.'],
  pool: ['Запас', 'Запас', 'Stock pool'],
  issuedAt: ['Дата видачі', 'Дата выдачи', 'Issued at'],
  issueHistory: ['Історія коду', 'История кода', 'Code history'],
  failed: ['Не вдалося виконати дію. Спробуйте ще раз.', 'Не удалось выполнить действие. Попробуйте ещё раз.', 'Action failed. Please try again.'],
};

export function voucherLabel(key) {
  return labels[key][{ uk: 0, ru: 1, en: 2 }[getLanguage()]];
}

export function voucherDate(value) {
  return value ? new Date(value).toLocaleString(locale(), { dateStyle: 'short', timeStyle: 'short' }) : '—';
}

export function expiryValue(value) {
  if (!value) return undefined;
  const time = new Date(value);
  if (!(time.getTime() > Date.now())) throw new Error(voucherLabel('future'));
  return time.toISOString();
}
