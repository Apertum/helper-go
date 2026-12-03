package repository

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
	"helper-go/internal/testdb"
)

// Проверка 6.9 спеки concurrency-verification и design D7: одновременные повтор и удаление одной
// встречи разрешаются на уровне репозитория. Две горутины над живой базой вызывают RetryForMeeting
// и DeleteForUser одной отказавшей встречи; победитель заранее не фиксируется — проверяется
// согласованность любого допустимого итога:
//
//   - эффективный успех ровно у одной операции: встреча живёт с возвращённой в очередь задачей
//     (повтор успел раньше и удаление не состоялось) либо встреча удалена целиком (удаление
//     победило; повтор либо отказал различимо, либо его эффект снят каскадом вместе со встречей —
//     удалённая задача не считается восстановленной);
//   - при удалении в связанных таблицах не остаётся строк этой встречи;
//   - история переходов не содержит дублей: повтор добавляет ровно один failed → created,
//     а удалённой встречи не остаётся вовсе.
//
// Удаление безусловное (`DELETE ... WHERE id AND user_id` с каскадом схемы), поэтому «ровно одна»
// считается по факту, которым операция осталась в базе, а не по коду ответа. Раунды чередуют, кто
// из участников стартует с задержкой, чтобы повидать оба порядка захвата блокировок. Пара
// «обработка + удаление» покрыта отдельно (TestQueriesDeleteDuringProcessing) и остаётся как есть.
func TestRealDatabaseConcurrentRetryAndDeleteAgree(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	meetings, tasks := NewMeetings(db), NewTasks(db)

	for round := range retryDeleteRounds {
		userID := createUser(t, db, fmt.Sprintf("helper_retry_delete_%d", round))

		_, task := mustIntake(t, ctx, meetings, userID)

		claimed, ok, err := tasks.ClaimNext(ctx)
		require.NoError(t, err)
		require.Truef(t, ok, "раунд %d: задача не выбрана", round)
		require.Equal(t, task.ID, claimed.ID)

		require.NoErrorf(t, tasks.MarkFailed(ctx, claimed.ID, "отказ для проверки согласованности"), "раунд %d", round)

		retried, retryErr, deleteErr := raceRetryAndDelete(ctx, meetings, tasks, task.MeetingID, userID, round)
		require.NoErrorf(t, retryErr, "раунд %d: повтор вернул ошибку хранилища", round)

		if deleteErr != nil {
			require.ErrorIsf(t, deleteErr, ErrMeetingNotFound, "раунд %d: удаление могло отказать только как «не найдено»", round)
		}

		exists, err := rowExists(ctx, db, "meetings", task.MeetingID)
		require.NoError(t, err)

		if exists {
			require.Truef(t, retried, "раунд %d: живая встреча без удачного повтора невозможна", round)

			status, reason := taskStateAfterRace(t, ctx, db, task.ID)
			assert.Equalf(t, models.TaskCreated, status, "раунд %d: повтор обязан вернуть задачу в очередь", round)
			assert.Emptyf(t, reason, "раунд %d: причина отказа очищается", round)

			history := eventsOf(t, db, task.ID)
			last := history[len(history)-1]
			assert.Equal(t, models.TaskFailed, last.From)
			assert.Equal(t, models.TaskCreated, last.To)
			assertNoDuplicateTransitions(t, round, history)
		} else {
			// Итог «удалённая встреча без задач и результатов»: ни одной строки связанной встречи.
			for _, check := range []struct{ table, column string }{
				{"meeting_contents", "meeting_id"},
				{"processing_tasks", "meeting_id"},
				{"transcripts", "meeting_id"},
				{"summaries", "meeting_id"},
			} {
				var rows int

				require.NoErrorf(t, db.QueryRowContext(ctx,
					"SELECT count(*) FROM "+check.table+" WHERE "+check.column+" = $1", task.MeetingID).Scan(&rows),
					"раунд %d: таблица %s не прочитана", round, check.table)
				assert.Zerof(t, rows, "раунд %d: строки удалённой встречи остались в %s", round, check.table)
			}

			var events int

			require.NoError(t, db.QueryRowContext(ctx,
				"SELECT count(*) FROM task_status_events WHERE task_id = $1", task.ID).Scan(&events))
			assert.Zerof(t, events, "раунд %d: история удалённой задачи уцелела", round)
		}

		effectiveRetry := retried && exists
		effectiveDelete := !exists

		require.NotEqualf(t, effectiveRetry, effectiveDelete,
			"раунд %d: эффективный успех обязан быть ровно у одной операции (повтор=%v, удалена=%v)",
			round, effectiveRetry, effectiveDelete)

		cleanupRaceRound(t, ctx, db, userID)
	}
}

// cleanupRaceRound убирает раунд целиком: живая после гонки встреча остаётся в очереди и
// исказила бы выбор очереди следующего раунда.
func cleanupRaceRound(t *testing.T, ctx context.Context, db *sql.DB, userID string) {
	t.Helper()

	_, err := db.ExecContext(ctx, "DELETE FROM meetings WHERE user_id = $1", userID)
	require.NoError(t, err, "раунд не убран")

	if _, cleanupErr := db.ExecContext(ctx, "DELETE FROM users WHERE id = $1", userID); cleanupErr != nil {
		t.Errorf("учётная запись раунда не удалена: %v", cleanupErr)
	}
}

// retryDeleteRounds — число гонок: раунды чередуют задержку участника, поэтому оба порядка
// захвата строк наблюдаются детерминированно, без надежды на случайное переплетение.
const retryDeleteRounds = 8

// retryDeleteJitter — сдвиг старта одного из участников: больше времени одиночного перехода,
// чтобы порядок гарантированно различался между чётным и нечётным раундом.
const retryDeleteJitter = 5 * time.Millisecond

// raceRetryAndDelete запускает повтор и удаление одновременно (с переменной задержкой) и отдаёт
// их результаты.
func raceRetryAndDelete(ctx context.Context, meetings *Meetings, tasks *Tasks, meetingID, userID string, round int) (bool, error, error) {
	var (
		wg        sync.WaitGroup
		retried   bool
		retryErr  error
		deleteErr error
	)

	start := make(chan struct{})

	wg.Add(2)

	go func() {
		defer wg.Done()

		<-start

		if round%2 == 0 {
			time.Sleep(retryDeleteJitter)
		}

		_, retried, retryErr = tasks.RetryForMeeting(ctx, meetingID, userID)
	}()

	go func() {
		defer wg.Done()

		<-start

		if round%2 == 1 {
			time.Sleep(retryDeleteJitter)
		}

		deleteErr = meetings.DeleteForUser(ctx, meetingID, userID)
	}()

	close(start)
	wg.Wait()

	return retried, retryErr, deleteErr
}

// rowExists проверяет наличие строки таблицы по идентификатору.
func rowExists(ctx context.Context, db *sql.DB, table, id string) (bool, error) {
	var exists bool

	//nolint:queryargs // Имя таблицы передаёт код теста литералом, не ввод: подставляется идентификатор объекта.
	err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM "+table+" WHERE id = $1)", id).Scan(&exists)

	return exists, err
}

// taskStateAfterRace читает статус и причину задачи после гонки.
func taskStateAfterRace(t *testing.T, ctx context.Context, db *sql.DB, taskID string) (state, failReason string) {
	t.Helper()

	var (
		status string
		reason sql.NullString
	)

	require.NoErrorf(t, db.QueryRowContext(ctx,
		"SELECT status, fail_reason FROM processing_tasks WHERE id = $1", taskID).Scan(&status, &reason),
		"задача %s после гонки не найдена", taskID)

	return status, reason.String
}

// assertNoDuplicateTransitions требует, чтобы пара (из, в) встретилась в истории один раз:
// гонка не должна оставлять переходов-дублей.
func assertNoDuplicateTransitions(t *testing.T, round int, history []testdb.StatusEvent) {
	t.Helper()

	seen := make(map[[2]string]int, len(history))

	for _, event := range history {
		key := [2]string{event.From, event.To}
		seen[key]++

		assert.LessOrEqualf(t, seen[key], 1, "раунд %d: переход %+v повторяется: %+v", round, key, history)
	}
}
