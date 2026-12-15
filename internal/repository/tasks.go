package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"helper-go/internal/models"
)

// failReasonMaxLen — предел текста причины отказа: он читается человеком через запрос к таблице задач,
// поэтому длинные тексты внешних клиентов обрезаются здесь, а не в журнале.
const failReasonMaxLen = 512

// Запросы выбора очереди и переходов. Каждый переход проверяет предыдущий статус условием: два
// воркера не переводят одну задачу в два состояния сразу, а повторный переход уже завершённой задачи
// отдаётся нулём затронутых строк (design D2).
const (
	// claimNextQuery выбирает первую освободившуюся задачу и блокирует её от других поллеров;
	// SKIP LOCKED нужен именно для этого: занятая задача пропускается, а не ждёт освобождения.
	claimNextQuery = `
		SELECT id, meeting_id
		FROM processing_tasks
		WHERE status = 'created'
		ORDER BY created_at
		FOR UPDATE SKIP LOCKED
		LIMIT 1`
	markProcessingSQL  = `UPDATE processing_tasks SET status = 'processing', updated_at = now() WHERE id = $1 AND status = 'created'`
	markTranscribedSQL = `UPDATE processing_tasks SET status = 'transcribed', updated_at = now() WHERE id = $1 AND status = 'processing'`
	markSummarizedSQL  = `UPDATE processing_tasks SET status = 'summarized', updated_at = now() WHERE id = $1 AND status = 'transcribed'`
	markCompletedSQL   = `UPDATE processing_tasks SET status = 'completed', updated_at = now() WHERE id = $1 AND status = 'summarized'`
	markFailedSQL      = `UPDATE processing_tasks SET status = 'failed', fail_reason = $2, updated_at = now() WHERE id = $1 AND status = $3`
	// retryTaskSQL возвращает завершённую ошибкой задачу в очередь по запросу пользователя (§7):
	// условие по статусу исключает повтор идущей или успешно завершённой обработки, а фильтр по
	// владельцу встречи делает чужую встречу неотличимой от отсутствующей.
	retryTaskSQL = `
		UPDATE processing_tasks
		SET status = 'created', fail_reason = NULL, updated_at = now()
		WHERE meeting_id = $1 AND status = 'failed'
		  AND EXISTS (SELECT 1 FROM meetings AS m WHERE m.id = processing_tasks.meeting_id AND m.user_id = $2)
		RETURNING id`
)

// Результаты записываются вместе со статусом одной транзакцией; первичный ключ по встрече делает
// повторную запись обновлением, поэтому двух транскрипций на встречу не бывает даже при гонке.
const (
	upsertTranscriptSQL = `
		INSERT INTO transcripts (meeting_id, body, provider)
		VALUES ($1, $2, $3)
		ON CONFLICT (meeting_id) DO UPDATE SET body = EXCLUDED.body, provider = EXCLUDED.provider`
	upsertSummarySQL = `
		INSERT INTO summaries (meeting_id, body, provider)
		VALUES ($1, $2, $3)
		ON CONFLICT (meeting_id) DO UPDATE SET body = EXCLUDED.body, provider = EXCLUDED.provider`
)

// Выборки рабочих статусов служат разбору незавершённых задач: завершенные и уже разобранные в
// выборку не попадают, чтобы остановка не переписывала итог успешной обработки.
const (
	statesByIDsQuery = `
		SELECT id, status
		FROM processing_tasks
		WHERE id = ANY($1) AND status IN ('processing', 'transcribed', 'summarized')`
	statesOlderThanQuery = `
		SELECT id, status
		FROM processing_tasks
		WHERE status IN ('processing', 'transcribed', 'summarized') AND updated_at < $1`
)

// taskState — задача в рабочем статусе вместе с этим статусом: он нужен, чтобы запись истории
// содержала настоящий предыдущий статус, а не предполагаемый.
type taskState struct {
	id     string
	status string
}

// Tasks — доступ к задачам обработки: очередь, переходы статусов и разбор незавершённых.
type Tasks struct {
	db *sql.DB
}

// NewTasks создаёт доступ к задачам поверх пула соединений.
func NewTasks(db *sql.DB) *Tasks {
	return &Tasks{db: db}
}

// ClaimNext забирает следующую задачу: выбирает первую из очереди со блокировкой, переводит её в
// обработку и пишет запись истории — всё одной транзакцией, поэтому «задача в обработке, но без
// истории» невозможна. Второй возврат означает пустую очередь и ошибкой не является.
func (r *Tasks) ClaimNext(ctx context.Context) (models.ProcessingTask, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("начало выбора задачи: %w", err)
	}

	//nolint:errdiscarded // Откат после коммита ничего не меняет: транзакция уже завершена.
	defer func() { _ = tx.Rollback() }()

	var task models.ProcessingTask

	err = tx.QueryRowContext(ctx, claimNextQuery).Scan(&task.ID, &task.MeetingID)
	if errors.Is(err, sql.ErrNoRows) {
		return models.ProcessingTask{}, false, nil
	}

	if err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("выбор задачи из очереди: %w", err)
	}

	// Строка уже заблокирована этой транзакцией, поэтому условие по статусу — защита от порядка
	// запросов внутри транзакции, а не от другого поллера.
	if _, err = tx.ExecContext(ctx, markProcessingSQL, task.ID); err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("переход задачи в обработку: %w", err)
	}

	if _, err = tx.ExecContext(ctx, insertEventQuery, task.ID, models.TaskCreated, models.TaskProcessing, ""); err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("добавление записи истории статусов: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("запись перехода в обработку: %w", err)
	}

	task.Status = models.TaskProcessing

	return task, true, nil
}

// SaveTranscript сохраняет расшифровку и переводит задачу в следующий статус одной транзакцией.
func (r *Tasks) SaveTranscript(ctx context.Context, taskID, meetingID, body, provider string) error {
	return r.advance(ctx, taskID, markTranscribedSQL, nil, models.TaskProcessing, models.TaskTranscribed, "",
		func(opCtx context.Context, tx *sql.Tx) error {
			return upsertResult(opCtx, upsertTranscriptSQL, tx, meetingID, body, provider)
		})
}

// SaveSummary сохраняет выжимку и переводит задачу в следующий статус одной транзакцией.
func (r *Tasks) SaveSummary(ctx context.Context, taskID, meetingID, body, provider string) error {
	return r.advance(ctx, taskID, markSummarizedSQL, nil, models.TaskTranscribed, models.TaskSummarized, "",
		func(opCtx context.Context, tx *sql.Tx) error {
			return upsertResult(opCtx, upsertSummarySQL, tx, meetingID, body, provider)
		})
}

// Complete завершает обработку: переход возможен только из статуса выжимки, поэтому «задача
// завершена без выжимки» не получается ни при каком порядке вызовов.
func (r *Tasks) Complete(ctx context.Context, taskID string) error {
	return r.advance(ctx, taskID, markCompletedSQL, nil, models.TaskSummarized, models.TaskCompleted, "", nil)
}

// MarkFailed отказывает задаче с текстом причины. Предыдущий статус берётся из строки задачи, поэтому
// история содержит настоящий переход, а попытка отказать завершённой задаче отдаётся различимой ошибкой.
func (r *Tasks) MarkFailed(ctx context.Context, taskID, reason string) error {
	changed, err := r.interrupt(ctx, statesByIDsQuery, []any{pq.StringArray{taskID}}, reason)
	if err != nil {
		return err
	}

	if changed == 0 {
		return fmt.Errorf("отказ задачи %s: %w", taskID, ErrUnexpectedStatus)
	}

	return nil
}

// MarkInterrupted приводит к согласованному состоянию задачи, забранные этим процессом: каждая из них
// переходит в отказ с текстом об остановке. Часть списка могла завершиться сама — она не затрагивается,
// поэтому отсутствующая задача ошибкой не считается; возвращается число переведённых задач.
func (r *Tasks) MarkInterrupted(ctx context.Context, ids []string, reason string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}

	return r.interrupt(ctx, statesByIDsQuery, []any{pq.Array(ids)}, reason)
}

// InterruptStale разбирает осиротевшие задачи — оставленные в рабочем статусе старше порога, например
// после падения процесса. Возвращает число переведённых задач.
func (r *Tasks) InterruptStale(ctx context.Context, olderThan time.Time, reason string) (int, error) {
	return r.interrupt(ctx, statesOlderThanQuery, []any{olderThan}, reason)
}

// RetryForMeeting возвращает завершённую ошибкой задачу в очередь по запросу пользователя (§7):
// переход «failed → created» с очисткой причины и запись истории выполняются одной транзакцией,
// поэтому задача не может оказаться в очереди без объяснения в истории. Второй возврат различает
// «повтор не требуется»: задача не в отказе либо её нет у этого пользователя — и то и другое отдаётся
// одинаково, чтобы по ответу нельзя было узнать о чужих данных.
func (r *Tasks) RetryForMeeting(ctx context.Context, meetingID, userID string) (models.ProcessingTask, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("начало повтора задачи: %w", err)
	}

	defer func() { _ = tx.Rollback() }() //nolint:errdiscarded // Откат после коммита ничего не меняет: транзакция уже завершена.

	var task models.ProcessingTask

	err = tx.QueryRowContext(ctx, retryTaskSQL, meetingID, userID).Scan(&task.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return models.ProcessingTask{}, false, nil
	}

	if err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("повтор задачи встречи: %w", err)
	}

	if _, err = tx.ExecContext(ctx, insertEventQuery, task.ID, models.TaskFailed, models.TaskCreated, ""); err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("добавление записи истории статусов: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return models.ProcessingTask{}, false, fmt.Errorf("запись повтора задачи: %w", err)
	}

	task.MeetingID = meetingID
	task.Status = models.TaskCreated

	return task, true, nil
}

// txOp — дополнительное действие перехода: запись результата рядом со сменой статуса.
type txOp func(ctx context.Context, tx *sql.Tx) error

// advance выполняет условный переход и, если он удался, добавляет запись истории в той же транзакции.
// Ноль затронутых строк означает, что задача оказалась в другом статусе: это ошибка, а не тихий успех,
// иначе гонка двух воркеров выглядела бы как удачное выполнение.
func (r *Tasks) advance(ctx context.Context, taskID, markSQL string, extraArgs []any, from, to, reason string, extra txOp) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("начало перехода статуса: %w", err)
	}

	defer func() { _ = tx.Rollback() }() //nolint:errdiscarded // Откат после коммита ничего не меняет: транзакция уже завершена.

	args := make([]any, 0, len(extraArgs)+1)
	args = append(args, taskID)
	args = append(args, extraArgs...)

	//nolint:queryargs // Текст запроса — пакетная константа, значения идут плейсхолдерами $n.
	res, err := tx.ExecContext(ctx, markSQL, args...)
	if err != nil {
		return fmt.Errorf("переход статуса %s → %s: %w", from, to, err)
	}

	//nolint:redundantcodetx // счётчик нужен до коммита: ноль затронутых строк отменяет переход.
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("проверка перехода статуса %s → %s: %w", from, to, err)
	}

	if affected == 0 {
		return fmt.Errorf("переход %s → %s: %w", from, to, ErrUnexpectedStatus)
	}

	if extra != nil {
		if err = extra(ctx, tx); err != nil {
			return err
		}
	}

	if _, err = tx.ExecContext(ctx, insertEventQuery, taskID, from, to, reason); err != nil {
		return fmt.Errorf("добавление записи истории статусов: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("запись перехода статуса %s → %s: %w", from, to, err)
	}

	return nil
}

// interrupt переводит задачи из рабочего статуса в отказ: сначала читает настоящие статусы выбранных
// задач, затем для каждой выполняет условный переход и пишет историю — всё одной транзакцией, чтобы
// состояние и его объяснение не разъезжались.
//
// Если условный UPDATE затронул ноль строк, задача к моменту перехода уже вышла из рабочего статуса
// (её перевёл другой процесс): история не пишется и в счётчик не входит — это штатный исход разбора,
// ошибка не возвращается. Иначе история содержала бы переход, которого не было, а счётчик — завышал бы.
func (r *Tasks) interrupt(ctx context.Context, statesSQL string, args []any, reason string) (int, error) {
	text := truncateReason(reason)

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("начало разбора незавершённых задач: %w", err)
	}

	defer func() { _ = tx.Rollback() }() //nolint:errdiscarded // Откат после коммита ничего не меняет: транзакция уже завершена.

	//nolint:queryargs // Текст запроса — пакетная константа, значения идут плейсхолдерами $n.
	states, err := readStates(ctx, tx, statesSQL, args...)
	if err != nil {
		return 0, err
	}

	moved := 0

	for _, state := range states {
		res, execErr := tx.ExecContext(ctx, markFailedSQL, state.id, text, state.status)
		if execErr != nil {
			return 0, fmt.Errorf("переход задачи %s в отказ: %w", state.id, execErr)
		}

		affected, countErr := res.RowsAffected()
		if countErr != nil {
			return 0, fmt.Errorf("проверка перехода задачи %s в отказ: %w", state.id, countErr)
		}

		if affected == 0 {
			continue
		}

		if _, eventErr := tx.ExecContext(ctx, insertEventQuery, state.id, state.status, models.TaskFailed, text); eventErr != nil {
			return 0, fmt.Errorf("добавление записи истории статусов: %w", eventErr)
		}

		moved++
	}

	if err = tx.Commit(); err != nil {
		return 0, fmt.Errorf("запись разбора незавершённых задач: %w", err)
	}

	return moved, nil
}

// readStates читает пары «идентификатор — рабочий статус» выборкой указанной формы.
func readStates(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]taskState, error) {
	//nolint:queryargs // Текст запроса — пакетная константа, значения идут плейсхолдерами $n.
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("чтение незавершённых задач: %w", err)
	}

	defer func() { _ = rows.Close() }() //nolint:errdiscarded // Ответ выбран до конца, ошибке закрытия реагировать нечем.

	var states []taskState

	for rows.Next() {
		var state taskState
		if err = rows.Scan(&state.id, &state.status); err != nil {
			return nil, fmt.Errorf("чтение незавершённых задач: %w", err)
		}

		states = append(states, state)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение незавершённых задач: %w", err)
	}

	return states, nil
}

// upsertResult записывает результат обработки поверх существующего: повторная запись перезаписывает
// тело, количество записей на встречу остаётся равным одному.
func upsertResult(ctx context.Context, query string, tx *sql.Tx, meetingID, body, provider string) error {
	//nolint:queryargs // Текст запроса — пакетная константа, значения идут плейсхолдерами $n.
	if _, err := tx.ExecContext(ctx, query, meetingID, body, provider); err != nil {
		return fmt.Errorf("запись результата встречи: %w", err)
	}

	return nil
}

// truncateReason обрезает текст причины по символам, а не по байтам, чтобы многосимвольная буква не
// оказалась обрезанной посередине.
func truncateReason(reason string) string {
	runes := []rune(reason)
	if len(runes) <= failReasonMaxLen {
		return reason
	}

	return string(runes[:failReasonMaxLen])
}
