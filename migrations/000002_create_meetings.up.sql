-- Встреча: узкая строка без материалов. Владелец берётся из токена, смену владельца сервис не предусматривает,
-- удаление учётной записи запрещено внешним ключом, пока у неё есть встречи.
CREATE TABLE meetings (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    source_name   text        NOT NULL,
    content_type  text        NOT NULL,
    size_bytes    bigint      NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- Список встреч владельца в обратном хронологическом порядке — форма выборки из add-meeting-queries.
CREATE INDEX meetings_user_id_created_at_idx ON meetings (user_id, created_at DESC);
