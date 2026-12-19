package repository

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
	"helper-go/internal/testdb"
)

// Интеграционные проверки репозиториев на PostgreSQL: неделимость приёма, единственность результатов
// на встречу, неразличимость чужой встречи, полнота истории переходов и конкурентный захват задачи.
// Прогоны не вызывают t.Parallel: они делят одну схему и пересоздают её.

// Запросы триггера, отказывающего вставке задачи: только так на реальной базе видно, что неудача
// последней вставки откатывает встречу и её байты, а не оставляет их сиротами.
const (
	createFailTaskTrigger = `
		CREATE FUNCTION helper_fail_task_insert() RETURNS trigger AS $body$
		BEGIN
			RAISE EXCEPTION 'сбой вставки задачи обработки';
		END;
		$body$ LANGUAGE plpgsql`
	attachFailTaskTrigger = `
		CREATE TRIGGER helper_fail_task_insert
			BEFORE INSERT ON processing_tasks
			FOR EACH ROW EXECUTE FUNCTION helper_fail_task_insert()`
	dropFailTaskTrigger = `DROP TRIGGER IF EXISTS helper_fail_task_insert ON processing_tasks;
		DROP FUNCTION IF EXISTS helper_fail_task_insert()`
)

// Неделимость приёма: сбой вставки задачи не оставляет ни строки встречи, ни её содержимого; удачный
// приём заводит встречу, содержимое, задачу и первую запись истории одним изменением.
func TestMeetingIntakeIsAtomic(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	userID := createUser(t, db, "helper_intake_atomic")
	meetings := NewMeetings(db)

	_, err := db.ExecContext(ctx, createFailTaskTrigger)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, attachFailTaskTrigger)
	require.NoError(t, err)

	_, _, err = meetings.CreateWithContentAndTask(ctx, userID, "встреча.mp3", "audio/mpeg", []byte("байты записи"))
	require.Error(t, err, "сбой вставки задачи обязан прервать приём")

	for table, want := range map[string]int{"meetings": 0, "meeting_contents": 0, "processing_tasks": 0, "task_status_events": 0} {
		assert.Equal(t, want, countRowsWhere(t, db, table), "откат оставил строки в %s", table)
	}

	_, err = db.ExecContext(ctx, dropFailTaskTrigger)
	require.NoError(t, err)

	meeting, task, err := meetings.CreateWithContentAndTask(ctx, userID, "встреча.mp3", "audio/mpeg", []byte("байты записи"))
	require.NoError(t, err, "приём без сбоя обязан пройти")
	assert.NotEmpty(t, meeting.ID)
	assert.NotEmpty(t, task.ID)
	assert.Equal(t, models.TaskCreated, task.Status)
	assert.EqualValues(t, len("байты записи"), meeting.SizeBytes)

	for table, want := range map[string]int{"meetings": 1, "meeting_contents": 1, "processing_tasks": 1, "task_status_events": 1} {
		assert.Equal(t, want, countRowsWhere(t, db, table), "удачный приём неверно заполнил %s", table)
	}

	history := eventsOf(t, db, task.ID)
	require.Len(t, history, 1)
	assert.Empty(t, history[0].From, "первая запись истории не имеет предыдущего статуса")
	assert.Equal(t, models.TaskCreated, history[0].To)
}

// Единственность результатов на встречу: повторная запись расшифровки или выжимки обновляет существующую
// строку (первичный ключ по встрече и ON CONFLICT), а не заводит вторую.
func TestMeetingResultsUniquePerMeeting(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	userID := createUser(t, db, "helper_results_unique")
	meetings, tasks := NewMeetings(db), NewTasks(db)

	meeting, task := mustIntake(t, ctx, meetings, userID)

	claimed, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, task.ID, claimed.ID)

	require.NoError(t, tasks.SaveTranscript(ctx, claimed.ID, meeting.ID, "расшифровка первая", "mock"))
	setTaskStatus(t, db, claimed.ID, models.TaskTranscribed, models.TaskProcessing)
	require.NoError(t, tasks.SaveTranscript(ctx, claimed.ID, meeting.ID, "расшифровка вторая", "mock"))

	var transcript string

	require.NoError(t, db.QueryRowContext(ctx, "SELECT body FROM transcripts WHERE meeting_id = $1", meeting.ID).Scan(&transcript))
	assert.Equal(t, "расшифровка вторая", transcript, "повторная запись обязана перезаписать тело")
	assert.Equal(t, 1, countRowsWhere(t, db, "transcripts"), "расшифровок на встречу должно быть ровно одна строка")

	require.NoError(t, tasks.SaveSummary(ctx, claimed.ID, meeting.ID, "выжимка первая", "mock"))
	setTaskStatus(t, db, claimed.ID, models.TaskSummarized, models.TaskTranscribed)
	require.NoError(t, tasks.SaveSummary(ctx, claimed.ID, meeting.ID, "выжимка вторая", "mock"))

	var summary string

	require.NoError(t, db.QueryRowContext(ctx, "SELECT body FROM summaries WHERE meeting_id = $1", meeting.ID).Scan(&summary))
	assert.Equal(t, "выжимка вторая", summary)
	assert.Equal(t, 1, countRowsWhere(t, db, "summaries"), "выжимок на встречу должно быть ровно одна строка")
}

// Чужая встреча и неизвестная отдаются одной и той же ошибкой с одним текстом: по ответу нельзя узнать,
// существует ли встреча с таким идентификатором.
func TestForeignMeetingIsIndistinguishable(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	owner := createUser(t, db, "helper_owner")
	stranger := createUser(t, db, "helper_stranger")
	meetings := NewMeetings(db)

	meeting, _ := mustIntake(t, ctx, meetings, owner)

	mine, err := meetings.ByIDForUser(ctx, meeting.ID, owner)
	require.NoError(t, err)
	assert.Equal(t, meeting.ID, mine.ID)

	foreign, errForeign := meetings.ByIDForUser(ctx, meeting.ID, stranger)
	require.ErrorIs(t, errForeign, ErrMeetingNotFound)
	assert.Equal(t, models.Meeting{}, foreign)

	unknown, errUnknown := meetings.ByIDForUser(ctx, "5f0c1a44-0000-4000-8000-000000000000", owner)
	require.ErrorIs(t, errUnknown, ErrMeetingNotFound)
	assert.Equal(t, models.Meeting{}, unknown)

	assert.Equal(t, errForeign.Error(), errUnknown.Error(), "отказ по чужой встрече неотличим от отказа по неизвестной")
}

// История статусов пишется при каждом переходе: цепочка приём → захват → расшифровка → выжимка →
// завершение даёт пять записей с непрерывными статусами, а отказ дополняет историю текстом причины.
func TestStatusHistoryRecordsEveryTransition(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	userID := createUser(t, db, "helper_history")
	meetings, tasks := NewMeetings(db), NewTasks(db)

	meeting, task := mustIntake(t, ctx, meetings, userID)

	claimed, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, task.ID, claimed.ID)

	require.NoError(t, tasks.SaveTranscript(ctx, claimed.ID, meeting.ID, "расшифровка", "mock"))
	require.NoError(t, tasks.SaveSummary(ctx, claimed.ID, meeting.ID, "выжимка", "mock"))
	require.NoError(t, tasks.Complete(ctx, claimed.ID))

	want := []struct{ from, to string }{
		{"", models.TaskCreated},
		{models.TaskCreated, models.TaskProcessing},
		{models.TaskProcessing, models.TaskTranscribed},
		{models.TaskTranscribed, models.TaskSummarized},
		{models.TaskSummarized, models.TaskCompleted},
	}

	history := eventsOf(t, db, claimed.ID)
	require.Len(t, history, len(want), "каждый переход обязан оставить запись")

	for i, event := range history {
		assert.Equal(t, want[i].from, event.From, "запись %d истории", i)
		assert.Equal(t, want[i].to, event.To, "запись %d истории", i)
		assert.Empty(t, event.Reason, "у штатного перехода причины быть не должно")
	}

	// Отказ фиксирует причину в той же истории, что и переход.
	_, failed := mustIntake(t, ctx, meetings, userID)

	claimedOther, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, failed.ID, claimedOther.ID, "в обработку попадает следующая задача очереди")

	require.NoError(t, tasks.MarkFailed(ctx, claimedOther.ID, "речевой клиент недоступен"))

	failureHistory := eventsOf(t, db, claimedOther.ID)
	require.Len(t, failureHistory, 3, "история отказа содержит приём, захват и сам отказ")
	assert.Equal(t, models.TaskProcessing, failureHistory[2].From)
	assert.Equal(t, models.TaskFailed, failureHistory[2].To)
	assert.Equal(t, "речевой клиент недоступен", failureHistory[2].Reason)
}

// Конкурентный захват (design D3): два поллера получают разные задачи, а заблокированная другой
// транзакцией задача пропускается — выборка не ждёт освобождения блокировки.
func TestConcurrentClaimSkipsLockedTask(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	userID := createUser(t, db, "helper_concurrent_claim")
	meetings, tasks := NewMeetings(db), NewTasks(db)

	first := make([]string, 0, 2)

	for range 2 {
		_, task := mustIntake(t, ctx, meetings, userID)
		first = append(first, task.ID)
	}

	claimed := claimTwice(t, ctx, tasks)
	assert.ElementsMatch(t, first, claimed, "два поллера не должны получить одну задачу")

	// Третья задача удерживается открытой транзакцией: `FOR UPDATE SKIP LOCKED` обязан пропустить её,
	// поэтому выбор отдаёт «очередь пуста» без ошибки и без ожидания блокировки.
	_, lockedTask := mustIntake(t, ctx, meetings, userID)

	conn, err := db.Conn(ctx)
	require.NoError(t, err)

	defer func() { _ = conn.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)

	defer func() { _ = tx.Rollback() }() //nolint:errdiscarded // Откат после коммита ничего не меняет: транзакция уже завершена.

	var held string

	require.NoError(t, tx.QueryRowContext(ctx, `
		SELECT id FROM processing_tasks WHERE id = $1 FOR UPDATE`, lockedTask.ID).Scan(&held))

	started := time.Now()

	task, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err, "занятая очередь не ошибка")
	assert.False(t, ok, "заблокированная задача не должна быть выбрана")
	assert.Empty(t, task.ID)
	assert.Less(t, time.Since(started), pollIntervalLimit, "ожидание блокировки означало бы отсутствие SKIP LOCKED")

	require.NoError(t, tx.Rollback())

	released, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok, "освобождённая задача обязана выбираться")
	assert.Equal(t, lockedTask.ID, released.ID)
}

// pollIntervalLimit — верхняя граница выбора занятой очереди: она много больше времени обращения к базе,
// но много меньше паузы поллера, поэтому ожидание блокировки не пройдёт незамеченным.
const pollIntervalLimit = 2 * time.Second

// claimTwice запускает два выбора задачи одновременно и возвращает полученные идентификаторы.
func claimTwice(t *testing.T, ctx context.Context, tasks *Tasks) []string {
	t.Helper()

	start := make(chan struct{})
	claims := make(chan string, 2)
	failures := make(chan error, 2)
	wg := sync.WaitGroup{}

	for range 2 {
		wg.Go(func() {
			<-start

			task, ok, err := tasks.ClaimNext(ctx)
			if err != nil {
				failures <- err

				return
			}

			if ok {
				claims <- task.ID
			}
		})
	}

	close(start)
	wg.Wait()
	close(failures)
	close(claims)

	for err := range failures {
		require.NoError(t, err)
	}

	var claimed []string

	for id := range claims {
		claimed = append(claimed, id)
	}

	require.Len(t, claimed, 2, "на две задачи очереди должны прийти два разных захвата")

	return claimed
}

// createUser заводит учётную запись теста и возвращает её идентификатор.
func createUser(t *testing.T, db *sql.DB, login string) string {
	t.Helper()

	var id string

	require.NoError(t, db.QueryRowContext(t.Context(),
		"INSERT INTO users (login, password_hash) VALUES ($1, $2) RETURNING id", login, testdb.DummyPasswordHash()).Scan(&id))

	return id
}

// mustIntake заводит встречу с задачей и возвращает обе записи.
func mustIntake(t *testing.T, ctx context.Context, meetings *Meetings, userID string) (models.Meeting, models.ProcessingTask) {
	t.Helper()

	meeting, task, err := meetings.CreateWithContentAndTask(ctx, userID, "встреча.mp3", "audio/mpeg", []byte("байты записи"))
	require.NoError(t, err)

	return meeting, task
}

// setTaskStatus возвращает задаче статус, из которого выполняется следующий переход: `from` сверяется
// условием перехода, поэтому подстановка не может незаметно подменить состояние.
func setTaskStatus(t *testing.T, db *sql.DB, taskID, from, to string) {
	t.Helper()

	res, err := db.ExecContext(t.Context(), "UPDATE processing_tasks SET status = $1 WHERE id = $2 AND status = $3", to, taskID, from)
	require.NoError(t, err)

	changed, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, changed, "статус задачи изменён не был")
}

// eventsOf читает историю переходов задачи общим механизмом.
func eventsOf(t *testing.T, db *sql.DB, taskID string) []testdb.StatusEvent {
	t.Helper()

	events, err := testdb.EventsOf(context.Background(), db, taskID)
	require.NoError(t, err)

	return events
}

// countRowsWhere возвращает число строк таблицы схемы прогона.
func countRowsWhere(t *testing.T, db *sql.DB, table string) int {
	t.Helper()

	count, err := testdb.CountRows(context.Background(), db, table)
	require.NoError(t, err)

	return count
}
