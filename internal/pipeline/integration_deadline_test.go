package pipeline

import (
	"context"
	"database/sql"
	"sync"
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
)

// Проверки 6.3–6.5 спеки concurrency-verification: лимиты отдельного обращения и ожидание остановки
// на живой базе. Шов Dependencies.Limits даёт миллисекундные бюджеты — продуктовые константы
// (минута на обращение, десять секунд ожидания) проверялись бы минутами. Клиенты здесь обязаны
// уважать отмену контекста: лимит обращения прерывает обращение, а не убивает воркера, поэтому
// «вечный» клиент подтвердил бы лишь порядок освобождения ресурсов при разборе теста.

// hangingSpeech висит до отмены контекста обращения или до явного освобождения.
type hangingSpeech struct{ released chan struct{} }

var _ service.SpeechClient = (*hangingSpeech)(nil)

func (s *hangingSpeech) Transcribe(ctx context.Context, _, _, _ string, _ []byte) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.released:
		return "расшифровка после освобождения", nil
	}
}

// switchableSpeech первые обращения висят до отмены (или освобождения), последующие отвечают сразу:
// так одна проверка показывает и освобождение воркера по лимиту, и работоспособность очереди за ним.
type switchableSpeech struct {
	released  chan struct{}
	mu        sync.Mutex
	afterFail bool
}

var _ service.SpeechClient = (*switchableSpeech)(nil)

func (s *switchableSpeech) Transcribe(ctx context.Context, _, _, _ string, _ []byte) (string, error) {
	s.mu.Lock()
	immediate := s.afterFail
	s.afterFail = true
	s.mu.Unlock()

	if immediate {
		return "расшифровка второго обращения", nil
	}

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.released:
		return "расшифровка после освобождения", nil
	}
}

// slowLLM отвечает не раньше задержки, прерываясь по отмене контекста обращения.
type slowLLM struct{ delay time.Duration }

var _ service.LLMClient = (*slowLLM)(nil)

func (l *slowLLM) Summarize(ctx context.Context, _ string) (string, error) {
	if err := l.wait(ctx); err != nil {
		return "", err
	}

	return "выжимка после задержки", nil
}

func (l *slowLLM) Answer(ctx context.Context, question, _ string) (string, error) {
	if err := l.wait(ctx); err != nil {
		return "", err
	}

	return "ответ " + question, nil
}

func (l *slowLLM) wait(ctx context.Context) error {
	timer := time.NewTimer(l.delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// readTaskRow читает статус и причину отказа задачи новым соединением: пулы и соединения тестового
// прогона закрываются отложенными очистками, поэтому проверку нельзя завязать на них. Строка
// подключения в сообщения не попадает.
func readTaskRow(t *testing.T, dsn, taskID string) (taskStatus, failReason string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), dbCallBudget)
	defer cancel()

	db, err := database.Open(ctx, dsn)
	require.NoErrorf(t, err, "подключение к тестовой базе не удалось")

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	var (
		status string
		reason sql.NullString
	)

	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT status, fail_reason FROM processing_tasks WHERE id = $1", taskID).Scan(&status, &reason))

	return status, reason.String
}

// Зависшее распознавание: лимит обращения освобождает воркера сам, задача отвергнута с различимой
// причиной отказа клиента, очередь за ней разбирается как обычно.
func TestRealDatabaseSpeechCallDeadlineFreesWorker(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings, tasks := repository.NewMeetings(db), repository.NewTasks(db)

	firstMeeting, firstTask := dbIntake(t, ctx, db, meetings)

	hanging := &switchableSpeech{released: make(chan struct{})}
	defer close(hanging.released)

	pool, err := New(Dependencies{
		Tasks:          tasks,
		Content:        meetings,
		Speech:         hanging,
		LLM:            llm.New(),
		SpeechProvider: "stuck",
		LLMProvider:    "mock",
		Limits:         Limits{Workers: 1, SpeechCall: 300 * time.Millisecond, PollInterval: 20 * time.Millisecond},
	})
	require.NoError(t, err)

	runCtx := t.Context()

	done := make(chan error, 1)

	go func() { done <- pool.Run(runCtx) }()

	start := time.Now()

	require.NoErrorf(t, dbWaitStatus(ctx, db, firstTask.ID, models.TaskFailed), "встреча %s", firstMeeting.ID)

	waited := time.Since(start)

	status, reason := readTaskRow(t, dsn, firstTask.ID)
	assert.Equal(t, models.TaskFailed, status)
	assert.Contains(t, reason, "распознавание речи не удалось",
		"в причине отказа обязан читаться отказ внешнего клиента")
	assert.Contains(t, reason, "context deadline exceeded",
		"прерывание по лимиту обязано быть различимо в причине")

	assert.GreaterOrEqual(t, waited, 250*time.Millisecond, "задача не могла отвергнуться раньше лимита обращения")
	assert.Less(t, waited, 20*time.Second, "воркер обязан освободиться по лимиту обращения, а не ждать ответа клиента")

	// Очередь жива: освобождённый воркер берёт следующую задачу и доводит её до конца.
	_, secondTask := dbIntake(t, ctx, db, meetings)
	require.NoError(t, dbWaitStatus(ctx, db, secondTask.ID, models.TaskCompleted), "очередь за зависшей задачей встала")

	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, <-done)
}

// Обращение к ИИ дольше своего лимита: задача отвергнута с различимой причиной клиента, расшифровка
// осталась сохранённой, очередь обрабатывается дальше.
func TestRealDatabaseLLMCallDeadlineInterruptsTask(t *testing.T) {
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
		LLM:            &slowLLM{delay: 30 * time.Second},
		SpeechProvider: "mock",
		LLMProvider:    "slow",
		Limits:         Limits{Workers: 1, LLMCall: 500 * time.Millisecond, PollInterval: 20 * time.Millisecond},
	})
	require.NoError(t, err)

	runCtx := t.Context()

	done := make(chan error, 1)

	go func() { done <- pool.Run(runCtx) }()

	require.NoErrorf(t, dbWaitStatus(ctx, db, task.ID, models.TaskFailed), "встреча %s", meeting.ID)

	status, reason := readTaskRow(t, dsn, task.ID)
	assert.Equal(t, models.TaskFailed, status)
	assert.Contains(t, reason, "выжимка не получена", "в причине отказа обязан читаться отказ ИИ-клиента")
	assert.Contains(t, reason, "context deadline exceeded",
		"прерывание по лимиту обязано быть различимо в причине")

	var saved int

	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT count(*) FROM transcripts WHERE meeting_id = $1", meeting.ID).Scan(&saved))
	assert.Equal(t, 1, saved, "расшифровка обязана остаться сохранённой до отказа выжимки")

	_, nextTask := dbIntake(t, ctx, db, meetings)
	require.NoError(t, dbWaitStatus(ctx, db, nextTask.ID, models.TaskTranscribed),
		"следующая задача обязана разбираться как обычно")

	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, <-done)
}

// Ожидание дозавершения короче разбора: остановка завершается различимым отказом, взятая задача
// переводится в согласованный статус, очередь остаётся пригодной для работы.
func TestRealDatabaseStopDeadlineMovesTasksAndKeepsQueueUsable(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings, tasks := repository.NewMeetings(db), repository.NewTasks(db)

	_, task := dbIntake(t, ctx, db, meetings)

	hanging := &hangingSpeech{released: make(chan struct{})}

	pool, err := New(Dependencies{
		Tasks:          tasks,
		Content:        meetings,
		Speech:         hanging,
		LLM:            llm.New(),
		SpeechProvider: "stuck",
		LLMProvider:    "mock",
		Limits:         Limits{Workers: 1, Drain: 200 * time.Millisecond, PollInterval: 20 * time.Millisecond},
	})
	require.NoError(t, err)

	runCtx := t.Context()

	done := make(chan error, 1)

	go func() { done <- pool.Run(runCtx) }()

	require.NoError(t, dbWaitStatus(ctx, db, task.ID, models.TaskProcessing), "задача не начала обрабатываться")

	stopErr := pool.Stop(context.Background())
	require.ErrorIs(t, stopErr, ErrDrainTimeout, "ожидание короче разбора обязано истечь")

	// Фаза разбора незавершённых приводит задачу к согласованному статусу с указанием прерывания.
	require.NoError(t, pool.Sweep(), "разбор незавершённых задач обязан пройти")

	status, reason := readTaskRow(t, dsn, task.ID)
	assert.Equal(t, models.TaskFailed, status, "взятая задача не может остаться в рабочем статусе")
	assert.Equal(t, models.ReasonInterrupted, reason, "прерывание остановкой называет фаза разбора незавершённых")

	close(hanging.released)
	require.NoError(t, <-done, "освобождённый разбор завершает воркер без ошибки")

	// Очередь пригодна для дальнейшей работы: следующий конвейер над тем же хранилищем берёт задачи.
	follow, err := New(Dependencies{
		Tasks: tasks, Content: meetings, Speech: speech.New(), LLM: llm.New(),
		SpeechProvider: "mock", LLMProvider: "mock",
		Limits: Limits{Workers: 1, PollInterval: 20 * time.Millisecond},
	})
	require.NoError(t, err)

	poolCtx := t.Context()

	poolDone := make(chan error, 1)

	go func() { poolDone <- follow.Run(poolCtx) }()

	_, nextTask := dbIntake(t, ctx, db, meetings)
	require.NoError(t, dbWaitStatus(ctx, db, nextTask.ID, models.TaskCompleted),
		"после остановки с истёкшим ожиданием очередь обязана остаться рабочей")

	require.NoError(t, follow.Stop(context.Background()))
	require.NoError(t, <-poolDone)
}
