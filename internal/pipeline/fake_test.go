package pipeline

import (
	"context"
	"errors"
	"maps"
	"runtime"
	"strings"
	"sync"
	"time"

	"helper-go/internal/models"
)

// Тестовые ошибки: по ним проверка отличает подложенный сбой от настоящей неудачи.
var (
	errWriteFailed        = errors.New("запись результата не удалась")
	errStatusBroken       = errors.New("задача в непредвиденном статусе")
	errStorageUnavailable = errors.New("хранилище недоступно")
)

// fakeTask — состояние задачи в памяти теста вместе с моментом последнего перехода: возраст нужен для
// проверки разбора осиротевших задач.
type fakeTask struct {
	meetingID string
	status    string
	updatedAt time.Time
}

// fakeStore — очередь и хранилище результатов в памяти. Переходы повторяют условные обновления
// репозитория (только из ожидаемого предыдущего статуса), а каждое действие сначала смотрит на контекст
// — как настоящий драйвер базы. Иначе проверка записи отказов после отмены ничего не проверяла бы.
type fakeStore struct {
	mu       sync.Mutex
	tasks    map[string]*fakeTask
	order    []string
	calls    []string
	failures map[string]string
	sweeps   [][]string
	stale    []time.Time

	claimErr error
	saveErr  error
	failErr  error

	sweepCalls     int
	sweepCtxErr    error
	sweepHasTarget bool

	completed chan string
}

func newFakeStore(meetings map[string]string, order []string) *fakeStore {
	store := &fakeStore{
		tasks:     make(map[string]*fakeTask, len(meetings)),
		order:     append([]string(nil), order...),
		failures:  make(map[string]string),
		completed: make(chan string, len(meetings)),
	}

	for id, meetingID := range meetings {
		store.tasks[id] = &fakeTask{meetingID: meetingID, status: models.TaskCreated, updatedAt: time.Now()}
	}

	return store
}

func (s *fakeStore) ClaimNext(ctx context.Context) (models.ProcessingTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return models.ProcessingTask{}, false, err
	}

	if s.claimErr != nil {
		return models.ProcessingTask{}, false, s.claimErr
	}

	for index, id := range s.order {
		if s.tasks[id].status != models.TaskCreated {
			continue
		}

		s.order = append(s.order[:index], s.order[index+1:]...)
		s.tasks[id].status = models.TaskProcessing
		s.calls = append(s.calls, "claim:"+id)

		return models.ProcessingTask{ID: id, MeetingID: s.tasks[id].meetingID, Status: models.TaskProcessing}, true, nil
	}

	return models.ProcessingTask{}, false, nil
}

func (s *fakeStore) SaveTranscript(ctx context.Context, taskID, _, body, provider string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	if s.saveErr != nil {
		return s.saveErr
	}

	return s.move(taskID, models.TaskProcessing, models.TaskTranscribed, "transcript:"+body+":"+provider)
}

func (s *fakeStore) SaveSummary(ctx context.Context, taskID, _, body, provider string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	if s.saveErr != nil {
		return s.saveErr
	}

	return s.move(taskID, models.TaskTranscribed, models.TaskSummarized, "summary:"+body+":"+provider)
}

func (s *fakeStore) Complete(ctx context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	if s.saveErr != nil {
		return s.saveErr
	}

	if err := s.move(taskID, models.TaskSummarized, models.TaskCompleted, "complete:"+taskID); err != nil {
		return err
	}

	select {
	case s.completed <- taskID:
	default:
	}

	return nil
}

func (s *fakeStore) MarkFailed(ctx context.Context, taskID, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	if s.failErr != nil {
		return s.failErr
	}

	task, found := s.tasks[taskID]
	if !found || !working(task.status) {
		return errStatusBroken
	}

	task.status = models.TaskFailed
	task.updatedAt = time.Now()
	s.failures[taskID] = reason
	s.calls = append(s.calls, "failed:"+taskID)

	return nil
}

func (s *fakeStore) MarkInterrupted(ctx context.Context, ids []string, reason string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sweeps = append(s.sweeps, append([]string(nil), ids...))
	s.sweepCalls++
	s.sweepCtxErr = ctx.Err()
	_, s.sweepHasTarget = ctx.Deadline()

	if s.failErr != nil {
		return 0, s.failErr
	}

	moved := 0

	for _, id := range ids {
		task, found := s.tasks[id]
		if !found || !working(task.status) {
			continue
		}

		task.status = models.TaskFailed
		task.updatedAt = time.Now()
		s.failures[id] = reason
		moved++
	}

	return moved, nil
}

func (s *fakeStore) InterruptStale(ctx context.Context, olderThan time.Time, reason string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	s.stale = append(s.stale, olderThan)

	if s.failErr != nil {
		return 0, s.failErr
	}

	moved := 0

	for id, task := range s.tasks {
		if !working(task.status) || !task.updatedAt.Before(olderThan) {
			continue
		}

		task.status = models.TaskFailed
		s.failures[id] = reason
		moved++
	}

	return moved, nil
}

// move выполняет переход только из ожидаемого предыдущего статуса — как условное обновление в базе.
func (s *fakeStore) move(taskID, from, to, call string) error {
	task, found := s.tasks[taskID]
	if !found || task.status != from {
		return errStatusBroken
	}

	task.status = to
	task.updatedAt = time.Now()

	s.calls = append(s.calls, call)

	return nil
}

// status возвращает состояние задачи.
func (s *fakeStore) status(taskID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.tasks[taskID].status
}

// snapshot копирует состояния задач для сравнения наборов.
func (s *fakeStore) snapshot() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	states := make(map[string]string, len(s.tasks))
	for id, task := range s.tasks {
		states[id] = task.status
	}

	return states
}

// callLog возвращает журнал обращений.
func (s *fakeStore) callLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.calls...)
}

// failReason возвращает причину отказа задачи и признак, что она была записана: отсутствие
// причины отличается от пустой причины.
func (s *fakeStore) failReason(taskID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	reason, recorded := s.failures[taskID]

	return reason, recorded
}

// failLog возвращает тексты причин отказа по идентификаторам задач.
func (s *fakeStore) failLog() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	copyFailures := make(map[string]string, len(s.failures))
	maps.Copy(copyFailures, s.failures)

	return copyFailures
}

// sweepLog возвращает перечни идентификаторов, переданные на разбор незавершённых.
func (s *fakeStore) sweepLog() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([][]string(nil), s.sweeps...)
}

// sweepState возвращает число вызовов разбора и свойства переданного ему контекста.
func (s *fakeStore) sweepState() (int, error, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.sweepCalls, s.sweepCtxErr, s.sweepHasTarget
}

// staleLog возвращает пороги возраста, переданные на разбор осиротевших задач.
func (s *fakeStore) staleLog() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]time.Time(nil), s.stale...)
}

// age обновляет момент последнего перехода задачи: так в тесте появляется осиротевшая задача.
func (s *fakeStore) age(taskID string, moment time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.tasks[taskID].updatedAt = moment
}

// setStatus задаёт состояние задачи напрямую: тесту нужно застать хранилище в середине обработки.
func (s *fakeStore) setStatus(taskID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.tasks[taskID].status = status
	s.tasks[taskID].updatedAt = time.Now()
}

// working — рабочий статус: из него возможен переход в отказ.
func working(status string) bool {
	switch status {
	case models.TaskProcessing, models.TaskTranscribed, models.TaskSummarized:
		return true
	default:
		return false
	}
}

// traffic считает одновременные обращения к клиентам; gate удерживает обращение до разрешения или отмены.
// callers — номера горутин, из которых обращения приходили: по ним проверка видит, что воркеров ровно
// лимит. Общий runtime.NumGoroutine для этого не годится: параллельные тесты добавляют в процесс
// собственные горутины.
type traffic struct {
	mu       sync.Mutex
	inFlight int
	maxSeen  int
	gate     chan struct{}
	callers  map[int]struct{}
}

func (t *traffic) enter(ctx context.Context) error {
	t.mu.Lock()

	if t.callers == nil {
		t.callers = make(map[int]struct{})
	}

	t.callers[currentGoroutineID()] = struct{}{}

	t.inFlight++
	if t.inFlight > t.maxSeen {
		t.maxSeen = t.inFlight
	}

	release := t.gate
	t.mu.Unlock()

	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			t.leave()

			return ctx.Err()
		}
	}

	return nil
}

// currentGoroutineID — номер текущей горутины из дампа стека, строка вида «goroutine 42 [running]:».
func currentGoroutineID() int {
	var buffer [64]byte

	dump := string(buffer[:runtime.Stack(buffer[:], false)])

	tail, found := strings.CutPrefix(dump, "goroutine ")
	if !found {
		return 0
	}

	digits, _, _ := strings.Cut(tail, " ")

	var identifier int

	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			break
		}

		identifier = identifier*10 + int(digit-'0')
	}

	return identifier
}

func (t *traffic) leave() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.inFlight--
}

// peak возвращает наибольшее число одновременно активных обращений.
func (t *traffic) peak() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.maxSeen
}

// callerCount возвращает число разных горутин, из которых шли обращения.
func (t *traffic) callerCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return len(t.callers)
}

// active возвращает число обращений в работе прямо сейчас.
func (t *traffic) active() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.inFlight
}

// fakeSpeech — распознавание с подложным поведением: удержанием, ошибкой и записью полученного срока.
type fakeSpeech struct {
	traffic *traffic
	text    string
	err     error

	mu       sync.Mutex
	calls    []string
	limit    time.Duration
	sawLimit bool
}

func (c *fakeSpeech) Transcribe(ctx context.Context, meetingID, _, _ string, _ []byte) (string, error) {
	c.mu.Lock()
	c.calls = append(c.calls, meetingID)
	c.mu.Unlock()

	if c.err != nil {
		return "", c.err
	}

	if dl, ok := ctx.Deadline(); ok {
		c.mu.Lock()
		c.limit = time.Until(dl)
		c.sawLimit = true
		c.mu.Unlock()
	}

	if err := c.traffic.enter(ctx); err != nil {
		return "", err
	}

	defer c.traffic.leave()

	if c.text != "" {
		return c.text, nil
	}

	return "расшифровка " + meetingID, nil
}

// callCount возвращает число обращений к распознаванию.
func (c *fakeSpeech) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.calls)
}

// observedLimit возвращает срок, который клиент получил вместе с контекстом.
func (c *fakeSpeech) observedLimit() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.limit, c.sawLimit
}

// fakeLLM — текстовая модель с тем же набором подложных поведений.
type fakeLLM struct {
	traffic *traffic
	summary string
	err     error

	mu       sync.Mutex
	calls    []string
	limit    time.Duration
	sawLimit bool
}

func (c *fakeLLM) Summarize(ctx context.Context, transcript string) (string, error) {
	c.mu.Lock()
	c.calls = append(c.calls, transcript)
	c.mu.Unlock()

	if c.err != nil {
		return "", c.err
	}

	if dl, ok := ctx.Deadline(); ok {
		c.mu.Lock()
		c.limit = time.Until(dl)
		c.sawLimit = true
		c.mu.Unlock()
	}

	if err := c.traffic.enter(ctx); err != nil {
		return "", err
	}

	defer c.traffic.leave()

	if c.summary != "" {
		return c.summary, nil
	}

	return "выжимка по " + transcript, nil
}

func (c *fakeLLM) Answer(_ context.Context, question, contextText string) (string, error) {
	return "ответ «" + question + "» по тексту", nil
}

// callCount возвращает число обращений за выжимкой.
func (c *fakeLLM) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.calls)
}

// observedLimit возвращает срок, который клиент получил вместе с контекстом.
func (c *fakeLLM) observedLimit() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.limit, c.sawLimit
}

// fakeContent — содержимое встреч по идентификатору встречи.
type fakeContent struct {
	mu      sync.Mutex
	byMeet  map[string]models.MeetingContent
	log     []string
	readErr error
}

func (c *fakeContent) ContentForMeeting(_ context.Context, meetingID string) (models.MeetingContent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.log = append(c.log, meetingID)

	if c.readErr != nil {
		return models.MeetingContent{}, c.readErr
	}

	content, found := c.byMeet[meetingID]
	if !found {
		return models.MeetingContent{}, errStorageUnavailable
	}

	return content, nil
}

// readCount возвращает число обращений за содержимым.
func (c *fakeContent) readCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.log)
}
