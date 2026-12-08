#!/bin/bash
# Создаёт учётную запись и базу приложения в образе Pangolin DB.
#
# Штатный entrypoint образа выполняет только initdb от имени PGUSER (по умолчанию postgres) и
# ставит пароль суперпользователю из POSTGRES_PASSWORD; переменные POSTGRES_USER и POSTGRES_DB он
# использует лишь для подключения к уже существующей базе. Без этого скрипта запуск с DB_NAME,
# отличным от postgres, заканчивается ошибкой «database "helper" does not exist» и выходом 2.
#
# Файл монтируется в /user_scripts.d под именем, которое сортируется раньше 01-init.sql: тот запускается
# с --dbname $POSTGRES_DB и без созданной базы падает. Скрипт идемпотентен — повторный подъём контейнера
# ничего не меняет.
set -euo pipefail

# Образ передаёт в контейнер только POSTGRES_PASSWORD; имена пользователя и базы приходят из
# compose-файла. Если подстановка не сработала (.env не заполнен), продолжать нельзя: иначе
# создалась бы роль с пустым именем.
: "${POSTGRES_USER:?не передана POSTGRES_USER — проверьте DB_USER в .env}"
: "${POSTGRES_PASSWORD:?не передана POSTGRES_PASSWORD — проверьте DB_PASSWORD в .env}"
: "${POSTGRES_DB:?не передана POSTGRES_DB — проверьте DB_NAME в .env}"

run_sql() {
  psql -v ON_ERROR_STOP=1 --username "$PGUSER" --no-password --no-psqlrc --dbname postgres -c "$1"
}

role_exists=$(psql -tA --username "$PGUSER" --no-password --no-psqlrc --dbname postgres \
  -c "SELECT 1 FROM pg_roles WHERE rolname = '$POSTGRES_USER'")

if [ -z "$role_exists" ]; then
  run_sql "CREATE ROLE \"$POSTGRES_USER\" LOGIN PASSWORD '$POSTGRES_PASSWORD'"
fi

db_exists=$(psql -tA --username "$PGUSER" --no-password --no-psqlrc --dbname postgres \
  -c "SELECT 1 FROM pg_database WHERE datname = '$POSTGRES_DB'")

if [ -z "$db_exists" ]; then
  run_sql "CREATE DATABASE \"$POSTGRES_DB\" OWNER \"$POSTGRES_USER\""
fi

run_sql "GRANT ALL PRIVILEGES ON DATABASE \"$POSTGRES_DB\" TO \"$POSTGRES_USER\""
