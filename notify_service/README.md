# friendSheep notify_service

`notify_service` развёртывается как отдельный сервер и подключается только к
собственной PostgreSQL. Он владеет тремя независимыми durable-процессами:

- lifecycle scheduling P0.2b: получает lifecycle outbox монолита и вызывает
  идемпотентную lifecycle-команду;
- event reminders P0.3: получает отдельный notification-intent outbox,
  разворачивает schedule revision в jobs `T−24h`, `T−6h`, `T−1h`, разрешает
  актуальных получателей и сохраняет authoritative inbox/read state;
- event statistics P0.4: получает отдельный statistics trigger outbox и вызывает
  идемпотентную команду расчёта монолита. Исходные факты, пары и агрегаты
  пользователей хранятся только в монолите.

Монолит остаётся источником истины для Event/User, участников, пользовательской
авторизации и preferences. Сервисы не импортируют реализацию друг друга и не
обращаются к чужой БД. Канал `in_app` атомарно сохраняет входящее и результат
доставки. Для каждой активной привязки можно добавить отдельную отправку через FCM.

## Запуск

Задайте обязательные `NOTIFY_DATABASE_URL`, `NOTIFY_MONOLITH_BASE_URL` и
`NOTIFY_SERVICE_TOKEN` по образцу `.env.example`, затем выполните:

```text
go run .
```

Процесс не загружает `.env`. Локальные инструменты разработки могут экспортировать
значения из игнорируемого файла до запуска процесса.

Для команды статистики предусмотрены отдельные необязательные
`NOTIFY_STATISTICS_HTTP_TIMEOUT=30s` и `NOTIFY_STATISTICS_JOB_LEASE_DURATION=2m`;
lease должен превышать HTTP timeout. Source polling сохраняет общий короткий
`NOTIFY_MONOLITH_HTTP_TIMEOUT`. Перед production deployment измерьте обработку
максимального мероприятия на целевой инфраструктуре с запасом к timeout.

### Реестр устройств

Реестр включается при заполнении всех пяти `NOTIFY_PUSH_*` из `.env.example`.
`NOTIFY_PUSH_ALLOWED_SCOPES` задаёт пары `project:environment` через запятую.
Три ключа должны быть разными. Для каждого сгенерируйте 32 случайных байта,
закодируйте их в base64url без `=` и сохраните в хранилище секретов. Реплики,
работающие с одной БД, используют одинаковые ключи и ID ключа шифрования.
Сохраните этот набор при перезапуске для чтения адресов и повторов команд.
При пустом наборе реестр выключен, при частичной настройке запуск отклоняется.

### Отправка через FCM HTTP v1

По умолчанию `NOTIFY_FCM_ENABLED=false`. В этом режиме процесс запускается без
Google credentials и пропускает push-цели при выборе работы. Выбор канала в
монолите управляется отдельно через `NOTIFY_EVENT_REMINDER_PUSH_ENABLED`.

Перед тестовой отправкой подтвердите [ротацию ключей](SECURITY_ROTATION.md).
Настройте реестр и разрешённые пары проекта и окружения. Для каждого целевого
проекта включите Cloud Messaging API и выдайте сервисной учётной записи право
`cloudmessaging.messages.create`. Используйте Application Default Credentials
среды исполнения или `GOOGLE_APPLICATION_CREDENTIALS` с путём к секрету за
пределами репозитория. Сервис запрашивает OAuth scope `firebase.messaging`.
Для iOS загрузите ключ APNs в Firebase, включите Push Notifications для
идентификатора приложения и запросите разрешение на устройстве.

#### Куда положить JSON-ключ Firebase

Для сборки Go-бинарника и Docker-образа ключ не нужен. При запуске с файловыми
учётными данными `notify_service` читает JSON-ключ сервисного аккаунта Google
(`"type": "service_account"`). В Firebase Console его можно создать в настройках
проекта в разделе **Service accounts → Generate new private key**.
Файл `google-services.json` относится к Android-приложению.

**Windows и PowerShell.** Сохраните серверный JSON вне репозитория, например
в `D:\secrets\friendSheep\firebase-admin.json`. Ограничьте доступ к файлу
учётной записью, запускающей сервис. После настройки обязательных переменных
и реестра устройств выполните из каталога `notify_service` в той же сессии:

```powershell
$env:GOOGLE_APPLICATION_CREDENTIALS = 'D:\secrets\friendSheep\firebase-admin.json'
$env:NOTIFY_FCM_ENABLED = 'true'
go run .
```

**Docker Compose.** Подключите тот же файл при запуске контейнера. Добавьте
фрагмент к существующей конфигурации Compose, сохранив параметры подключения
и все пять переменных `NOTIFY_PUSH_*` в окружении сервиса:

```yaml
services:
  notify_service:
    environment:
      NOTIFY_FCM_ENABLED: "true"
      GOOGLE_APPLICATION_CREDENTIALS: /run/secrets/firebase-admin.json
    secrets:
      - firebase-admin.json

secrets:
  firebase-admin.json:
    file: D:/secrets/friendSheep/firebase-admin.json
```

В `file` укажите путь на хосте. В `GOOGLE_APPLICATION_CREDENTIALS` укажите путь
внутри контейнера. Проверьте, что пользователь контейнера `notify` может читать
файл, и пересоздайте контейнер. Оставьте ключ доступным на всё время работы
процесса для обновления OAuth-токена.

#### Обработка отправки

При `NOTIFY_FCM_ENABLED=true` процесс проверяет конфигурацию реестра и загружает
ADC при запуске. Ошибки получения OAuth-токена видны в журнале как `fcm_auth`,
ошибки прав и проекта — как `fcm_config`. Подтверждённый `UNREGISTERED` отключает
только отправленную версию адреса. При 429 повтор возможен минимум через минуту.
Для временных ошибок учитываются backoff, Retry-After и срок напоминания.
При откате выключите оба флага и перезапустите соответствующие процессы.
Перед повторной отправкой проверяются срок, ревизия, сессия и привязка.

Сообщение содержит нейтральный текст и строковые поля `schemaVersion`,
`notificationId`, `action=open_notification`. Android получает остаток TTL
в секундах, APNs — абсолютный срок. В фоне системное уведомление открывает
приложение по нажатию. На переднем плане показом управляет клиент. Ответ FCM
фиксирует принятие сообщения и его ID. При потере ответа возможен повтор,
который клиент распознаёт по `notificationId`. Прочтение требует отдельного PATCH.

#### Метрики push

`GET /internal/v1/push/metrics` требует `X-Internal-Token`. Поля `acceptedTotal`,
`temporaryErrorsTotal`, `rejectedTotal` и `invalidAddressTotal` считают результаты
вызовов отправителя с запуска процесса. Общие для реплик поля `queued`,
`oldestQueuedSeconds` и `expiredTargets` отражают размер и возраст очереди,
а также число просроченных целей в очереди и сохранённых завершений по сроку.
При перезапуске реплики её счётчики попыток обнуляются. `acceptedTotal`
показывает, сколько отправок принял FCM. Показ на телефоне и открытие
уведомления этим методом не отслеживаются.

## HTTP API

- `GET /health` сообщает, что HTTP-процесс работает.
- `GET /ready` проверяет собственную БД сервиса. Временная недоступность
  монолита видна в retry logs, но не делает локальную БД неготовой.
- `/internal/v1/users/{userId}/notifications`, `/unread-count` и
  `PATCH /internal/v1/users/{userId}/notifications/{notificationId}/read`
  доступны только с `X-Internal-Token`. Их вызывает монолит после проверки
  пользовательского JWT; сам `notify_service` JWT не принимает.
- `PUT /internal/v1/push-devices/{installationId}` регистрирует или обновляет
  установку, `POST /internal/v1/push-devices/{installationId}/detach` отвязывает её.
  Оба маршрута требуют `X-Internal-Token` и `X-Installation-Secret`. Включение и
  версии привязки описаны в [контракте v1](../backend/docs/mobile_push_contract_v1.md).

Стабильная cursor pagination использует `(created_at DESC, id DESC)`. Отметка
прочитанным проверяет ownership, идемпотентна и не заменяет исходный `readAt`.

Подробности ingestion, окон доставки, state machines, retry, lease, каналов и
восстановления после простоя описаны в `docs/architecture.md`. Межсервисные
контракты и общие versioned fixtures находятся в `../backend/docs/internal/`.
