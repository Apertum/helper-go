package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
	"helper-go/internal/repository"
	"helper-go/internal/service"
)

// Проверка 6.5 спеки concurrency-verification: ограничение разбора одной задачи прерывает обработку,
// если суммарные обращения укладываются в свои лимиты, но не укладываются в срок задачи. Шов
// Limits.Task даёт миллисекундный бюджет; продуктовое ограничение задачи осталось минутой больше
// суммы обращений. Клиенты уважают отмену — прерывание видно по причине отказа.

// pacedSpeech отвечает не раньше паузы и прерывается по отмене контекста обращения. Пауза заведомо
// короче лимита отдельного обращения, но длиннее ограничения задачи: прерывать обязан именно срок
// задачи, а не лимит клиента.
type pacedSpeech struct{ pace time.Duration }

var _ service.SpeechClient = (*pacedSpeech)(nil)

func (p *pacedSpeech) Transcribe(ctx context.Context, _, _, _ string, _ []byte) (string, error) {
	if err := waitContext(ctx, p.pace); err != nil {
		return "", err
	}

	return "расшифровка после паузы", nil
}

// pacedLLM ведёт себя так же на этапе выжимки.
type pacedLLM struct{ pace time.Duration }

var _ service.LLMClient = (*pacedLLM)(nil)

func (l *pacedLLM) Summarize(ctx context.Context, _ string) (string, error) {
	if err := waitContext(ctx, l.pace); err != nil {
		return "", err
	}

	return "выжимка после паузы", nil
}

func (l *pacedLLM) Answer(ctx context.Context, question, _ string) (string, error) {
	if err := waitContext(ctx, l.pace); err != nil {
		return "", err
	}

	return "ответ " + question, nil
}

// waitContext ждёт срок либо отмену контекста.
func waitContext(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Задача не уложилась в общее время работы: обработка прервана с сохранённой причиной, исполнитель
// продолжает брать задачи из очереди. Обращения при этом короче своих лимитов — прерывает именно
// ограничение задачи.
func TestRealDatabaseTaskDeadlineInterruptsProcessing(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings, tasks := repository.NewMeetings(db), repository.NewTasks(db)

	meeting, task := dbIntake(t, ctx, db, meetings)

	pace := 2 * time.Second

	pool, err := New(Dependencies{
		Tasks:          tasks,
		Content:        meetings,
		Speech:         &pacedSpeech{pace: pace},
		LLM:            &pacedLLM{pace: pace},
		SpeechProvider: "paced",
		LLMProvider:    "paced",
		Limits: Limits{
			Workers:      1,
			Task:         2 * time.Second, // короче паузы обращения: прерывает именно срок задачи
			SpeechCall:   30 * time.Second,
			LLMCall:      30 * time.Second,
			PollInterval: 20 * time.Millisecond,
			FailureWrite: 5 * time.Second,
		},
	})
	require.NoError(t, err)

	runCtx := t.Context()

	done := make(chan error, 1)

	go func() { done <- pool.Run(runCtx) }()

	require.NoErrorf(t, dbWaitStatus(ctx, db, task.ID, models.TaskFailed), "встреча %s", meeting.ID)

	status, reason := readTaskRow(t, dsn, task.ID)
	assert.Equal(t, models.TaskFailed, status)
	assert.Contains(t, reason, "context deadline exceeded",
		"прерывание по ограничению задачи обязано быть различимо в причине")

	// Ограничение задачи не сломало исполнителя: следующая задача разобрана штатно тем же воркером.
	_, nextTask := dbIntake(t, ctx, db, meetings)
	require.NoError(t, dbWaitStatus(ctx, db, nextTask.ID, models.TaskFailed),
		"следующая задача обязана быть взятой и обработанной (отказом по тому же ограничению)")

	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, <-done)
}
