-- Учётные записи: логин с необратимым хешем пароля. Идентификатор назначает база,
-- gen_random_uuid() доступен с PostgreSQL 13 — нижней границе поддерживаемых версий.
CREATE TABLE users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    login         text NOT NULL UNIQUE,
    password_hash text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);
