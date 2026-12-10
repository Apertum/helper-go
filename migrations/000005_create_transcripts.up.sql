-- Расшифровка встречи: ровно одна на встречу (первичный ключ по встрече), повторная запись перезаписывает тело.
-- provider фиксирует, какая реализация клиента её получила, — путь к правдивому mock-тесту и будущей подмене.
CREATE TABLE transcripts (
    meeting_id uuid PRIMARY KEY REFERENCES meetings (id) ON DELETE CASCADE,
    body       text        NOT NULL,
    provider   text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
