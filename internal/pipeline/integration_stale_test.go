package pipeline

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/llm"
	"helper-go/internal/models"
	"helper-go/internal/repository"
	"helper-go/internal/speech"
)

// Проверка 6.7 спеки concurrency-verification: разбор осиротевших задач на живой базе. Задача в
// рабочем статусе со временем старше порога лежит рядом с молодой задачей и терминальными статусами.
// Порог задаётся временем последней записи (updated_at), поэтому осиротевшим задачам время
// откатывается прямой правкой — так же его откатит время при падении процесса.
//
// Покрытие получает обе границы: `Tasks.InterruptStale` — выбором по порогу, `Pool.SweepOrphans` —
// тем же механизмом через шов `Limits.StaleAge` (в собранном процессе порог — константа; шов здесь
// сокращает ожидание проверки, не меняя кода разбора).
func TestRealDatabaseStaleSweepInterruptsOnlyOldTasks(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings, tasks := repository.NewMeetings(db), repository.NewTasks(db)

	// Порядок заведения важен: выбор очереди берёт старую созданную задачу, поэтому каждая следующая
	// заводится и сразу забирается после предыдущей.
	staleTask := intakeAndClaim(t, ctx, db, meetings, tasks)
	youngTask := intakeAndClaim(t, ctx, db, meetings, tasks)

	_, failedTask := dbIntake(t, ctx, db, meetings)
	claimedFailed, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, failedTask.ID, claimedFailed.ID)
	require.NoError(t, tasks.MarkFailed(ctx, claimedFailed.ID, "речевой клиент отказал"))

	const staleAge = 2 * time.Hour

	rewindTaskAge(t, ctx, db, staleTask.ID, staleAge)
	rewindTaskAge(t, ctx, db, failedTask.ID, staleAge)

	threshold := time.Now().Add(-time.Hour)

	moved, err := tasks.InterruptStale(ctx, threshold, models.ReasonInterrupted)
	require.NoError(t, err)
	assert.Equal(t, 1, moved, "осиротевшая задача ровно одна")

	status, reason := loadTaskState(t, ctx, db, staleTask.ID)
	assert.Equal(t, models.TaskFailed, status, "осиротевшая задача переведена в согласованный статус")
	assert.Equal(t, models.ReasonInterrupted, reason, "причина прерывания сохранена")

	assertLastEvent(t, db, staleTask.ID, models.TaskProcessing, models.TaskFailed, models.ReasonInterrupted)

	// Молодая и терминальная не тронуты: первая моложе порога, вторая не в рабочем статусе — даже со
	// старым временем.
	youngStatus, _ := loadTaskState(t, ctx, db, youngTask.ID)
	assert.Equal(t, models.TaskProcessing, youngStatus, "молодая задача не тронута")

	failedStatus, failedReason := loadTaskState(t, ctx, db, failedTask.ID)
	assert.Equal(t, models.TaskFailed, failedStatus)
	assert.Equal(t, "речевой клиент отказал", failedReason, "терминальная задача сохраняет исход и причину")

	eventsBefore := len(dbEvents(t, db, failedTask.ID))

	repeated, err := tasks.InterruptStale(ctx, threshold, models.ReasonInterrupted)
	require.NoError(t, err)
	assert.Zero(t, repeated, "повторный разбор не меняет ничего")
	assert.Len(t, dbEvents(t, db, failedTask.ID), eventsBefore)

	// `Pool.SweepOrphans` — тот же разбор через шов порога: порог пять минут, осиротевшая задача
	// откатана на два часа, молодая заведена секунды назад. Чтобы разбор конвейера не тронул первую
	// молодую задачу прежнего сценария, она отказана штатной операцией до этого шага.
	require.NoError(t, tasks.MarkFailed(ctx, youngTask.ID, "сценарий исчерпан"))

	orphanTask := intakeAndClaim(t, ctx, db, meetings, tasks)

	rewindTaskAge(t, ctx, db, orphanTask.ID, staleAge)

	pool, err := New(Dependencies{
		Tasks:          tasks,
		Content:        meetings,
		Speech:         speech.New(),
		LLM:            llm.New(),
		SpeechProvider: "mock",
		LLMProvider:    "mock",
		Limits:         Limits{StaleAge: 5 * time.Minute},
	})
	require.NoError(t, err)

	require.NoError(t, pool.SweepOrphans())

	orphanStatus, orphanReason := loadTaskState(t, ctx, db, orphanTask.ID)
	assert.Equal(t, models.TaskFailed, orphanStatus, "осиротевшая задача снята конвейером")
	assert.Equal(t, models.ReasonInterrupted, orphanReason)

	assertLastEvent(t, db, orphanTask.ID, models.TaskProcessing, models.TaskFailed, models.ReasonInterrupted)
}

// intakeAndClaim заводит встречу с задачей и тут же забирает её в обработку — вид задачи
// «в рабочем статусе с свежим временем», из которого время потом откатывают.
func intakeAndClaim(t *testing.T, ctx context.Context, db *sql.DB, meetings *repository.Meetings, tasks *repository.Tasks) models.ProcessingTask {
	t.Helper()

	_, task := dbIntake(t, ctx, db, meetings)

	claimed, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.Truef(t, ok, "задача %s не выбрана", task.ID)
	require.Equal(t, task.ID, claimed.ID)

	return task
}

// rewindTaskAge откатывает время последней записи задачи: так выглядит задача, оставленная
// в рабочем статусе упавшим процессом столько же назад.
func rewindTaskAge(t *testing.T, ctx context.Context, db *sql.DB, taskID string, age time.Duration) {
	t.Helper()

	_, err := db.ExecContext(ctx,
		"UPDATE processing_tasks SET updated_at = now() - $1::interval WHERE id = $2",
		age.String(), taskID)
	require.NoErrorf(t, err, "возраст задачи %s не откатан", taskID)
}

// loadTaskState читает статус и причину отказа задачи прогона.
func loadTaskState(t *testing.T, ctx context.Context, db *sql.DB, taskID string) (taskStatus, failReason string) {
	t.Helper()

	var (
		status string
		reason sql.NullString
	)

	require.NoErrorf(t, db.QueryRowContext(ctx,
		"SELECT status, fail_reason FROM processing_tasks WHERE id = $1", taskID).Scan(&status, &reason),
		"задача %s не найдена", taskID)

	return status, reason.String
}

// assertLastEvent проверяет последнюю запись истории: рабочий статус → отказ с указанной причиной.
func assertLastEvent(t *testing.T, db *sql.DB, taskID, wantFrom, wantTo, wantReason string) {
	t.Helper()

	history := dbEvents(t, db, taskID)
	last := history[len(history)-1]

	assert.Equal(t, wantFrom, last.From, "последний переход задачи %s: %+v", taskID, history)
	assert.Equal(t, wantTo, last.To)
	assert.Equal(t, wantReason, last.Reason)
}
