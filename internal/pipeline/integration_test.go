package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/database"
	"helper-go/internal/llm"
	"helper-go/internal/models"
	"helper-go/internal/repository"
	"helper-go/internal/service"
	"helper-go/internal/speech"
	"helper-go/internal/testdb"
)

// Интеграционные прогоны конвейера на реальной базе: настоящая очередь из таблицы задач,
// настоящие переходы статусов и mock-клиенты. Схема — через общий механизм internal/testdb:
// без TEST_DATABASE_DSN оба пропускаются. Префикс helper_pipe_ сохранён: таблица задач — она же
// очередь, и общая схема связала бы прогоны через выбираемые задачи.
const pipeSchemaPrefix = "helper_pipe_"

// Ожидание рассчитано на mock-задержки (300 мс и 200 мс) с большим запасом; ожидание остановки
// ограничено drainTimeout конвейера.
const (
	waitWork     = 30 * time.Second
	waitPolling  = 50 * time.Millisecond
	dbCallBudget = 20 * time.Second
)

// Сквозная обработка настоящей очереди: приём встречи репозиториями → работа конвейера
// mock-клиентами → задача в `completed`, расшифровка и выжимка сохранены с именем реализации,
// история переходов полна.
func TestRealDatabaseProcessesTaskToCompletion(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings, tasks := repository.NewMeetings(db), repository.NewTasks(db)
	meeting, task := dbIntake(t, ctx, db, meetings)

	pool, err := New(Dependencies{
		Tasks:          tasks,
		Content:        meetings,
		Speech:         speech.New(),
		LLM:            llm.New(),
		SpeechProvider: "mock",
		LLMProvider:    "mock",
	})
	require.NoError(t, err)

	runCtx := t.Context()

	done := make(chan error, 1)

	go func() { done <- pool.Run(runCtx) }()

	require.NoErrorf(t, dbWaitStatus(ctx, db, task.ID, models.TaskCompleted), "встреча %s, задача %s", meeting.ID, task.ID)

	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, <-done, "конвейер обязан завершиться без ошибки")

	var (
		transcript       string
		transcriptSource string
		summary          string
		summarySource    string
	)

	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT body, provider FROM transcripts WHERE meeting_id = $1", meeting.ID).
		Scan(&transcript, &transcriptSource), "расшифровка не сохранена")
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT body, provider FROM summaries WHERE meeting_id = $1", meeting.ID).
		Scan(&summary, &summarySource), "выжимка не сохранена")

	assert.Equal(t, "mock", transcriptSource)
	assert.Equal(t, "mock", summarySource)
	assert.Contains(t, transcript, meeting.ID, "mock подписывает результат идентификатором встречи")
	assert.Contains(t, transcript, meeting.SourceName)
	assert.NotEmpty(t, summary)
	assert.Less(t, len(summary), len(transcript), "выжимка обязана быть короче расшифровки")

	history := dbEvents(t, db, task.ID)
	want := []struct{ from, to string }{
		{"", models.TaskCreated},
		{models.TaskCreated, models.TaskProcessing},
		{models.TaskProcessing, models.TaskTranscribed},
		{models.TaskTranscribed, models.TaskSummarized},
		{models.TaskSummarized, models.TaskCompleted},
	}

	require.Len(t, history, len(want))

	for i, event := range history {
		assert.Equal(t, want[i].from, event.From)
		assert.Equal(t, want[i].to, event.To)
	}
}

// Остановка во время разбора: ожидание ограничено, поэтому разбор, не уложившийся в него,
// переходит в отказ с текстом об остановке, а не остаётся в рабочем статусе (design D8). Причина
// пишет именно фаза разбора незавершённых задач — воркер при остановке причины не называет.
func TestRealDatabaseStopInterruptsClaimedTask(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings, tasks := repository.NewMeetings(db), repository.NewTasks(db)
	_, task := dbIntake(t, ctx, db, meetings)

	blocker := &blockingSpeech{released: make(chan struct{})}
	defer close(blocker.released)

	pool, err := New(Dependencies{
		Tasks:          tasks,
		Content:        meetings,
		Speech:         blocker,
		LLM:            llm.New(),
		SpeechProvider: "blocker",
		LLMProvider:    "mock",
	})
	require.NoError(t, err)

	runCtx := t.Context()

	done := make(chan error, 1)

	go func() { done <- pool.Run(runCtx) }()

	require.NoError(t, dbWaitStatus(ctx, db, task.ID, models.TaskProcessing), "разбор не начался")

	stopErr := pool.Stop(context.Background())
	require.ErrorIs(t, stopErr, ErrDrainTimeout, "разбор дольше ожидания остановки обязан прервать ожидание")

	require.NoError(t, pool.Sweep(), "разбор незавершённых задач обязан пройти")

	var (
		status string
		reason sql.NullString
	)

	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT status, fail_reason FROM processing_tasks WHERE id = $1", task.ID).Scan(&status, &reason))

	assert.Equal(t, models.TaskFailed, status, "прерванная остановкой задача не может остаться в рабочем статусе")
	assert.Equal(t, models.ReasonInterrupted, reason.String, "причину задаче называет фаза разбора незавершённых задач")

	history := dbEvents(t, db, task.ID)
	last := history[len(history)-1]
	assert.Equal(t, models.TaskProcessing, last.From)
	assert.Equal(t, models.TaskFailed, last.To)
	assert.Equal(t, models.ReasonInterrupted, last.Reason)

	require.NoError(t, <-done, "освобождённый разбор завершает воркер без ошибки")
}

// blockingSpeech — распознавание, которое отвечает только по освобождении или отмене: так
// проверяется поведение остановки на разборе, который не уложился в ожидание.
type blockingSpeech struct{ released chan struct{} }

var _ service.SpeechClient = (*blockingSpeech)(nil)

func (b *blockingSpeech) Transcribe(ctx context.Context, meetingID, _, _ string, payload []byte) (string, error) {
	if len(payload) == 0 {
		return "", fmt.Errorf("распознавание встречи %s: %w", meetingID, speech.ErrEmptyContent)
	}

	select {
	case <-b.released:
		return "расшифровка после освобождения", nil
	case <-ctx.Done():
		return "", fmt.Errorf("распознавание встречи %s: %w", meetingID, ctx.Err())
	}
}

// dbTestDSN возвращает строку подключения к схеме прогона с применёнными изменениями схемы;
// без переменной тест пропускается. Строка подключения в сообщения не попадает.
func dbTestDSN(t *testing.T) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	handle, err := testdb.Prepare(ctx, pipeSchemaPrefix)
	if errors.Is(err, testdb.ErrNoDSN) {
		t.Skipf("%s не задана: тест требует доступный PostgreSQL", testdb.EnvDSN)
	}

	require.NoError(t, err, "подготовка тестовой схемы не удалась")

	t.Logf("тестовая схема: %s", handle.Schema())

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()

		if finishErr := handle.Finish(cctx); finishErr != nil {
			t.Errorf("уборка схемы %s не выполнена: %v", handle.Schema(), finishErr)
		}
	})

	require.NoError(t, handle.Migrate(ctx), "изменения схемы не применены")

	return handle.DSN()
}

// dbConnect открывает пул соединений прогона и закрывает его по завершении.
func dbConnect(t *testing.T, dsn string) *sql.DB {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), dbCallBudget)
	defer cancel()

	db, err := database.Open(ctx, dsn)
	require.NoErrorf(t, err, "подключение к тестовой базе (%s) не удалось", database.RedactDSN(dsn))

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return db
}

// dbIntake заводит учётную запись, встречу с содержимым и задачу обработки.
func dbIntake(t *testing.T, ctx context.Context, db *sql.DB, meetings *repository.Meetings) (models.Meeting, models.ProcessingTask) {
	t.Helper()

	var userID string

	require.NoError(t, db.QueryRowContext(ctx, `
		INSERT INTO users (login, password_hash) VALUES ($1, $2) RETURNING id`,
		fmt.Sprintf("helper_pipe_%d", time.Now().UnixNano()), testdb.DummyPasswordHash()).Scan(&userID),
		"учётная запись встречи не создана")

	meeting, task, err := meetings.CreateWithContentAndTask(ctx, userID, "встреча.mp3", "audio/mpeg", []byte("байты записи встречи"))
	require.NoError(t, err)

	return meeting, task
}

// dbWaitStatus ждёт указанного статуса задачи, отказывая заранее, если задача отвергнута.
func dbWaitStatus(ctx context.Context, db *sql.DB, taskID, want string) error {
	deadline := time.Now().Add(waitWork)

	for time.Now().Before(deadline) {
		var status string

		queryCtx, cancel := context.WithTimeout(ctx, dbCallBudget)

		err := db.QueryRowContext(queryCtx, "SELECT status FROM processing_tasks WHERE id = $1", taskID).Scan(&status)

		cancel()

		if err != nil {
			return fmt.Errorf("состояние задачи не прочитано: %w", err)
		}

		switch status {
		case want:
			return nil
		case models.TaskFailed:
			return fmt.Errorf("задача отвергнута раньше ожидаемого статуса %s", want)
		}

		time.Sleep(waitPolling)
	}

	return fmt.Errorf("задача не перешла в %s за %s", want, waitWork.String())
}

// dbEvents читает историю переходов задачи в порядке вставки общим механизмом.
func dbEvents(t *testing.T, db *sql.DB, taskID string) []testdb.StatusEvent {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), dbCallBudget)
	defer cancel()

	events, err := testdb.EventsOf(ctx, db, taskID)
	require.NoError(t, err)
	require.NotEmpty(t, events, "история переходов пуста")

	return events
}
