-- Задача обработки и она же очередь. Статус — текст с CHECK: набор переходов остаётся читаемым в схеме,
-- а переход проверяется условием по прежнему статусу, поэтому гонка двух воркеров не даёт двух состояний.
-- fail_reason заполняется только для отказа; текст ограничением не контролируется — обрезает код.
CREATE TABLE processing_tasks (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    meeting_id  uuid        NOT NULL UNIQUE REFERENCES meetings (id) ON DELETE CASCADE,
    status      text        NOT NULL DEFAULT 'created'
                CHECK (status IN ('created', 'processing', 'transcribed', 'summarized', 'completed', 'failed')),
    fail_reason text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- Частичный индекс служит выбору очереди: пустая очередь не читает таблицу, завершенные задачи в индекс не
-- попадают и разрастаются вместе с историей встреч.
CREATE INDEX processing_tasks_queue_idx ON processing_tasks (created_at)
    WHERE status IN ('created', 'processing', 'transcribed', 'summarized');
