package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

// Проверка 6.3 спеки concurrency-verification: два собранных процесса helper над одной очередью.
// Схема одна и создаётся тестом (общий механизм internal/testdb), порты свободные, процессы
// независимые: pid, конвейеры, пулы соединений. Несколько загруженных встреч обрабатываются
// суммарно ровно один раз: на каждую встречу по одной задаче в `completed`, по одной строке каждого
// результата, одна цепочка переходов без повтора захвата; рабочих статусов не остаётся, очередь
// пуста. Инварианты подтверждены прямыми запросами к базе — база здесь единственный судья,
// ответы HTTP лишь заводят встречи.
//
// Запуск второго процесса после готовности первого: изменения схемы применяет первый, второй
// видит схему готовой — так исключается гонка двух миграций, не относящаяся к проверяемому
// разделу очереди.
func TestBuiltBinaryTwoProcessesShareOneQueue(t *testing.T) {
	t.Parallel()

	dsn := mustTestDatabaseDSN(t)

	binary := mustBuildHelper(t)
	migrations := migrationsDir(t)

	login := fmt.Sprintf("duo-%d", time.Now().UnixNano())
	password := "binary-test-password-1"

	first := startHelperProcess(t, binary, "proc-first", freeAddress(t), dsn, migrations)
	second := startHelperProcess(t, binary, "proc-second", freeAddress(t), dsn, migrations)

	token, err := registerAndLogin(first.baseURL, login, password)
	require.NoError(t, err)

	const meetingsCount = 6

	baseURLs := []string{first.baseURL, second.baseURL}

	taskIDs := make([]string, 0, meetingsCount)

	for i := range meetingsCount {
		_, taskID, uploadErr := uploadMeetingFile(baseURLs[i%len(baseURLs)], token)
		require.NoErrorf(t, uploadErr, "загрузка %d не принята", i)

		taskIDs = append(taskIDs, taskID)
	}

	for i, taskID := range taskIDs {
		require.NoErrorf(t, pollTaskStatus(dsn, taskID, models.TaskCompleted), "задача %d не обработана", i)
	}

	firstLog, firstCode := first.mustFinish(t)
	secondLog, secondCode := second.mustFinish(t)

	assert.Equal(t, 0, firstCode, "штатная остановка первого процесса даёт код 0: %s", firstLog)
	assert.Equal(t, 0, secondCode, "штатная остановка второго процесса даёт код 0: %s", secondLog)

	for _, log := range []string{firstLog, secondLog} {
		assert.NotContains(t, log, password, "пароль в журнал процесса не попадает")
	}

	assertSharedQueueOutcome(t, dsn, login, meetingsCount)

	cleanupRunMeetings(t, dsn, login)
}

// assertSharedQueueOutcome прямыми запросами сверяет инварианты общей очереди этого теста:
// ровно meetingsCount встреч автора, все задачи терминальны и доведены, рабочие статусы пусты,
// результатов по строке на встречу, история переходов — одна полная цепочка на задачу.
func assertSharedQueueOutcome(t *testing.T, dsn, login string, wantMeetings int) {
	t.Helper()

	db := openTestDBOrFail(t, dsn)
	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var owner string

	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM users WHERE login = $1", login).Scan(&owner))

	countScopes := []struct {
		title, query string
	}{
		{"встреч", "SELECT count(*) FROM meetings WHERE user_id = $1"},
		{"задач", `SELECT count(*) FROM processing_tasks t
			WHERE EXISTS (SELECT 1 FROM meetings m WHERE m.id = t.meeting_id AND m.user_id = $1)`},
		{"расшифровок", `SELECT count(*) FROM transcripts tr
			WHERE EXISTS (SELECT 1 FROM meetings m WHERE m.id = tr.meeting_id AND m.user_id = $1)`},
		{"выжимок", `SELECT count(*) FROM summaries su
			WHERE EXISTS (SELECT 1 FROM meetings m WHERE m.id = su.meeting_id AND m.user_id = $1)`},
	}

	for _, scope := range countScopes {
		var rows int

		require.NoErrorf(t, db.QueryRowContext(ctx, scope.query, owner).Scan(&rows), "счётчик: %s", scope.title)
		assert.Equalf(t, wantMeetings, rows, "%s должно быть ровно столько, сколько загружено", scope.title)
	}

	var active int

	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT count(*) FROM processing_tasks t
		 WHERE t.status IN ('created', 'processing', 'transcribed', 'summarized')
		   AND EXISTS (SELECT 1 FROM meetings m WHERE m.id = t.meeting_id AND m.user_id = $1)`, owner).
		Scan(&active))
	assert.Zero(t, active, "рабочих статусов и задач в очереди быть не должно")

	rows, err := db.QueryContext(ctx, `
		SELECT t.id, t.status FROM processing_tasks t
		 WHERE EXISTS (SELECT 1 FROM meetings m WHERE m.id = t.meeting_id AND m.user_id = $1)`, owner)
	require.NoError(t, err)

	type taskRow struct {
		id     string
		status string
	}

	tasks := make([]taskRow, 0, wantMeetings)

	for rows.Next() {
		var task taskRow
		require.NoError(t, rows.Scan(&task.id, &task.status))

		tasks = append(tasks, task)
	}

	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())

	for _, task := range tasks {
		assert.Equal(t, models.TaskCompleted, task.status, "задача %s не доведена", task.id)

		history := loadStatusEvents(t, dsn, task.id)
		// Ровно пять записей: приём, захват, расшифровка, выжимка, завершение. Шестая означала бы
		// повторный захват той же задачи вторым процессом.
		require.Lenf(t, history, 5, "задача %s обработана повторно: %+v", task.id, history)

		assertStatusChain(t, history, []string{
			models.TaskCreated, models.TaskProcessing, models.TaskTranscribed, models.TaskSummarized, models.TaskCompleted,
		})
	}
}

// helperProcess — запущенный собранный процесс с собственным журналом: тесту нужно держать
// два процесса одновременно, тогда как runHelperWithWork останавливает единственный.
type helperProcess struct {
	baseURL string
	name    string
	cmd     *exec.Cmd
	logPath string
	file    *os.File
	done    chan error

	finished bool
	mu       sync.Mutex
}

// startHelperProcess запускает бинарник, дожидается проверки готовности и регистрирует страховочную
// остановку: даже при падении теста процесс не переживёт теста.
func startHelperProcess(t *testing.T, binary, name, address, dsn, migrations string) *helperProcess {
	t.Helper()

	workDir := filepath.Dir(binary)

	logPath := filepath.Join(workDir, name+".log")

	outFile, err := os.Create(logPath)
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Dir = workDir
	cmd.Env = helperEnv(dsn, address, migrations, signingKey)
	cmd.Stdout = outFile
	cmd.Stderr = outFile

	if startErr := cmd.Start(); startErr != nil {
		mustSkipIfProcessForbidden(t, startErr, "")
	}

	process := &helperProcess{
		baseURL: "http://" + address,
		name:    name,
		cmd:     cmd,
		logPath: logPath,
		file:    outFile,
		done:    make(chan error, 1),
	}

	go func() { process.done <- cmd.Wait() }()

	mustWaitHealthy(t, address, process.done)

	t.Cleanup(func() {
		process.mu.Lock()
		finished := process.finished
		process.mu.Unlock()

		if !finished {
			_ = process.cmd.Process.Kill() //nolint:errdiscarded // Уборка незавершённого процесса, его код возврата не разбирают.
			<-process.done
			_ = process.file.Close() //nolint:errdiscarded // Файл журнала процесса закрывают в уборке.
		}
	})

	return process
}

// finish останавливает процесс сигналом оператора и возвращает журнал с кодом возврата.
func (p *helperProcess) mustFinish(t *testing.T) (journal string, code int) {
	t.Helper()

	require.NoErrorf(t, p.cmd.Process.Signal(syscall.SIGTERM), "сигнал %s не доставлен", p.name)

	var waitErr error

	select {
	case waitErr = <-p.done:
	case <-time.After(shutdownTimeout + 5*time.Second):
		_ = p.cmd.Process.Kill() //nolint:errdiscarded // Процесс убивают по таймауту остановки: он мог завершиться и сам.
		t.Fatalf("%s не завершился после сигнала остановки", p.name)
	}

	require.NoError(t, p.file.Close())

	logged, err := os.ReadFile(p.logPath)
	require.NoError(t, err)

	mustSkipIfProcessForbidden(t, waitErr, string(logged))

	p.mu.Lock()
	p.finished = true
	p.mu.Unlock()

	return string(logged), exitCode(waitErr)
}
