package pipeline

import (
	"context"
	"fmt"
	"time"

	"github.com/sirupsen/logrus"

	"helper-go/internal/models"
)

// Stop прекращает выбор новых задач и дожидается выполняющихся разборов в пределах лимита ожидания.
// Начатый разбор не обрывается: спека требует его дождаться, а не прервать (meeting-processing).
//
// Если ожидание вышло за лимит, воркеры всё же отменяются — висеть после начала остановки они не
// должны, — а незавершённые задачи разбираются следующим шагом. Состояние от этого не становится
// несогласованным: ошибка говорит только о том, что ожидания не хватило. Незапущенный конвейер
// останавливается без ожидания.
func (p *Pool) Stop(ctx context.Context) error {
	finished, abandon := p.beginStop()
	if finished == nil {
		return nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, p.deps.Limits.Drain)
	defer cancel()

	select {
	case <-finished:
		logrus.WithField(fieldEvent, eventPoolStopped).Info(eventPoolStopped)

		return nil
	case <-waitCtx.Done():
		abandon()

		drain := p.deps.Limits.Drain.String()

		return fmt.Errorf("%w: ждали %s, в работе осталось %d задач", ErrDrainTimeout, drain, len(p.unfinishedIDs()))
	}
}

// beginStop закрывает выбор новых задач и возвращает канал завершения воркеров вместе с функцией отказа
// от ожидания; nil — конвейер не запущен. Признак остановки включается здесь же: прерванные разборы по
// нему отличают остановку от сбоя внешнего клиента, а stopRequested переживает остановку до запуска —
// иначе запущенный позже конвейер начал бы брать задачи уже сворачивающегося процесса. Закрытие
// идемпотентно: план остановки может позвать Stop повторно.
func (p *Pool) beginStop() (done chan struct{}, abandonWork func()) {
	p.runMu.Lock()
	workCancel := p.workCancel
	finished := p.finished
	started := p.started

	p.stopRequested = true
	p.stopping.Store(true)

	if started && p.gate != nil && !p.gateClosed {
		close(p.gate)
		p.gateClosed = true
	}

	p.runMu.Unlock()

	if !started || finished == nil {
		return nil, nil
	}

	abandon := func() {
		if workCancel != nil {
			workCancel()
		}
	}

	return finished, abandon
}

// Sweep приводит забранные этим процессом незавершённые задачи к согласованному состоянию — отказу с
// текстом об остановке. Контекст берётся заново с бюджетом разбора: контекст плана остановки к этому
// моменту уже может быть отменён, а запись состояния состояться обязана (design D8).
//
// Метод идемпотентен: разбор убирает задачи из перечня незавершённых, повторный вызов обращений к базе не
// делает, а переходы в хранилище условные.
func (p *Pool) Sweep() error {
	ids := p.unfinishedIDs()
	if len(ids) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), p.deps.Limits.Sweep)
	defer cancel()

	moved, err := p.deps.Tasks.MarkInterrupted(ctx, ids, models.ReasonInterrupted)
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{fieldEvent: eventTasksSwept, "tasks": len(ids)}).
			Error("разбор незавершённых задач не выполнен")

		return fmt.Errorf("разбор незавершённых задач: %w", err)
	}

	p.forgetClaims(ids)

	logrus.WithFields(logrus.Fields{fieldEvent: eventTasksSwept, "moved": moved, "claimed": len(ids)}).Info(eventTasksSwept)

	return nil
}

// SweepOrphans разбирает задачи, оставленные в рабочем статусе старше лимита осиротевания — например после
// падения процесса, который их забрал. Задачи моложе порога не затрагиваются: они ещё выполняются.
func (p *Pool) SweepOrphans() error {
	ctx, cancel := context.WithTimeout(context.Background(), p.deps.Limits.Sweep)
	defer cancel()

	olderThan := time.Now().Add(-p.deps.Limits.StaleAge)

	moved, err := p.deps.Tasks.InterruptStale(ctx, olderThan, models.ReasonInterrupted)
	if err != nil {
		logrus.WithError(err).WithField(fieldEvent, eventTasksSwept).Error("разбор осиротевших задач не выполнен")

		return fmt.Errorf("разбор осиротевших задач: %w", err)
	}

	if moved > 0 {
		logrus.WithFields(logrus.Fields{fieldEvent: eventTasksSwept, "moved": moved, "older_than": olderThan.String()}).
			Info(eventTasksSwept)
	}

	return nil
}

// forgetClaims убирает разобранные задачи из перечня незавершённых этого процесса.
func (p *Pool) forgetClaims(ids []string) {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()

	for _, id := range ids {
		delete(p.claims, id)
	}
}
