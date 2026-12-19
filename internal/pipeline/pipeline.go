// Package pipeline выполняет фоновую обработку встреч: выбирает задачи из очереди в таблице задач,
// обращается к внешним клиентам и записывает результаты со сменой статуса. Горутин на задачу не
// заводится — воркеров ровно pipelineWorkers, каждый берёт следующую задачу после текущей (§13 intent.md).
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"

	"helper-go/internal/models"
	"helper-go/internal/service"
)

// Значения по умолчанию заданы кодом и настройками сервиса не меняются (решение владельца, design D4).
// Число воркеров сверено с лимитом пула соединений (maxOpenConns = 25 в internal/database/open.go):
// каждый воркер занимает не более одного соединения. Имена default* подчёркивают роль: исполнитель
// берёт значения из Limits, нули которого заполняются этими константами.
const (
	defaultWorkers = 4

	// defaultPollInterval — пауза поллера при пустой очереди; частичный индекс делает пустую выборку
	// дешёвой.
	defaultPollInterval = 2 * time.Second

	// defaultTaskTimeout ограничивает разбор одной задачи целиком и заведомо больше суммы вызовов
	// клиентов.
	defaultTaskTimeout = 5 * time.Minute

	// Ограничения отдельных обращений: зависший клиент не удерживает воркера до конца срока задачи.
	defaultSpeechCallTimeout = time.Minute
	defaultLLMCallTimeout    = time.Minute

	// defaultDrainTimeout — сколько остановка ждёт выполняющиеся разборы, defaultSweepTimeout — бюджет
	// самого разбора незавершённых задач. Худшее время остановки — shutdownTimeout + sweep: ожидание
	// разборов берётся из остатка общего бюджета остановки и дополнительно ограничено ожиданием
	// дозавершения, а разбор незавершённых идёт собственным контекстом.
	defaultDrainTimeout = 10 * time.Second
	defaultSweepTimeout = 5 * time.Second

	// defaultFailureWriteTimeout ограничивает запись отказа, когда контекст задачи уже отменён: запись
	// идёт отдельно отменённого контекста, но висеть неопределённо не может.
	defaultFailureWriteTimeout = 5 * time.Second

	// defaultStaleAge — возраст задачи в рабочем статусе, после которого она считается осиротевшей.
	// Больше ограничения задачи, чтобы не прерывать разбор, который ещё выполняется.
	defaultStaleAge = 15 * time.Minute
)

// Limits — ограничения исполнения одного конвейера. Настройки сервиса их не задают: продуктовые
// значения остаются константами пакета, а проверки получают собственные бюджеты — иначе конкурентное
// поведение (одновременность, дедлайны, исход остановки) подтвердить было бы нельзя (design D4).
// Нулевое поле означает значение по умолчанию.
type Limits struct {
	// Workers — число воркеров.
	Workers int
	// PollInterval — пауза поллера при пустой очереди.
	PollInterval time.Duration
	// Task — ограничение разбора одной задачи целиком.
	Task time.Duration
	// SpeechCall и LLMCall — ограничения отдельных обращений к клиентам.
	SpeechCall time.Duration
	LLMCall    time.Duration
	// Drain — ожидание дозавершения взятых задач при остановке, Sweep — бюджет разбора незавершённых.
	Drain time.Duration
	Sweep time.Duration
	// FailureWrite — запись отказа после отмены контекста задачи.
	FailureWrite time.Duration
	// StaleAge — возраст задачи в рабочем статусе, после которого она считается осиротевшей.
	StaleAge time.Duration
}

// Defaults возвращают продуктовые ограничения — те же значения, что действовали до появления шва.
func Defaults() Limits {
	return Limits{
		Workers:      defaultWorkers,
		PollInterval: defaultPollInterval,
		Task:         defaultTaskTimeout,
		SpeechCall:   defaultSpeechCallTimeout,
		LLMCall:      defaultLLMCallTimeout,
		Drain:        defaultDrainTimeout,
		Sweep:        defaultSweepTimeout,
		FailureWrite: defaultFailureWriteTimeout,
		StaleAge:     defaultStaleAge,
	}
}

// withDefaults заполняет нулевые поля значениями по умолчанию; заданные поля сохраняются.
func (l Limits) withDefaults() Limits {
	resolved := Defaults()

	if l.Workers > 0 {
		resolved.Workers = l.Workers
	}

	for _, pair := range []struct {
		dst *time.Duration
		src time.Duration
	}{
		{src: l.PollInterval, dst: &resolved.PollInterval},
		{src: l.Task, dst: &resolved.Task},
		{src: l.SpeechCall, dst: &resolved.SpeechCall},
		{src: l.LLMCall, dst: &resolved.LLMCall},
		{src: l.Drain, dst: &resolved.Drain},
		{src: l.Sweep, dst: &resolved.Sweep},
		{src: l.FailureWrite, dst: &resolved.FailureWrite},
		{src: l.StaleAge, dst: &resolved.StaleAge},
	} {
		if pair.src > 0 {
			*pair.dst = pair.src
		}
	}

	return resolved
}

// ErrDrainTimeout — выполнение фоновых работ не уложилось в время ожидания остановки. Состояние при этом
// согласованное: незавершённые задачи переводятся в отказ следующим шагом остановки.
var ErrDrainTimeout = errors.New("фоновые работы не завершились за отведённое время ожидания")

// Ошибки сборки конвейера: отсутствующая зависимость заметна при создании пула, а не в середине
// обработки первой задачи.
var (
	errNoTasks     = errors.New("конвейер: нужно хранилище задач")
	errNoContent   = errors.New("конвейер: нужно чтение содержимого встреч")
	errNoSpeech    = errors.New("конвейер: нужен речевой клиент")
	errNoLLM       = errors.New("конвейер: нужна текстовая модель")
	errNoProviders = errors.New("конвейер: нужны имена провайдеров клиентов")
)

// TaskStore — то, что конвейеру нужно от хранилища задач: выбор следующей задачи, переходы вместе с
// результатом и разбор незавершённых. Интерфейс объявлен у потребителя, реализация — repository.Tasks.
type TaskStore interface {
	ClaimNext(ctx context.Context) (models.ProcessingTask, bool, error)
	SaveTranscript(ctx context.Context, taskID, meetingID, body, provider string) error
	SaveSummary(ctx context.Context, taskID, meetingID, body, provider string) error
	Complete(ctx context.Context, taskID string) error
	MarkFailed(ctx context.Context, taskID, reason string) error
	MarkInterrupted(ctx context.Context, ids []string, reason string) (int, error)
	InterruptStale(ctx context.Context, olderThan time.Time, reason string) (int, error)
}

// ContentReader — чтение принятого содержимого встречи для распознавания.
type ContentReader interface {
	ContentForMeeting(ctx context.Context, meetingID string) (models.MeetingContent, error)
}

// Dependencies — зависимости конвейера. Имена провайдеров передаются значениями настроек: они попадают
// в поле provider записей, а реализация клиентов конвейеру не известна. Нулевой Limits означает
// продуктовые значения по умолчанию; проверки задают лимиты явно.
type Dependencies struct {
	Tasks          TaskStore
	Content        ContentReader
	Speech         service.SpeechClient
	LLM            service.LLMClient
	SpeechProvider string
	LLMProvider    string
	Limits         Limits
}

// Pool — пул воркеров конвейера.
//
// Работа воркеров живёт на контексте, независимом от сигнала остановки: спека требует дождаться
// выполняющиеся разборы, а не оборвать их. Остановка закрывает gate — он прекращает выбор новых задач.
type Pool struct {
	workCancel context.CancelFunc
	gate       chan struct{}
	finished   chan struct{}
	claims     map[string]struct{}

	deps    Dependencies
	runMu   sync.Mutex
	claimMu sync.Mutex

	stopping      atomic.Bool
	gateClosed    bool
	stopRequested bool
	started       bool
}

// New собирает конвейер над переданными зависимостями. Пустое имя провайдера отвергается: оно попало бы
// в столбец provider NOT NULL и превратилось бы в ошибку базы во время обработки, а не при старте.
func New(deps Dependencies) (*Pool, error) {
	switch {
	case deps.Tasks == nil:
		return nil, errNoTasks
	case deps.Content == nil:
		return nil, errNoContent
	case deps.Speech == nil:
		return nil, errNoSpeech
	case deps.LLM == nil:
		return nil, errNoLLM
	case deps.SpeechProvider == "" || deps.LLMProvider == "":
		return nil, errNoProviders
	default:
		deps.Limits = deps.Limits.withDefaults()

		return &Pool{deps: deps, claims: make(map[string]struct{})}, nil
	}
}

// Run поднимает ограниченное число воркеров и работает до отмены или неустранимой ошибки. Вызывается
// отдельной горутиной процесса; ошибкой считается только собственный сбой конвейера.
//
// Контекст воркеров отвязывается от отмены вызывающего контекста: сигнал остановки не должен обрывать
// начатый разбор — для этого есть фаза ожидания (Stop) и фаза разбора незавершённого (Sweep). Отмена
// исходного контекста по-прежнему ограничивает срок жизни конвейера через лимит задачи каждого разбора.
//
// Запуск после остановки ничего не делает и завершается сразу: воркеры не должны успеть забрать задачу,
// когда процесс уже сворачивается (иначе горутина запуска висела бы вечно — контекст воркеров от сигнала
// не отменяется).
func (p *Pool) Run(ctx context.Context) error {
	workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))

	gate := make(chan struct{})
	finished := make(chan struct{})

	p.runMu.Lock()
	if p.stopRequested {
		p.runMu.Unlock()
		cancel()

		logrus.WithField("event", eventPoolStopped).Info("конвейер не запущен: остановка запрошена до старта")

		return nil
	}

	p.workCancel = cancel
	p.gate = gate
	p.gateClosed = false
	p.finished = finished
	p.started = true
	p.runMu.Unlock()

	p.stopping.Store(false)

	defer func() {
		cancel()

		p.runMu.Lock()
		p.workCancel = nil
		p.started = false
		p.runMu.Unlock()

		close(finished)
	}()

	group, groupCtx := errgroup.WithContext(workCtx)
	for range p.deps.Limits.Workers {
		group.Go(func() error { return p.work(groupCtx, gate) })
	}

	err := group.Wait()
	if err == nil || errors.Is(err, context.Canceled) {
		return nil
	}

	return fmt.Errorf("работа воркеров прервана: %w", err)
}

// work берёт и разбирает задачи, пока открыт выбор новых и жив контекст. После освобождения воркера
// следующая задача берётся сразу: пауза нужна только пустой очереди.
func (p *Pool) work(ctx context.Context, gate <-chan struct{}) error {
	for ctx.Err() == nil {
		select {
		case <-gate:
			return nil
		default:
		}

		task, found, err := p.deps.Tasks.ClaimNext(ctx)
		if err != nil {
			// Остановку объясняет отменённый контекст, а не сбой выбора задачи; воркер и остальными
			// путями выходит молча.
			if ctx.Err() != nil {
				return nil //nolint:nilerr // выход по остановке, а не потерянная ошибка.
			}

			logQueueFailure(err)

			if !sleep(ctx, p.deps.Limits.PollInterval) {
				return nil
			}

			continue
		}

		if !found {
			if !waitForNextClaim(ctx, gate, p.deps.Limits.PollInterval) {
				return nil
			}

			continue
		}

		p.trackClaim(task.ID)

		// Задача остаётся в перечне незавершённых, если разбор прерван остановкой: именно фаза разбора
		// называет причину «остановка процесса», и она же приводит состояние в порядок.
		if taskErr := p.processTask(ctx, task); taskErr == nil || !p.stopping.Load() {
			p.releaseClaim(task.ID)
		}
	}

	return nil
}

// processTask разбирает одну задачу целиком: любой сбой шага — недоступный клиент, превышение времени,
// ошибка записи — приводит задачу к отказу с текстом причины. Прерывание остановкой причины не получает:
// его описывает фаза разбора незавершённых задач.
func (p *Pool) processTask(ctx context.Context, task models.ProcessingTask) error {
	taskCtx, cancel := context.WithTimeout(ctx, p.deps.Limits.Task)
	defer cancel()

	err := p.processSteps(taskCtx, task)
	if err == nil {
		return nil
	}

	if p.stopping.Load() {
		return err
	}

	p.failTask(taskCtx, task, err)

	return err
}

// sleep ждёт паузу или отмену; ложь означает, что пора завершать воркер.
func sleep(ctx context.Context, pause time.Duration) bool {
	timer := time.NewTimer(pause)
	//nolint:deferusage // Stop отдаёт, не сработал ли таймер раньше: для очистки это не значение.
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// waitForNextClaim ждёт паузу поллера, досрочно прекращая ожидание по закрытии выбора задач: остановка
// не должна дожидаться окончания паузы.
func waitForNextClaim(ctx context.Context, gate <-chan struct{}, pause time.Duration) bool {
	timer := time.NewTimer(pause)
	//nolint:deferusage // Stop отдаёт, не сработал ли таймер раньше: для очистки это не значение.
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-gate:
		return false
	case <-timer.C:
		return true
	}
}

// trackClaim запоминает забранную задачу: именно её перечень разбирается при остановке.
func (p *Pool) trackClaim(taskID string) {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()

	p.claims[taskID] = struct{}{}
}

// releaseClaim убирает задачу из перечня незавершённых: она либо завершилась, либо уже отказана.
func (p *Pool) releaseClaim(taskID string) {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()

	delete(p.claims, taskID)
}

// unfinishedIDs перечисляет забранные и не завершённые задачи.
func (p *Pool) unfinishedIDs() []string {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()

	ids := make([]string, 0, len(p.claims))
	for id := range p.claims {
		ids = append(ids, id)
	}

	return ids
}
