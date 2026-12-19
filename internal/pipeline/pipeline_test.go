package pipeline

import (
	"context"
	"errors"
	"sort"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

const (
	speechProviderName = "mock-speech"
	llmProviderName    = "mock-llm"
	testTaskID         = "task-1"
	testMeetingID      = "meeting-1"
	testWaitTimeout    = 5 * time.Second
)

// readyContent — содержимое одной встречи: конвейер читает байты, имя и тип.
func readyContent() *fakeContent {
	return &fakeContent{byMeet: map[string]models.MeetingContent{
		testMeetingID: {MeetingID: testMeetingID, Payload: []byte("audio-bytes"), FileName: "planerka.mp3", ContentType: "audio/mpeg"},
	}}
}

// newTestPool собирает конвейер над обманками.
func newTestPool(store *fakeStore, content *fakeContent, speech *fakeSpeech, model *fakeLLM) *Pool {
	return newTestPoolWith(store, content, speech, model, Defaults())
}

// newTestPoolWith собирает подложный конвейер с указанными лимитами: проверки границ получают
// собственные бюджеты, продуктовые тесты пользуются значениями по умолчанию.
func newTestPoolWith(store *fakeStore, content *fakeContent, speech *fakeSpeech, model *fakeLLM, limits Limits) *Pool {
	pool, err := New(Dependencies{
		Tasks:          store,
		Content:        content,
		Speech:         speech,
		LLM:            model,
		SpeechProvider: speechProviderName,
		LLMProvider:    llmProviderName,
		Limits:         limits,
	})
	if err != nil {
		panic(err)
	}

	return pool
}

// claimedStore создаёт хранилище с задачей, уже забранной в обработку: разбор вызывается именно после
// захвата, а не вместо него.
func claimedStore(t *testing.T) *fakeStore {
	t.Helper()

	store := newFakeStore(map[string]string{testTaskID: testMeetingID}, []string{testTaskID})

	_, found, err := store.ClaimNext(context.Background())
	require.NoError(t, err)
	require.True(t, found)

	return store
}

// waitFor дожидается условия с разумным пределом: падение теста должно объясняться зависшей проверкой,
// а не вечным ожиданием.
func waitFor(t *testing.T, condition func() bool, reason string) {
	t.Helper()

	deadline := time.Now().Add(testWaitTimeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}

		time.Sleep(time.Millisecond)
	}

	t.Fatalf("условие не выполнилось за %s: %s", testWaitTimeout.String(), reason)
}

// TestNewRejectsMissingDependencies проверяет отказ сборки на нулевых зависимостях и пустых именах
// провайдеров: иначе ошибка всплыла бы только при первой обработке.
func TestNewRejectsMissingDependencies(t *testing.T) {
	t.Parallel()

	content, speech, model := readyContent(), &fakeSpeech{}, &fakeLLM{}

	base := Dependencies{Tasks: newFakeStore(nil, nil), Content: content, Speech: speech, LLM: model, SpeechProvider: "a", LLMProvider: "b"}

	for name, breakDependency := range map[string]func(d *Dependencies){
		"без хранилища":        func(d *Dependencies) { d.Tasks = nil },
		"без содержимого":      func(d *Dependencies) { d.Content = nil },
		"без распознавания":    func(d *Dependencies) { d.Speech = nil },
		"без модели":           func(d *Dependencies) { d.LLM = nil },
		"без имени провайдера": func(d *Dependencies) { d.SpeechProvider = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			deps := base
			breakDependency(&deps)

			pool, err := New(deps)

			assert.Nil(t, pool)
			require.Error(t, err)
		})
	}
}

// TestRunProcessesTaskToCompletion проверяет полную цепочку статусов реальной работой пула: задача
// выбирается из очереди и проходит created → processing → transcribed → summarized → completed.
func TestRunProcessesTaskToCompletion(t *testing.T) {
	t.Parallel()

	store := newFakeStore(map[string]string{testTaskID: testMeetingID}, []string{testTaskID})
	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})

	ctx := t.Context()

	runErr := make(chan error, 1)
	go func() { runErr <- pool.Run(ctx) }()

	select {
	case done := <-store.completed:
		assert.Equal(t, testTaskID, done)
	case <-time.After(testWaitTimeout):
		t.Fatal("конвейер не разобрал задачу из очереди")
	}

	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, <-runErr)

	assert.Equal(t, models.TaskCompleted, store.status(testTaskID))

	calls := store.callLog()
	assert.Equal(t, []string{"claim:" + testTaskID, "transcript:расшифровка " + testMeetingID + ":" + speechProviderName,
		"summary:выжимка по расшифровка " + testMeetingID + ":" + llmProviderName, "complete:" + testTaskID}, calls)
}

// TestProcessingOrderAndValues проверяет порядок обращений и записываемые величины: содержимое читается
// один раз, распознавание получает идентификатор встречи, выжимка — расшифровку, провайдеры записываются
// имена из настроек.
func TestProcessingOrderAndValues(t *testing.T) {
	t.Parallel()

	store := claimedStore(t)
	content := readyContent()
	speech, model := &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}}
	pool := newTestPool(store, content, speech, model)

	//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
	_ = pool.processTask(context.Background(), models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})

	assert.Equal(t, 1, content.readCount())
	assert.Equal(t, 1, speech.callCount())
	assert.Equal(t, 1, model.callCount())
	assert.Equal(t, models.TaskCompleted, store.status(testTaskID))
	assert.Contains(t, store.callLog(), "transcript:расшифровка "+testMeetingID+":"+speechProviderName)
	assert.Contains(t, store.callLog(), "summary:выжимка по расшифровка "+testMeetingID+":"+llmProviderName)
}

// TestAnyStepFailureMarksTaskFailed проверяет, что отказ любого шага приводит задачу к отказу с текстом
// причины: воркер не бросает задачу в рабочем статусе.
func TestAnyStepFailureMarksTaskFailed(t *testing.T) {
	t.Parallel()

	const clientFailure = "речевой клиент не ответил"

	for name, prepare := range map[string]func(*fakeStore, *fakeContent, *fakeSpeech, *fakeLLM){
		"распознавание отказало": func(_ *fakeStore, _ *fakeContent, speech *fakeSpeech, _ *fakeLLM) {
			speech.err = errors.New(clientFailure)
		},
		"модель отказала": func(_ *fakeStore, _ *fakeContent, _ *fakeSpeech, model *fakeLLM) {
			model.err = errors.New("текстовая модель недоступна")
		},
		"содержимое не читается": func(_ *fakeStore, content *fakeContent, _ *fakeSpeech, _ *fakeLLM) {
			content.readErr = errStorageUnavailable
		},
		"запись расшифровки не выполнена": func(store *fakeStore, _ *fakeContent, _ *fakeSpeech, _ *fakeLLM) {
			store.saveErr = errWriteFailed
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := claimedStore(t)
			content, speech, model := readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}}
			prepare(store, content, speech, model)

			pool := newTestPool(store, content, speech, model)

			//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
			_ = pool.processTask(context.Background(), models.ProcessingTask{ID: testTaskID,
				MeetingID: testMeetingID, Status: models.TaskProcessing})

			assert.Equal(t, models.TaskFailed, store.status(testTaskID), "задача обязана уйти в отказ")

			reason, recorded := store.failReason(testTaskID)
			require.True(t, recorded, "причина отказа обязана быть записана")
			assert.NotEmpty(t, reason)
		})
	}
}

// TestRefusalTextKeepsClientCause проверяет, что текст причины сохраняет причину клиента: по нему
// человек разбирает отказ через запрос к таблице задач.
func TestRefusalTextKeepsClientCause(t *testing.T) {
	t.Parallel()

	const clientFailure = "речевой клиент не ответил"

	store := claimedStore(t)
	speech := &fakeSpeech{traffic: &traffic{}, err: errors.New(clientFailure)}
	pool := newTestPool(store, readyContent(), speech, &fakeLLM{traffic: &traffic{}})

	//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
	_ = pool.processTask(context.Background(), models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})

	reason, recorded := store.failReason(testTaskID)
	require.True(t, recorded, "причина отказа обязана быть записана")

	assert.Contains(t, reason, clientFailure)
	assert.Contains(t, reason, "распознавание речи не удалось")
}

// TestStorageUnavailableDuringRefusalKeepsStateVerifiable проверяет ветку, где отказ записать нечем: база
// недоступна и для записи результата, и для записи отказа. Задача остаётся в рабочем статусе — это
// оговорённое поведение, и оно должно быть видно в журнале, а не потеряно молча.
func TestStorageUnavailableDuringRefusalKeepsStateVerifiable(t *testing.T) {
	t.Parallel()

	store := claimedStore(t)
	store.saveErr = errStorageUnavailable
	store.failErr = errStorageUnavailable

	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})
	//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
	_ = pool.processTask(context.Background(), models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})

	assert.Equal(t, models.TaskProcessing, store.status(testTaskID))
	assert.Empty(t, store.failLog())
	assert.Contains(t, journal.about(testTaskID), eventTaskStateFailed)
}

// TestConcurrencyIsLimitedToWorkers проверяет лимит параллелизма: при десяти задачах в очереди больше
// pipelineWorkers одновременных обращений к клиенту не бывает, а горутин конвейера не становится больше
// вместе с числом задач.
func TestConcurrencyIsLimitedToWorkers(t *testing.T) {
	t.Parallel()

	const totalTasks = 10

	meetings := make(map[string]string, totalTasks)
	order := make([]string, 0, totalTasks)

	for index := range totalTasks {
		id := "task-" + string(rune('a'+index))
		meetings[id] = "meeting-" + id
		order = append(order, id)
	}

	store := newFakeStore(meetings, order)

	content := readyContent()
	for id := range meetings {
		content.byMeet["meeting-"+id] = models.MeetingContent{MeetingID: "meeting-" + id, Payload: []byte("bytes")}
	}

	gate := make(chan struct{})
	shared := &traffic{gate: gate}
	pool := newTestPool(store, content, &fakeSpeech{traffic: shared}, &fakeLLM{traffic: shared})

	ctx := t.Context()

	runErr := make(chan error, 1)
	go func() { runErr <- pool.Run(ctx) }()

	waitFor(t, func() bool { return shared.active() == defaultWorkers }, "воркеры не вышли на лимит одновременных обращений")

	assert.Equal(t, defaultWorkers, shared.peak(), "одновременных обращений обязано быть ровно лимит")
	// Мера привязана к этому пулу: общий runtime.NumGoroutine параллельные тесты сделать достоверной
	// не могут — в процессе одновременно работают горутины соседних проверок.
	assert.Equal(t, defaultWorkers, shared.callerCount(),
		"обращения к клиентам обязаны идти из горутин воркеров, а не из отдельной горутины на задачу")

	close(gate)

	completed := make(map[string]bool, totalTasks)

	for range totalTasks {
		select {
		case id := <-store.completed:
			completed[id] = true
		case <-time.After(testWaitTimeout):
			t.Fatalf("разобрано %d задач из %d", len(completed), totalTasks)
		}
	}

	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, <-runErr)

	assert.Len(t, completed, totalTasks)
	assert.LessOrEqual(t, shared.peak(), defaultWorkers)

	for _, status := range store.snapshot() {
		assert.Equal(t, models.TaskCompleted, status)
	}
}

// TestLimitsZeroMeansProductConstants проверяет сценарий спеки: конвейер, собранный без явных
// лимитов, работает продуктовыми значениями — теми же константами; новых переменных окружения или
// флагов прогон не требует.
func TestLimitsZeroMeansProductConstants(t *testing.T) {
	t.Parallel()

	store := claimedStore(t)

	pool := newTestPoolWith(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}}, Limits{})

	assert.Equal(t, defaultWorkers, pool.deps.Limits.Workers)
	assert.Equal(t, defaultPollInterval, pool.deps.Limits.PollInterval)
	assert.Equal(t, defaultTaskTimeout, pool.deps.Limits.Task)
	assert.Equal(t, defaultSpeechCallTimeout, pool.deps.Limits.SpeechCall)
	assert.Equal(t, defaultLLMCallTimeout, pool.deps.Limits.LLMCall)
	assert.Equal(t, defaultDrainTimeout, pool.deps.Limits.Drain)
	assert.Equal(t, defaultSweepTimeout, pool.deps.Limits.Sweep)
	assert.Equal(t, defaultFailureWriteTimeout, pool.deps.Limits.FailureWrite)
	assert.Equal(t, defaultStaleAge, pool.deps.Limits.StaleAge)
}

// TestExternalCallsHaveOwnLimits проверяет, что каждое обращение к внешнему клиенту ограничено своим
// временем и что этот предел не больше срока самой задачи.
func TestExternalCallsHaveOwnLimits(t *testing.T) {
	t.Parallel()

	store := claimedStore(t)
	speech, model := &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}}

	pool := newTestPool(store, readyContent(), speech, model)

	//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
	_ = pool.processTask(context.Background(), models.ProcessingTask{ID: testTaskID,
		MeetingID: testMeetingID, Status: models.TaskProcessing})

	speechLimit, ok := speech.observedLimit()
	require.True(t, ok, "обращение к распознаванию обязано иметь срок")
	assert.LessOrEqual(t, speechLimit, defaultSpeechCallTimeout)

	modelLimit, ok := model.observedLimit()
	require.True(t, ok, "обращение к модели обязано иметь срок")
	assert.LessOrEqual(t, modelLimit, defaultLLMCallTimeout)
	assert.Less(t, defaultSpeechCallTimeout, defaultTaskTimeout)
	assert.Less(t, defaultLLMCallTimeout, defaultTaskTimeout)
}

// TestTaskDeadlineProducesRefusalWithTimeoutText проверяет превышение времени задачи: зависшее обращение
// не удерживает воркера, задача уходит в отказ с текстом о превышении времени.
//
// Срок задаётся виртуальными часами testing/synctest: реальные миллисекунды тест не тратит, а ожидание
// истечения остаётся точным — гонка «успел/не успел» исключена. Разбор идёт в горутине bubble;
// synctest.Sleep двигает виртуальные часы на срок дедлайна, synctest.Wait — ждёт, пока горутина разбора
// не заблокируется на отмене, и только после этого наружный cancel освобождает захваченный канал: иначе
// отмена родительского контекста раньше записи отказа подменила бы причину «deadline exceeded»
// на «context canceled».
func TestTaskDeadlineProducesRefusalWithTimeoutText(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		defer close(gate)

		store := claimedStore(t)
		pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{gate: gate}}, &fakeLLM{traffic: &traffic{}})

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)

		//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
		go func() {
			_ = pool.processTask(ctx, models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})
		}()

		synctest.Sleep(20 * time.Millisecond)
		synctest.Wait()
		cancel()

		assert.Equal(t, models.TaskFailed, store.status(testTaskID))
		reason, recorded := store.failReason(testTaskID)
		require.True(t, recorded, "причина отказа обязана быть записана")

		assert.Contains(t, reason, "deadline exceeded")
	})
}

// TestCancelledTaskStillWritesRefusal проверяет запись отказа после отмены: задача, прерванная остановкой,
// обязана попасть в отказ, хотя её собственный контекст уже отменён. Запись идёт независимым контекстом.
func TestCancelledTaskStillWritesRefusal(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})

	store := claimedStore(t)
	shared := &traffic{gate: gate}
	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: shared}, &fakeLLM{traffic: shared})

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)

		//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
		_ = pool.processTask(ctx, models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})
	}()

	waitFor(t, func() bool { return shared.active() == 1 }, "обращение к клиенту не началось")

	cancel()

	select {
	case <-done:
	case <-time.After(testWaitTimeout):
		t.Fatal("разбор не завершился после отмены контекста")
	}

	close(gate)

	assert.Equal(t, models.TaskFailed, store.status(testTaskID), "отменённая задача обязана оказаться в отказе")
	reason, recorded := store.failReason(testTaskID)
	require.True(t, recorded, "причина отказа обязана быть записана")

	assert.Contains(t, reason, context.Canceled.Error())
}

// TestInterruptionByShutdownLeavesReasonToSweep проверяет разделение причин: прерванный остановкой разбор
// не записывает отказ сам — причину «остановка процесса» пишет фаза разбора незавершённых задач. Иначе
// та же остановка давала бы текст об отмене вместо текста об остановке, которого требует спека.
func TestInterruptionByShutdownLeavesReasonToSweep(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})

	store := claimedStore(t)
	shared := &traffic{gate: gate}
	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: shared}, &fakeLLM{traffic: shared})
	pool.trackClaim(testTaskID)
	pool.stopping.Store(true)

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)

		//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
		_ = pool.processTask(ctx, models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})
	}()

	waitFor(t, func() bool { return shared.active() == 1 }, "обращение к клиенту не началось")

	cancel()

	select {
	case <-done:
	case <-time.After(testWaitTimeout):
		t.Fatal("разбор не завершился после отмены контекста")
	}

	close(gate)

	assert.Equal(t, models.TaskProcessing, store.status(testTaskID), "воркер не решает причину отказа при остановке")
	assert.Empty(t, store.failLog())

	require.NoError(t, pool.Sweep())

	assert.Equal(t, models.TaskFailed, store.status(testTaskID))
	reason, recorded := store.failReason(testTaskID)
	require.True(t, recorded, "причина отказа обязана быть записана")

	assert.Equal(t, models.ReasonInterrupted, reason)
}

// TestStopWaitsForRunningWork проверяет первую фазу остановки: выбор новых задач прекращается, а
// выполняющийся разбор дожидается завершения и успевает записаться.
func TestStopWaitsForRunningWork(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})

	store := newFakeStore(map[string]string{testTaskID: testMeetingID}, []string{testTaskID})
	shared := &traffic{gate: gate}
	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: shared}, &fakeLLM{traffic: shared})

	ctx := t.Context()

	runErr := make(chan error, 1)
	go func() { runErr <- pool.Run(ctx) }()

	waitFor(t, func() bool { return shared.active() == 1 }, "задача не взята в работу")

	stopped := make(chan error, 1)
	go func() { stopped <- pool.Stop(context.Background()) }()

	select {
	case err := <-stopped:
		t.Fatalf("остановка завершилась до конца выполняющегося разбора: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(gate)

	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(testWaitTimeout):
		t.Fatal("остановка не дождалась завершения разбора")
	}

	require.NoError(t, <-runErr)
	assert.Equal(t, models.TaskCompleted, store.status(testTaskID))

	calls, _, _ := store.sweepState() //nolint:errdiscarded // Второе значение — ошибочный контекст заглушки, здесь оно не нужно.
	assert.Zero(t, calls, "разбор незавершённых не нужен, когда всё завершилось само")
}

// TestStopWithoutRunDoesNothing проверяет остановку незапущенного конвейера: ожидания нет и ошибки нет.
func TestStopWithoutRunDoesNothing(t *testing.T) {
	t.Parallel()

	pool := newTestPool(newFakeStore(nil, nil), readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})

	require.NoError(t, pool.Stop(context.Background()))
	require.NoError(t, pool.Sweep())
}

// TestRunAfterStopDoesNotStart проверяет остановку, пришедшую раньше запуска горутин конвейера: работа
// начаться не должна. Контекст воркеров от сигнала не отменяется, поэтому запущенный после остановки
// конвейер висел бы до конца жизни процесса и оставил бы за собой забранные задачи в рабочем статусе.
func TestRunAfterStopDoesNotStart(t *testing.T) {
	t.Parallel()

	store := newFakeStore(map[string]string{testTaskID: testMeetingID}, []string{testTaskID})
	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})

	require.NoError(t, pool.Stop(context.Background()))

	runErr := make(chan error, 1)

	go func() { runErr <- pool.Run(context.Background()) }()

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(testWaitTimeout):
		t.Fatal("конвейер не завершился, хотя остановка запрошена до запуска")
	}

	assert.Equal(t, models.TaskCreated, store.status(testTaskID), "после остановки задачи в работу не берутся")
	assert.Empty(t, store.callLog())

	require.NoError(t, pool.Sweep())

	calls, _, _ := store.sweepState() //nolint:errdiscarded // Второе значение — ошибочный контекст заглушки, здесь оно не нужно.
	assert.Zero(t, calls, "разбирать незавершённые нечего")
}

// TestSweepMarksOnlyUnfinishedThisProcess проверяет вторую фазу остановки: разбираются ровно забранные
// этим процессом и не завершённые задачи, список идентификаторов точен, контекст записи собственный —
// план остановки к этому моменту уже отменён.
func TestSweepMarksOnlyUnfinishedThisProcess(t *testing.T) {
	t.Parallel()

	store := newFakeStore(map[string]string{
		"task-mine":   "meeting-mine",
		"task-second": "meeting-second",
		"task-done":   "meeting-done",
	}, nil)
	store.setStatus("task-mine", models.TaskTranscribed)
	store.setStatus("task-second", models.TaskProcessing)
	store.setStatus("task-done", models.TaskCompleted)

	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})
	pool.trackClaim("task-mine")
	pool.trackClaim("task-second")
	pool.trackClaim("task-done")
	pool.releaseClaim("task-done")

	require.NoError(t, pool.Sweep())

	ids := store.sweepLog()
	require.Len(t, ids, 1)

	found := append([]string(nil), ids[0]...)
	sort.Strings(found)
	assert.Equal(t, []string{"task-mine", "task-second"}, found)

	calls, ctxErr, hasDeadline := store.sweepState()
	assert.Equal(t, 1, calls)
	require.NoError(t, ctxErr, "контекст разбора не может быть унаследован от истёкшего")
	assert.True(t, hasDeadline, "разбор обязан быть ограничен своим временем")

	failures := store.failLog()
	assert.Equal(t, models.ReasonInterrupted, failures["task-mine"])
	assert.Equal(t, models.ReasonInterrupted, failures["task-second"])
	assert.Equal(t, models.TaskCompleted, store.status("task-done"))

	require.NoError(t, pool.Sweep())

	callsAfter, _, _ := store.sweepState() //nolint:errdiscarded // Второе значение — ошибочный контекст заглушки, здесь оно не нужно.
	assert.Equal(t, 1, callsAfter, "повторный разбор не должен обращаться к базе заново")
}

// TestSweepOrphansUsesAgeThreshold проверяет разбор осиротевших задач: older оказывается в отказе, свежая
// чужая задача не затрагивается, а порог заведомо больше срока задачи — иначе размалывался бы разбор,
// который ещё выполняется.
func TestSweepOrphansUsesAgeThreshold(t *testing.T) {
	t.Parallel()

	store := newFakeStore(map[string]string{"task-stale": "meeting-stale", "task-fresh": "meeting-fresh"}, nil)
	store.setStatus("task-stale", models.TaskProcessing)
	store.setStatus("task-fresh", models.TaskProcessing)
	store.age("task-stale", time.Now().Add(-defaultStaleAge-time.Minute))
	store.age("task-fresh", time.Now())

	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})

	require.NoError(t, pool.SweepOrphans())

	assert.Equal(t, models.TaskFailed, store.status("task-stale"))
	assert.Equal(t, models.TaskProcessing, store.status("task-fresh"), "свежая задача ещё выполняется")
	reason, recorded := store.failReason("task-stale")
	require.True(t, recorded, "причина отказа обязана быть записана")

	assert.Equal(t, models.ReasonInterrupted, reason)

	thresholds := store.staleLog()
	require.Len(t, thresholds, 1)
	assert.True(t, thresholds[0].Before(time.Now().Add(-defaultTaskTimeout)),
		"порог обязан превышать срок задачи, иначе разбираются живые разборы")
}
