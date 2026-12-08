# Локальная база данных

База поднимается compose-файлом. Файла два намеренно: они работают под разными контейнерными
движками на разных машинах разработки, а переменные (`DB_USER`, `DB_PASSWORD`, `DB_NAME`) и наружный
порт 5432 в них общие — `.env` и `DATABASE_DSN` не зависят от машины.

| Машина / движок | Файл | Образ | pgAdmin |
| --- | --- | --- | --- |
| Windows, docker | `docker-compose.yml` | `postgres:16-alpine` | есть, порт 5050 |
| Linux, podman | `docker-compose.podman.yml` | `…/pangolin-db-sberlinux952-pg-vector:15.5-6.5.1` | не заводится |

## Подготовка

```bash
cp .env.example .env    # и заполнить DB_USER, DB_PASSWORD, DB_NAME
```

Под docker дополнительно нужны `PGADMIN_EMAIL` и `PGADMIN_PASSWORD`. Значения должны совпадать с теми,
что попадут в `DATABASE_DSN` сервиса, иначе проверка готовности не пройдёт.

## Windows + docker

```bash
docker compose -f docker-compose.yml up -d
docker compose -f docker-compose.yml down      # остановить, данные остаются в ./postgres_data
```

Те же шаги скриптами PowerShell (переменные сессии и подготовка схемы им тоже нужны):

```powershell
.\deploy\db-up.ps1                            # up -d из корня модуля + ожидание pg_isready
. .\deploy\use-env.ps1                        # .env → переменные сессии, значений не печатает
.\deploy\schema-new.ps1 -Name helper_shared_test
.\deploy\test-db.ps1                          # прогон тестов с базой
.\deploy\db-down.ps1                          # остановить, данные остаются в ./postgres_data
```

Данные здесь — монтирование каталога `./postgres_data`, а не именованный том: «down -v» ничего не
удаляет, полный сброс базы — остановка плюс ручное удаление этого каталога. Скрипты выполняются на
машине с docker; в этом окружении PowerShell недоступен, поэтому они здесь не прогонялись.

Контейнеры: `local_postgres` (порт 5432) и `local_pgadmin` (порт 5050). healthcheck файла проверяет
готовность через `pg_isready`, pgAdmin стартует только после неё. Файл байт-в-байт совпадает с
версией владельца и в этом прогоне не выполнялся.

pgAdmin: <http://localhost:5050>, вход — почта и пароль из `.env` (`PGADMIN_EMAIL`,
`PGADMIN_PASSWORD`). Подключение внутри сети compose: хост `postgres`, порт `5432`, пользователь,
пароль и имя базы — из `.env`.

## Linux + podman (проверено)

```bash
podman-compose -f docker-compose.podman.yml up -d
podman-compose -f docker-compose.podman.yml down        # остановить, данные остаются в томе
podman-compose -f docker-compose.podman.yml down -v     # остановить и удалить данные
```

Выполнять из корня модуля: compose-имя проекта (`helper-go`) берётся из каталога, а `podman-compose`
читает `.env` рядом с файлом. Если `.env` нет, файл передают явно:
`--env-file .tmp/env-db`. Образ внутренний — нужен вход в реестр (`podman login
docker-dev.registry-ci.delta.sbrf.ru`) либо уже загруженный в хранилище podman образ.

Проверенный вывод подъёма на пустом томе:

```text
container_starting: helper_postgres
"ALTER USER"
postgres: ready to accept connections
POSTGRES/OpenShiftPG: STARTED
...
helper_postgres  Up 25 seconds (healthy)
```

Особенности podman-варианта — все проверены на образе 15.5-6.5.1:

- **кластер слушает внутренний порт 5433**, наружный остаётся 5432 (`127.0.0.1:5432:5433`): публикация
  только на петлевой интерфейс, база не слушает все адреса хоста. Проверка готовности тоже смотрит
  на 5433;
- **данные в именованном томе** `helper_postgres_data` (полное имя с префиксом проекта —
  `helper-go_helper_postgres_data`), а не в `./postgres_data`, как под docker. В rootless podman
  файлы кластера принадлежат не хостовому пользователю, и каталог внутри модуля становится нечитаемым
  для него: `go vet ./...` и `go build ./...` падают на обходе дерева с
  `open postgres_data: permission denied`. Том снимает необходимость ручного `podman unshare chown`;
- **роль и базу создаёт `deploy/pangolin-init.sh`**: entrypoint образа выполняет только `initdb` и
  `ALTER USER … PASSWORD`, но не создаёт пользователя и базу из `POSTGRES_USER`/`POSTGRES_DB`. Без
  скрипта подъём с `DB_NAME=helper` заканчивается ошибкой `database "helper" does not exist` и выходом
  2. Скрипт монтируется в `/user_scripts.d/00-app-user.sh` — имя сортируется раньше `01-init.sql`
  образа, который выполняется уже в базе `$POSTGRES_DB` и без неё падает. Скрипт идемпотентен, повторный
  подъём ничего не меняет. Файл обязан быть исполняемым (`chmod 755 deploy/pangolin-init.sh`), иначе
  кластер отвечает `bash: /user_scripts.d/00-app-user.sh: Permission denied`;
- **`restart: on-failure:2`**: первый старт на пустом томе выходит кодом 2 — образ поднимает кластер
  для пользовательских скриптов асинхронно, и скрипты успевают подключиться раньше готовности
  (`psql: couldn't connect to server`). Повторная попытка доводит базу до рабочего состояния;
  бесконечный рестарт скрыл бы настоящую ошибку конфигурации, поэтому попыток две;
- **данные в `PGDATA=/pgdata/data`** (в образе — `/pgdata`), `PGUSER=postgres`;
- остановка кластера штатная и занимает до минуты — `down` выглядит зависшим, это нормальное
  завершение Postgres.

pgAdmin в podman-варианте не заводится: в образе банка его нет, а лишняя служба в локальной базе не
нужна.

## Подключение приложения

Снаружи контейнера — `localhost:5432`, учётные данные из `.env`:

```text
postgres://<DB_USER>:<DB_PASSWORD>@localhost:5432/<DB_NAME>?sslmode=disable
```

Тот же адрес работает и keyword/value-формой (`host=localhost port=5432 user=… password=… dbname=…
sslmode=disable`); миграции же понимают только URL-форму, поэтому для сервиса удобнее она.

Проверить доступность базы без клиента сервиса (на хосте `psql` и `curl` могут отсутствовать — клиент
берётся из того же образа):

```bash
podman exec helper_postgres psql -U "$DB_USER" -d "$DB_NAME" -c 'SELECT version();'
# проверка с хоста тем же образом, без установки клиента:
podman run --rm --network host --entrypoint psql <образ> \
  "postgres://<DB_USER>:<DB_PASSWORD>@127.0.0.1:5432/<DB_NAME>?sslmode=disable" -tAc 'SELECT version();'
docker exec local_postgres psql -U "$DB_USER" -d "$DB_NAME" -c 'SELECT version();'
```

Проверенный вывод: `PostgreSQL 15.5 ... pangolin db release 6.5.1` и `helper | helper` — роль и база
созданы, доступ по TCP с хоста работает.

## Проверенность команд

Podman-раздел описывает команды фактического прогона 2026-12-01: образ `15.5-6.5.1` поднят из
локального хранилища podman, состояние `Up (healthy)`, версия и доступ с хоста подтверждены выводом
выше, база использовалась интеграционными тестами и E2E-проверкой сервиса
(`openspec/changes/add-service-foundation/tasks.md`, задачи 1.5, 4.2, 5.2, 9.3).

Docker-раздел повторяет `docker-compose.yml` владельца: в этом окружении docker недоступен, поэтому
команды не выполнялись.
