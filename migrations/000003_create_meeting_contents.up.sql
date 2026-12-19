-- Материалы встречи отдельно от узкой строки: байты читаются конвейером и не попадают в обычные выборки.
-- Первичный ключ по встрече делает повторную запись байтов невозможной, каскад убирает их вместе со встречей.
CREATE TABLE meeting_contents (
    meeting_id uuid PRIMARY KEY REFERENCES meetings (id) ON DELETE CASCADE,
    payload    bytea NOT NULL
);
