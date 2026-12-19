package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/auth"
	"helper-go/internal/config"
	"helper-go/internal/handler"
	"helper-go/internal/llm"
	"helper-go/internal/middleware"
	"helper-go/internal/speech"
)

// Порядок фаз остановки — часть требования о корректном завершении (design D8): приём загрузок
// закрывается до сервера, иначе начатая multipart-загрузка осталась бы со слотом, который больше не
// освобождается; конвейер останавливается до разбора незавершённых задач и до отмены фоновой работы;
// пул соединений закрывается последним, потому что до него идут все обращения к базе.
func TestStopPhasesOrderAndEffect(t *testing.T) {
	t.Parallel()

	lifecycle, releaseLifecycle := context.WithCancel(context.Background())
	t.Cleanup(releaseLifecycle)

	pool, err := newPipeline(&config.Config{SpeechProvider: speech.Provider, LLMProvider: llm.Provider},
		stubTaskStore{}, stubContentReader{})
	require.NoError(t, err)

	// Пул соединений открывается лениво: соединение не устанавливается, а закрытие засчитывается фазой.
	db, err := sql.Open("postgres", "postgres://helper@127.0.0.1:1/none?sslmode=disable")
	require.NoError(t, err)

	uploadAPI := handler.NewMeetings(stubIntake{})
	srv := newServer(lifecycle, "127.0.0.1:0", http.NotFoundHandler())

	phases := stopPhases(srv, uploadAPI, pool, releaseLifecycle, db)

	names := make([]string, 0, len(phases))
	for _, step := range phases {
		names = append(names, step.name)
	}

	assert.Equal(t, []string{
		"закрытие приёма загрузок",
		"завершение HTTP-сервера",
		"остановка конвейера",
		"разбор незавершённых задач",
		"завершение фоновой работы",
		"закрытие пула соединений",
	}, names)

	pooled := make(chan error, 1)

	go func() { pooled <- pool.Run(lifecycle) }()

	code := stopPlan{steps: phases}.apply(shutdownTimeout)

	assert.Equal(t, 0, code, "штатная остановка не должна помечаться оборванной")
	require.NoError(t, <-pooled, "конвейер обязан завершиться без ошибки")
	require.ErrorIs(t, lifecycle.Err(), context.Canceled, "фаза завершения фоновой работы выполнилась")
	assert.Error(t, db.PingContext(t.Context()), "пул соединений закрыт")
}

// Закрытый приём загрузок переживает остановку: запрос после неё получает 503 вместо загрузки, которую
// уже никто не обработает.
func TestUploadRefusedAfterStopPhases(t *testing.T) {
	t.Parallel()

	lifecycle, releaseLifecycle := context.WithCancel(context.Background())
	t.Cleanup(releaseLifecycle)

	pool, err := newPipeline(&config.Config{SpeechProvider: speech.Provider, LLMProvider: llm.Provider},
		stubTaskStore{}, stubContentReader{})
	require.NoError(t, err)

	db, err := sql.Open("postgres", "postgres://helper@127.0.0.1:1/none?sslmode=disable")
	require.NoError(t, err)

	principal := auth.Principal{ID: "id-from-token", Login: "from-token"}
	uploadAPI := handler.NewMeetings(stubIntake{})

	router := newRouter(routeDeps{
		health:   okHealth,
		auth:     handler.NewAuth(&stubAuth{principal: principal}),
		tokens:   &stubVerifier{principal: principal},
		meetings: uploadAPI,
	})

	srv := newServer(lifecycle, "127.0.0.1:0", router)

	stopPlan{steps: stopPhases(srv, uploadAPI, pool, releaseLifecycle, db)}.apply(shutdownTimeout)

	rec := uploadMeeting(t, router)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())

	var got middleware.APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, middleware.ServiceUnavailableCode, got.Code)
}

// uploadMeeting — загрузка встречи через маршрутизацию с проверенным токеном.
func uploadMeeting(t *testing.T, router http.Handler) *httptest.ResponseRecorder {
	t.Helper()

	var body bytes.Buffer

	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("file", "встреча.mp3")
	require.NoError(t, err)

	_, err = part.Write([]byte("bytes"))
	require.NoError(t, err)

	require.NoError(t, writer.Close())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/meetings", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer access.value")

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	return rec
}
