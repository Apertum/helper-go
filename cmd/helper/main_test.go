package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ошибка любой фазы не мешает освободить остальные ресурсы и отражается в коде процесса.
func TestStopPlanRunsAllPhasesAndReportsFailure(t *testing.T) {
	t.Parallel()

	var done atomic.Int64

	failing := errors.New("закрытие не удалось")

	code := stopPlan{steps: []stopStep{
		{name: "первая", run: func(context.Context) error {
			done.Add(1)

			return failing
		}},
		{name: "вторая", run: func(context.Context) error {
			done.Add(1)

			return nil
		}},
	}}.apply(time.Second)

	assert.Equal(t, 1, code)
	assert.EqualValues(t, 2, done.Load(), "фаза после неудачной тоже выполняется")
}

func TestStopPlanReturnsZeroWhenPhasesSucceed(t *testing.T) {
	t.Parallel()

	var done atomic.Int64

	step := func(context.Context) error {
		done.Add(1)

		return nil
	}

	code := stopPlan{steps: []stopStep{{name: "первая", run: step}, {name: "вторая", run: step}}}.apply(time.Second)

	assert.Equal(t, 0, code)
	assert.EqualValues(t, 2, done.Load())
}

// Активный запрос должен завершиться до остановки фоновой работы и закрытия пула.
func TestStopPlanLetsInFlightRequestFinish(t *testing.T) {
	t.Parallel()

	lifecycle, releaseLifecycle := context.WithCancel(context.Background())
	t.Cleanup(releaseLifecycle)

	entered := make(chan struct{})
	ctxErr := make(chan error, 1)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-time.After(50 * time.Millisecond)

		_, _ = w.Write([]byte("ok")) //nolint:errdiscarded // Ответ тестового обработчика читает клиент, ошибке записи реагировать нечем.

		ctxErr <- r.Context().Err()
	})

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := newServer(lifecycle, listener.Addr().String(), handler)

	//nolint:errdiscarded // Сервер останавливает Shutdown теста, http.ErrServerClosed — штатный исход.
	go func() { _ = srv.Serve(listener) }()

	response := make(chan string, 1)

	go func() {
		resp, getErr := http.Get("http://" + listener.Addr().String() + "/") //nolint:noctx // запрос живёт до конца теста.
		if getErr != nil {
			response <- "ошибка: " + getErr.Error()

			return
		}
		defer func() { _ = resp.Body.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

		response <- resp.Status
	}()

	<-entered

	code := stopPlan{steps: []stopStep{
		{name: "завершение HTTP-сервера", run: srv.Shutdown},
		{name: "остановка фоновой работы", run: func(context.Context) error {
			releaseLifecycle()

			return nil
		}},
	}}.apply(2 * time.Second)

	assert.Equal(t, 0, code)
	assert.Equal(t, "200 OK", <-response)
	assert.NoError(t, <-ctxErr, "контекст запроса не отменяется в момент сигнала")
}

// Обработчик дольше лимита дозавершения не отдает ответ, а остановка помечается оборванной.
func TestStopPlanMarksOverrunWhenRequestOutlivesLimit(t *testing.T) {
	t.Parallel()

	lifecycle, releaseLifecycle := context.WithCancel(context.Background())
	t.Cleanup(releaseLifecycle)

	entered := make(chan struct{})
	handled := make(chan error, 1)
	client := make(chan error, 1)

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		// Медленный обработчик доживает дольше лимита остановки; ответ он не успевает отдать вовремя.
		time.Sleep(400 * time.Millisecond)

		_, err := w.Write([]byte("ok"))

		handled <- err
	})

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := newServer(lifecycle, listener.Addr().String(), handler)

	//nolint:errdiscarded // Сервер останавливает Shutdown теста, http.ErrServerClosed — штатный исход.
	go func() { _ = srv.Serve(listener) }()

	go func() {
		resp, getErr := http.Get("http://" + listener.Addr().String() + "/") //nolint:noctx // запрос живёт до конца теста.
		if getErr == nil {
			_ = resp.Body.Close() //nolint:errdiscarded // Ответ пробного обращения закрывают сразу, его содержимое не разбирают.
		}

		client <- getErr
	}()

	<-entered

	code := stopPlan{steps: []stopStep{
		{name: "завершение HTTP-сервера", run: srv.Shutdown},
		{name: "остановка фоновой работы", run: func(context.Context) error {
			releaseLifecycle()

			return nil
		}},
	}}.apply(80 * time.Millisecond)

	assert.Equal(t, 1, code, "оборот фазы обязан отразиться в коде процесса")

	select {
	case clientErr := <-client:
		t.Fatalf("ответ ушёл клиенту, хотя лимит дозавершения истёк: %v", clientErr)
	default:
	}

	require.NoError(t, <-handled)
	require.NoError(t, <-client)
}
