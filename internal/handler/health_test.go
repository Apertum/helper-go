package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/database"
)

// fakePinger возвращает заранее заданный исход проверки доступности.
type fakePinger struct{ err error }

func (p fakePinger) PingContext(context.Context) error { return p.err }

func TestHealthAnswersReadyWhenDatabaseAnswers(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()

	Health(fakePinger{})(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Body.String())
}

func TestHealthAnswersServiceUnavailable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		err        error
		wantReason string
	}{
		{"база не отвечает", errors.New("connection refused"), "база данных не отвечает"},
		{
			"проверка не уложилась в отведённое время",
			context.DeadlineExceeded,
			"проверка доступности базы данных не уложилась в отведённое время",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()

			Health(fakePinger{err: tc.err})(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))

			assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
			assert.JSONEq(t, `{"error":"`+tc.wantReason+`","code":"SERVICE_UNAVAILABLE"}`, rec.Body.String())
		})
	}
}

// Проверка готовности ограничена таймаутом: зависшая база не должна удерживать обработчик.
func TestHealthCancelsDatabaseCallOnDeadline(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil)

	ctx, cancel := context.WithCancel(req.Context())
	cancel()

	Health(canceller{})(rec, req.WithContext(ctx))

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.JSONEq(t,
		`{"error":"проверка доступности базы данных не уложилась в отведённое время","code":"SERVICE_UNAVAILABLE"}`,
		rec.Body.String(),
	)
}

// canceller сообщает об отмене контекста так же, как это делает драйвер базы.
type canceller struct{}

func (canceller) PingContext(ctx context.Context) error { return ctx.Err() }

// Таймаут проверки готовности совпадает с общим лимитом ожидания ответа о готовности.
func TestRequestTimeoutMatchesStartupLimit(t *testing.T) {
	t.Parallel()

	require.Equal(t, database.PingTimeout, requestTimeout)
}
