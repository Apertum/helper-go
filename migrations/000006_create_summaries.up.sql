-- Краткая выжимка встречи: одна на встречу, перезаписывается повторной обработкой. Ответы на вопросы здесь не
-- хранятся — история вопросов отнесена за пределы MVP (decisions.md §2.6).
CREATE TABLE summaries (
    meeting_id uuid PRIMARY KEY REFERENCES meetings (id) ON DELETE CASCADE,
    body       text        NOT NULL,
    provider   text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
