# Локальный Docker-запуск

Из PowerShell:

```powershell
cd D:\friendSheep\docker
docker compose up -d --build --wait --wait-timeout 180
```

Compose автоматически объединяет `docker-compose.yml` и
`docker-compose.override.yml`. Заполнять `.env` не нужно: локальные пароли,
JWT-ключ, общий межсервисный токен и адреса уже согласованы в конфигурации.
Оба приложения собираются из текущего исходного кода, включая незакоммиченные
изменения. После правок Go-кода повторите команду с `--build`.

| Сервис | Адрес |
| --- | --- |
| Backend / Swagger | http://localhost:8080/swagger/index.html |
| Публичные справочники backend | http://localhost:8080/api/v2/references |
| Готовность notify | http://localhost:8083/ready |
| Adminer | http://localhost:8082 |
| Mongo Express | http://localhost:8081 |
| PostgreSQL backend | localhost:15432, БД `FriendSheep`, пользователь `postgres`, пароль `local-backend-password` |
| PostgreSQL notify | localhost:15433, БД `notify_service`, пользователь `notify_user`, пароль `local-notify-password` |
| Redis | localhost:6666 |

В Adminer имя сервера — `db` или `notify_db`: интерфейс работает внутри сети
Compose, обе БД слушают там стандартный порт 5432. На хосте выбраны 15432/15433,
чтобы избежать конфликта с установленной локально PostgreSQL.
Backend использует режим `APP_ENV=DEV`, автоматически создаёт схему
через существующий GORM bootstrap и заполняет справочники. Notify применяет
собственные встроенные миграции. Контейнеры ждут готовности зависимостей;
notify запускается после backend, циклической startup-зависимости нет.

Старый контейнер notify с монтированием `/app/.env` будет пересоздан при `up`.
Файлы `.env` не монтируются и не включаются в образы. Папка с именем
`notify_service/.env`, оставшаяся от старого запуска, этому окружению не мешает.

Используются отдельные локальные тома `postgres_dev_data`, `mongo_dev_data` и
`notify_postgres_dev_data`. Старые `postgres_data` и `mongo_data` не удаляются;
новое окружение начинает работу с собственной пустой БД. Данные сохраняются
между обычными остановками и повторными запусками.

```powershell
docker compose ps
docker compose logs --tail=100 backend notify_service
docker compose down
```

`down` без `-v` сохраняет данные. Redis используется как временное хранилище:
после пересоздания его контейнера сессии потребуется создать заново.

Это окружение только для локальной разработки: порты опубликованы на loopback,
а ключи и пароли открыто хранятся в Compose. Внешняя отправка почты, S3-загрузка
файлов и Telegram-бот не входят в этот запуск. Для старта backend и notify
доступ к внешним аккаунтам не требуется. `docker-compose.prod.yml` не входит
в команду выше и не является готовой production-конфигурацией.
