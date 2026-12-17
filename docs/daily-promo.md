# Щоденне промо Studio

## Чинні боти

| Бренд | ID бота | pageBlockId | Кнопка у стартовому меню |
|---|---|---|---|
| Velora | 1785315642907 | 1785315850296 | 🎁 Промокод |
| Navar | 1794917561567 | 1794917639172 | ➡️ Промокод |

На копії від 9 грудня 2026 року обидва боти працюють зі старими сценаріями. У PROMO_BOTS кожен запис має власний рядок pageBlockId. Він вибирає один блок типу message і має пріоритет над позначками dailyPromo. Перепублікація не потрібна. Перед увімкненням перевірити відповідність актуальним переходам.

Для Velora та Navar встановити pageOnly=true в Studio і page_only=true в ApproverBot. Обидва сервери приймають лише режим page. Користувач отримує відповідь після натискання кнопки «Промокод». Дозвіл allowSubscribers відкриває блок підписникам без розсилки. Чернетки CRM та погодження суперадміністратора для цього сценарію відсутні.

Під час пілота allowSubscribers=false. Лише користувачі зі списку testers отримують динамічну сторінку. Решта бачить поточну версію бота. Для прив’язаного блоку без дійсного дозволу використовується поле fallback, типово «Сейчас нет активного промокода.». Клавіатура зберігається, а медіа зі старого блоку можна замінити через file_id бота.

## Сервер Go

API і worker мають отримати однакові PROMO_BOTS і PROMO_API_URL через захищене середовище. Для робочого підключення потрібні BRANDBOT_APPROVER=enabled і BRANDBOT_TELEGRAM=enabled. Опитування промо починається тільки після успішного запуску Telegram. Заборонено запускати два процеси polling з однаковими токенами.

Сторінка стає доступною автоматично за дозволом ApproverBot. Для інших проєктів з увімкненою розсилкою і pageOnly=false потрібне окреме погодження суперадміністратора в CRM.

Для перевірки на окремій знеособленій копії MongoDB виконати з backend-go команду PROMO_REPLAY_CLONE=1 go test -count=1 -run TestPromoSnapshot -v ./internal/polling. Тест імітує ApproverBot і Telegram та працює з тимчасовою базою. На звичайній порожній тестовій MongoDB виконати CRM_DISPOSABLE_MONGO=1 API_DISPOSABLE_MONGO=1 go test -race ./internal/promo ./internal/crm ./internal/polling ./internal/telegram ./internal/studio ./cmd/api.

## Налаштування нового сценарію та сервер Node.js

1. У тестовому боті створити або вибрати доступний блок типу «Повідомлення». Увімкнути «Промокод дня з ApproverBot». Заповнити резервний текст і навігацію. Опублікувати сценарій один раз. Усі позначені блоки бота показують одне і те саме активне промо.
2. У середовищі backend встановити PROMO_API_URL у форматі https://example.invalid/api/promo-delivery/ та PROMO_BOTS як JSON-об’єкт. Ключ — внутрішній ID бота. Значення містить key (унікальний секрет, спільний з проєктом ApproverBot), testers (числові Telegram ID тестових користувачів), rate (повідомлень за секунду, типово 10, максимум 20), allowSubscribers (типово false). Не зберігати секрет у сценарії. Перезапустити процеси після зміни секретів.
3. Тестові акаунти мають розпочати діалог і мати активну підписку. Для медіа використовується Telegram file_id конкретного бота. Фото, відео та анімація передаються відповідними методами Telegram. Текст публікації звичайний, посилання доступні через HTTPS-кнопки.
4. Перевірити режим сторінки, розсилки або обох дій. У комбінованому режимі відсутній блок зупиняє розсилку. Якщо дозвіл вичерпано чи сервіс не відповідає, користувач бачить резервний текст. Для реальної аудиторії потрібні явні дозволи і в ApproverBot, і в конфігурації бота. Користувач може вимкнути проморозсилки командою /stop_promos і відновити через /start_promos.
5. MongoDB зберігає прогрес у promoRuns та окремі результати в promoRecipients. Після 429 враховується retry_after. Для 403 фіксується блокування. Невизначений результат після втрати відповіді або збою потребує ручної звірки без автоматичного повтору. Безпосередньо перед відправкою повторно перевіряються підписка та відмова користувача.
6. Тести запускаються через npm test в backend і demo. Інтеграційний тест dailyPromo використовує тимчасову MongoDB або явно задану PROMO_TEST_MONGO і підміняє Telegram. Збірка Studio — npm run build:studio в demo.

## Перевірка з’єднання та повторні запуски

Кожні 15 секунд Studio передає ознаку опублікованого блоку, кількість унікальних тестових ID та дозвіл на підписників. У списку проєктів ApproverBot ці дані доступні навіть із вимкненою доставкою. Самі ID тестувальників залишаються в Studio. Через 60 секунд без зв’язку показники вважаються застарілими.

Строк дії промокоду в Nova і строк показу в боті незалежні. Дозвіл на показ діє щонайбільше 40 секунд і завершується до наступної запланованої заміни. Коли підтвердження на наступний код ще немає, блок показує резервний текст.

За одночасного запуску процесів MongoDB дозволяє просувати чергу лише одному власнику. Він поновлює дозвіл під час розсилки. Після збою інший процес може продовжити роботу після закінчення 60-секундного дозволу. При 429 час наступної спроби і конкретний запис одержувача зберігаються разом. Невизначені спроби не повторюються автоматично.

## Managed brand connections

Set PROMO_API_URL and the same high-entropy PROMO_STUDIO_SECRET (at least 32 ASCII characters) in ApproverBot and Studio once. Configure PROMO_STUDIO_TESTERS as a JSON array of numeric Telegram IDs. PROMO_STUDIO_SUBSCRIBERS defaults to disabled. Set it to true only for a server allowed to display approved codes to subscribers. ApproverBot also checks brand and campaign permissions. Existing PROMO_BOTS entries retain their own credentials, audiences and block settings.

Mark exactly one published message block as daily promo, enter the ApproverBot project chat_id, and keep neutral fallback content in that block. Copy the displayed bot and block IDs to the brand wizard. Both Studio runtimes derive a scoped token for this bot, project and block. Changing any ID requires updating the pairing. Dynamic bindings allow page updates only. Missing or ambiguous bindings disable the dynamic integration. Publish the scenario after changes. No new per-brand environment entries are needed.

## Uploaded promo media

For page delivery both runtimes advertise `X-Promo-Media: 1`. Only an active job can retrieve the file through authenticated POST `media` using its bot, block, request ID and asset digest. The client verifies SHA-256 and reuses the asset in memory while the same media is current. The first eligible subscriber who opens the page triggers a native Telegram upload. Further responses reuse that bot's file_id. A restart or a changed asset can require a fresh upload. No staging chat, user ID or extra Telegram message is involved. Broadcasts continue to use existing bot-specific Telegram handles.
