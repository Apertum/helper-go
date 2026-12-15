package repository

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

// taskTestID — идентификатор задачи в юнитах; meetings_test.go использует его как результат вставки задачи.
const taskTestID = "9d8c7b6a-5e4f-4d3c-8b2a-1f0e9d8c7b6a"

// newTasksMock подставляет мокированное соединение для проверок переходов статусов.
func newTasksMock(t *testing.T) (*Tasks, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return NewTasks(db), mock
}

// stateRows — форма выборки рабочих задач: идентификатор и настоящий статус.
func stateRows(states ...taskState) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"id", "status"})
	for _, state := range states {
		rows.AddRow(state.id, state.status)
	}

	return rows
}

// TestClaimNextChecksQueueSemantics проверяет выбор очереди: блокирующая выборка, переход в обработку и
// запись истории — одной транзакцией, иначе задача могла бы остаться в обработке без объяснения.
func TestClaimNextChecksQueueSemantics(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(claimNextQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "meeting_id"}).AddRow(taskTestID, testID))
	mock.ExpectExec(regexp.QuoteMeta(markProcessingSQL)).WithArgs(taskTestID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskCreated, models.TaskProcessing, "").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	task, found, err := repo.ClaimNext(context.Background())

	require.NoError(t, err)
	require.True(t, found, "незавершённая задача обязана быть выбрана")
	assert.Equal(t, taskTestID, task.ID)
	assert.Equal(t, testID, task.MeetingID)
	assert.Equal(t, models.TaskProcessing, task.Status)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestClaimNextEmptyQueueIsNotError проверяет пустую очередь: отсутствие задачи — нормальный исход
// поллера, а не ошибка, иначе каждый цикл отдыха писал бы ошибку в журнал.
func TestClaimNextEmptyQueueIsNotError(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(claimNextQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "meeting_id"}))
	mock.ExpectRollback()

	task, found, err := repo.ClaimNext(context.Background())

	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, task.ID)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSaveTranscriptWritesResultAndStatus проверяет, что расшифровка и статус записаны одной
// транзакцией: наблюдатель не увидит статус transcribed без тела расшифровки.
func TestSaveTranscriptWritesResultAndStatus(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(markTranscribedSQL)).WithArgs(taskTestID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(upsertTranscriptSQL)).
		WithArgs(testID, "текст расшифровки", "mock").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskProcessing, models.TaskTranscribed, "").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	require.NoError(t, repo.SaveTranscript(context.Background(), taskTestID, testID, "текст расшифровки", "mock"))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestAdvanceRefusesUnexpectedStatus проверяет гонку двух воркеров: ноль затронутых строк — различимая
// ошибка, а не тихий успех; транзакция при этом откатывается и ничего не записывает.
func TestAdvanceRefusesUnexpectedStatus(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(markCompletedSQL)).WithArgs(taskTestID).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	err := repo.Complete(context.Background(), taskTestID)

	require.ErrorIs(t, err, ErrUnexpectedStatus)
	require.NoError(t, mock.ExpectationsWereMet(), "запись результата и истории после неудачного перехода недопустима")
}

// TestSaveSummaryWritesResultAndStatus проверяет переход из расшифровки в выжимку той же связкой.
func TestSaveSummaryWritesResultAndStatus(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(markSummarizedSQL)).WithArgs(taskTestID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(upsertSummarySQL)).
		WithArgs(testID, "выжимка", "mock").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskTranscribed, models.TaskSummarized, "").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	require.NoError(t, repo.SaveSummary(context.Background(), taskTestID, testID, "выжимка", "mock"))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMarkFailedUsesRealPreviousStatus проверяет, что история отказа содержит настоящий предыдущий
// статус задачи, а не предполагаемый: выборка читает статус до перехода.
func TestMarkFailedUsesRealPreviousStatus(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	const reason = "речевой клиент недоступен"

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(statesByIDsQuery)).WithArgs(sqlmock.AnyArg()).
		WillReturnRows(stateRows(taskState{id: taskTestID, status: models.TaskTranscribed}))
	mock.ExpectExec(regexp.QuoteMeta(markFailedSQL)).WithArgs(taskTestID, reason, models.TaskTranscribed).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskTranscribed, models.TaskFailed, reason).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	require.NoError(t, repo.MarkFailed(context.Background(), taskTestID, reason))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMarkFailedRefusesFinishedTask проверяет отказ для задачи, которой среди рабочих нет: завершённую
// задачу перевести в отказ нельзя, и это ошибка, а не пустой успех.
func TestMarkFailedRefusesFinishedTask(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(statesByIDsQuery)).WithArgs(sqlmock.AnyArg()).WillReturnRows(stateRows())
	mock.ExpectCommit()

	err := repo.MarkFailed(context.Background(), taskTestID, "причина")

	require.ErrorIs(t, err, ErrUnexpectedStatus)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMarkFailedTruncatesReason проверяет предел длины текста причины: длинные сообщения внешних
// клиентов не растягивают таблицу и не мешают чтению истории.
func TestMarkFailedTruncatesReason(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	long := strings.Repeat("о", failReasonMaxLen+100)
	trimmed := strings.Repeat("о", failReasonMaxLen)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(statesByIDsQuery)).WithArgs(sqlmock.AnyArg()).
		WillReturnRows(stateRows(taskState{id: taskTestID, status: models.TaskProcessing}))
	mock.ExpectExec(regexp.QuoteMeta(markFailedSQL)).WithArgs(taskTestID, trimmed, models.TaskProcessing).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskProcessing, models.TaskFailed, trimmed).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	require.NoError(t, repo.MarkFailed(context.Background(), taskTestID, long))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMarkInterruptedMovesOnlyWorkingTasks проверяет разбор незавершённых задач этого процесса:
// переводятся только вернувшиеся из рабочей выборки, каждая со своим предыдущим статусом.
func TestMarkInterruptedMovesOnlyWorkingTasks(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	other := "5e4d3c2b-1a09-4876-9543-210fedcba987"

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(statesByIDsQuery)).WithArgs(sqlmock.AnyArg()).
		WillReturnRows(stateRows(
			taskState{id: taskTestID, status: models.TaskProcessing},
			taskState{id: other, status: models.TaskSummarized},
		))
	mock.ExpectExec(regexp.QuoteMeta(markFailedSQL)).WithArgs(taskTestID, models.ReasonInterrupted, models.TaskProcessing).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskProcessing, models.TaskFailed, models.ReasonInterrupted).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(markFailedSQL)).WithArgs(other, models.ReasonInterrupted, models.TaskSummarized).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(other, models.TaskSummarized, models.TaskFailed, models.ReasonInterrupted).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	moved, err := repo.MarkInterrupted(context.Background(), []string{taskTestID, other}, models.ReasonInterrupted)

	require.NoError(t, err)
	assert.Equal(t, 2, moved)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMarkInterruptedSkipsTasksAlreadyMoved: условный UPDATE первой задачи затронул ноль строк — её
// успел перевести другой процесс. История на неё не пишется и в счётчик не входит: фиктивный переход
// «рабочий → отказ» означал бы состояние, которого не было. Штатный исход ошибкой не считается.
func TestMarkInterruptedSkipsTasksAlreadyMoved(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	other := "5e4d3c2b-1a09-4876-9543-210fedcba987"

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(statesByIDsQuery)).WithArgs(sqlmock.AnyArg()).
		WillReturnRows(stateRows(
			taskState{id: taskTestID, status: models.TaskProcessing},
			taskState{id: other, status: models.TaskSummarized},
		))
	mock.ExpectExec(regexp.QuoteMeta(markFailedSQL)).WithArgs(taskTestID, models.ReasonInterrupted, models.TaskProcessing).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(markFailedSQL)).WithArgs(other, models.ReasonInterrupted, models.TaskSummarized).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(other, models.TaskSummarized, models.TaskFailed, models.ReasonInterrupted).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	moved, err := repo.MarkInterrupted(context.Background(), []string{taskTestID, other}, models.ReasonInterrupted)

	require.NoError(t, err)
	assert.Equal(t, 1, moved, "считается только подтверждённая смена статуса")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMarkInterruptedWithoutIDSendsNoQueries проверяет пустой список: обращений к базе быть не должно,
// иначе остановка процесса без забранных задач делала бы лишнее запрос.
func TestMarkInterruptedWithoutIDSendsNoQueries(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	moved, err := repo.MarkInterrupted(context.Background(), nil, models.ReasonInterrupted)

	require.NoError(t, err)
	assert.Zero(t, moved)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestInterruptStaleFiltersByAge проверяет разбор осиротевших задач: выборка ограничена возрастом,
// свежая чужая задача в неё не попадает, а текст причины тот же, что и при остановке.
func TestInterruptStaleFiltersByAge(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	older := time.Now().Add(-2 * time.Hour)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(statesOlderThanQuery)).WithArgs(older).
		WillReturnRows(stateRows(taskState{id: taskTestID, status: models.TaskProcessing}))
	mock.ExpectExec(regexp.QuoteMeta(markFailedSQL)).WithArgs(taskTestID, models.ReasonInterrupted, models.TaskProcessing).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskProcessing, models.TaskFailed, models.ReasonInterrupted).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	moved, err := repo.InterruptStale(context.Background(), older, models.ReasonInterrupted)

	require.NoError(t, err)
	assert.Equal(t, 1, moved)
	require.NoError(t, mock.ExpectationsWereMet())
}
