-- История статусов задачи: append-only, запись вставляется тем же изменением, что и сам переход. Служит и
-- диагностикой задержек конвейера, и доказательством того, что переход не был пропущен.
CREATE TABLE task_status_events (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id    uuid        NOT NULL REFERENCES processing_tasks (id) ON DELETE CASCADE,
    from_status text,
    to_status  text        NOT NULL,
    reason     text,
    occurred_at timestamptz NOT NULL DEFAULT now()
);

-- Хронология одной задачи — форма чтения истории при разборе отказа.
CREATE INDEX task_status_events_task_id_occurred_at_idx ON task_status_events (task_id, occurred_at);
