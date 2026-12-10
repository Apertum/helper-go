package pipeline

import (
	"context"
	"database/sql"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/llm"
	"helper-go/internal/models"
	"helper-go/internal/repository"
	"helper-go/internal/speech"
)

// Проверка 6.1 спеки concurrency-verification: лимит параллелизма держится на живой очереди.
// Исполнителей меньше задач: в очередь ставится на две задачи больше, чем воркеров. Верхняя граница
// восстанавливается по интервалам переходов в task_status_events (захват → терминальный статус),
// вспомогательно работает ограниченный опросчик числа задач в рабочем статусе. Параллельность больше
// одной обязана быть зафиксирована, иначе проверка вырождается в последовательную.
func TestRealDatabaseParallelismCeilingFollowsWorkers(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings, tasks := repository.NewMeetings(db), repository.NewTasks(db)

	const workers = 2

	taskIDs := make([]string, 0, workers+2)

	for range workers + 2 {
		_, task := dbIntake(t, ctx, db, meetings)
		taskIDs = append(taskIDs, task.ID)
	}

	pool, err := New(Dependencies{
		Tasks:          tasks,
		Content:        meetings,
		Speech:         speech.New(),
		LLM:            llm.New(),
		SpeechProvider: "mock",
		LLMProvider:    "mock",
		Limits:         Limits{Workers: workers},
	})
	require.NoError(t, err)

	runCtx := t.Context()

	done := make(chan error, 1)

	go func() { done <- pool.Run(runCtx) }()

	sampler := startBusySampler(t, ctx, db)

	var waitErr error

	for _, taskID := range taskIDs {
		waitErr = dbWaitStatus(ctx, db, taskID, models.TaskCompleted)
		//nolint:errorreturn // Причина остаётся в waitErr и проверяется после цикла: break только выходит из ожидания.
		if waitErr != nil {
			break
		}
	}

	observedBusy := sampler.stop()

	require.NoError(t, waitErr, "все заявки обязаны дойти до терминального статуса")
	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, <-done)

	maxBusy := maxConcurrentProcessing(t, ctx, db, taskIDs)

	assert.LessOrEqual(t, maxBusy, workers, "верхняя граница нарушена по истории переходов")
	assert.Greater(t, maxBusy, 1, "параллельная обработка не возникла — проверка ничего не подтверждает")
	assert.LessOrEqual(t, int(observedBusy), workers, "верхняя граница нарушена по опросчику рабочих статусов")
}

// Проверка 6.2 спеки concurrency-verification: две независимые инстанции пула над одной реальной
// очередью. Каждая встреча обработана ровно один раз суммарно двумя пулами: по одной строке
// результата на встречу и одна цепочка переходов на задачу — второй захват дал бы повторный переход
// в обработку. Что второй поллер не ждёт и не перехватывает занятую задачу («FOR UPDATE SKIP LOCKED»
// настоящим ожиданием занятости) подтверждено отдельной проверкой уровня репозитория
// TestConcurrentClaimSkipsLockedTask в internal/repository.
func TestRealDatabaseTwoPoolsProcessEachTaskOnce(t *testing.T) {
	t.Parallel()

	dsn := dbTestDSN(t)
	db := dbConnect(t, dsn)

	ctx := context.Background()
	meetings := repository.NewMeetings(db)

	const meetingsCount = 6

	type queued struct {
		meetingID string
		taskID    string
	}

	items := make([]queued, 0, meetingsCount)

	for range meetingsCount {
		meeting, task := dbIntake(t, ctx, db, meetings)
		items = append(items, queued{meeting.ID, task.ID})
	}

	pools := make([]*Pool, 0, 2)

	for range 2 {
		pool, err := New(Dependencies{
			Tasks:          repository.NewTasks(db),
			Content:        repository.NewMeetings(db),
			Speech:         speech.New(),
			LLM:            llm.New(),
			SpeechProvider: "mock",
			LLMProvider:    "mock",
			Limits:         Limits{Workers: 2},
		})
		require.NoError(t, err)

		pools = append(pools, pool)
	}

	runCtx := t.Context()

	dones := make([]chan error, 0, len(pools))

	for _, pool := range pools {
		done := make(chan error, 1)

		go func(p *Pool) { done <- p.Run(runCtx) }(pool)

		dones = append(dones, done)
	}

	var waitErr error

	for _, item := range items {
		if err := dbWaitStatus(ctx, db, item.taskID, models.TaskCompleted); err != nil {
			waitErr = err

			break
		}
	}

	for _, pool := range pools {
		require.NoError(t, pool.Stop(context.Background()))
	}

	for _, done := range dones {
		require.NoError(t, <-done, "остановленные конвейеры завершаются без ошибки")
	}

	require.NoError(t, waitErr, "все встречи обязаны быть обработаны суммарно двумя пулами")

	historyWant := []struct{ from, to string }{
		{"", models.TaskCreated},
		{models.TaskCreated, models.TaskProcessing},
		{models.TaskProcessing, models.TaskTranscribed},
		{models.TaskTranscribed, models.TaskSummarized},
		{models.TaskSummarized, models.TaskCompleted},
	}

	for _, item := range items {
		history := dbEvents(t, db, item.taskID)
		require.Lenf(t, history, len(historyWant), "встреча %s обработана повторно: %+v", item.meetingID, history)

		for i, event := range history {
			assert.Equal(t, historyWant[i].from, event.From)
			assert.Equal(t, historyWant[i].to, event.To)
		}
	}

	for _, table := range []string{"transcripts", "summaries"} {
		var rows int

		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&rows))
		assert.Equalf(t, meetingsCount, rows, "по одной строке результата %s на встречу", table)
	}
}

// busySampler — ограниченный опросчик числа задач в рабочем статусе: он подтверждает границу
// параллелизма наблюдениями поверх восстановленной истории. Останавливается один раз, возвращает
// максимум наблюдений; неудачное обращение к базе считается потерянным наблюдением, опросчик не
// обязан видеть каждый переход.
type busySampler struct {
	stopChan chan struct{}
	done     chan int64
	stopOnce sync.Once
}

func startBusySampler(t *testing.T, ctx context.Context, db *sql.DB) *busySampler {
	t.Helper()

	sampler := &busySampler{stopChan: make(chan struct{}), done: make(chan int64, 1)}

	go func() {
		var peak atomic.Int64

		ticker := time.NewTicker(10 * time.Millisecond)

		defer ticker.Stop()

		for {
			select {
			case <-sampler.stopChan:
				sampler.done <- peak.Load()

				return
			case <-ticker.C:
				var busy int

				sampleCtx, cancel := context.WithTimeout(ctx, dbCallBudget)

				err := db.QueryRowContext(sampleCtx, `
					SELECT count(*) FROM processing_tasks
					 WHERE status IN ($1, $2, $3)`,
					models.TaskProcessing, models.TaskTranscribed, models.TaskSummarized).Scan(&busy)

				cancel()

				if err == nil && int64(busy) > peak.Load() {
					peak.Store(int64(busy))
				}
			}
		}
	}()

	return sampler
}

// stop гасит опросчик и возвращает максимум наблюдений. Повтор вызова безопасен:
// горутина опросчика живёт до остановки, забытый останов виден как зависший тест.
func (s *busySampler) stop() int64 {
	s.stopOnce.Do(func() { close(s.stopChan) })

	return <-s.done
}

// maxConcurrentProcessing восстанавливает максимум одновременно обрабатываемых задач по интервалам
// переходов: начало — запись о захвате, конец — терминальная запись задачи. Пересекающиеся интервалы
// считаются совмещением; окончание ровно в момент начала совпадением не считается.
func maxConcurrentProcessing(t *testing.T, ctx context.Context, db *sql.DB, taskIDs []string) int {
	t.Helper()

	type change struct {
		at    time.Time
		delta int
	}

	changes := make([]change, 0, 2*len(taskIDs))

	for _, taskID := range taskIDs {
		rows, err := db.QueryContext(ctx,
			"SELECT to_status, occurred_at FROM task_status_events WHERE task_id = $1 ORDER BY id", taskID)
		require.NoError(t, err)

		var start time.Time

		var end time.Time

		for rows.Next() {
			var (
				to string
				at time.Time
			)

			require.NoError(t, rows.Scan(&to, &at))

			switch to {
			case models.TaskProcessing:
				start = at
			case models.TaskCompleted, models.TaskFailed:
				end = at
			}
		}

		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Falsef(t, start.IsZero() || end.IsZero(), "задача %s без полного интервала обработки", taskID)

		changes = append(changes, change{at: start, delta: 1}, change{at: end, delta: -1})
	}

	sort.Slice(changes, func(i, j int) bool {
		if changes[i].at.Equal(changes[j].at) {
			return changes[i].delta < changes[j].delta
		}

		return changes[i].at.Before(changes[j].at)
	})

	var current, peak int

	for _, c := range changes {
		current += c.delta

		if current > peak {
			peak = current
		}
	}

	return peak
}
