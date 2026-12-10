package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/auth"
	"helper-go/internal/middleware"
	"helper-go/internal/models"
	"helper-go/internal/service"
)

// Маркеры содержимого: тест проверяет, что ни один из них не появился ни в журнале, ни в чужом ответе.
const (
	questionMarker   = "ТЕКСТ-ВОПРОСА-В-ЖУРНАЛ-НЕ-ПОПАДАЕТ"
	answerMarker     = "ТЕКСТ-ОТВЕТА-В-ЖУРНАЛ-НЕ-ПОПАДАЕТ"
	transcriptMarker = "ТЕКСТ-ТРАНСКРИПЦИИ-В-ЖУРНАЛ-НЕ-ПОПАДАЕТ"
	summaryMarker    = "ТЕКСТ-ВЫЖИМКИ-В-ЖУРНАЛ-НЕ-ПОПАДАЕТ"
)

var (
	errQueryDependency = errors.New("зависимость недоступна")

	queryMoment = time.Date(2026, time.December, 2, 14, 30, 0, 0, time.UTC)
)

// queriesStub — подставной сервис выборок: отдаёт заданные ответы либо отказ и запоминает, чем его
// вызвали. Вид отказа задаётся значениями из пакета service.
type queriesStub struct {
	err error

	list       service.MeetingList
	status     models.MeetingStatus
	transcript service.MeetingTranscript
	matches    service.MeetingMatches
	retry      service.MeetingRetry
	answer     service.MeetingAnswer

	calls     int
	operation string
	userID    string
	meetingID string
	keyword   string
	question  string
}

func (s *queriesStub) List(_ context.Context, userID string) (service.MeetingList, error) {
	if err := s.begin("list", userID); err != nil {
		return service.MeetingList{}, err
	}

	if s.list.Limit == 0 {
		s.list.Limit = 50
	}

	return s.list, nil
}

func (s *queriesStub) Status(_ context.Context, meetingID, userID string) (models.MeetingStatus, error) {
	s.meetingID = meetingID

	if err := s.begin("status", userID); err != nil {
		return models.MeetingStatus{}, err
	}

	status := s.status
	status.MeetingID = meetingID

	return status, nil
}

func (s *queriesStub) Transcript(_ context.Context, meetingID, userID string) (service.MeetingTranscript, error) {
	s.meetingID = meetingID

	if err := s.begin("transcript", userID); err != nil {
		return service.MeetingTranscript{}, err
	}

	transcript := s.transcript
	transcript.MeetingID = meetingID

	return transcript, nil
}

func (s *queriesStub) Find(_ context.Context, userID, keyword string) (service.MeetingMatches, error) {
	s.keyword = keyword

	if err := s.begin("search", userID); err != nil {
		return service.MeetingMatches{}, err
	}

	if s.matches.Limit == 0 {
		s.matches.Limit = 50
	}

	return s.matches, nil
}

func (s *queriesStub) Retry(_ context.Context, meetingID, userID string) (service.MeetingRetry, error) {
	s.meetingID = meetingID

	if err := s.begin("retry", userID); err != nil {
		return service.MeetingRetry{}, err
	}

	retry := s.retry
	retry.MeetingID = meetingID

	return retry, nil
}

func (s *queriesStub) Delete(_ context.Context, meetingID, userID string) error {
	s.meetingID = meetingID

	return s.begin("delete", userID)
}

func (s *queriesStub) Question(_ context.Context, meetingID, userID, question string) (service.MeetingAnswer, error) {
	s.meetingID = meetingID
	s.question = question

	if err := s.begin("question", userID); err != nil {
		return service.MeetingAnswer{}, err
	}

	answer := s.answer
	answer.MeetingID = meetingID

	return answer, nil
}

func (s *queriesStub) begin(operation, userID string) error {
	s.calls++
	s.operation = operation
	s.userID = userID

	return s.err
}

// newQueryRouter — маршрутизация выборок та же, что в бою: семь маршрутов под префиксом, поиск —
// статическим сегментом рядом с параметрическим.
func newQueryRouter(svc MeetingQueryService) *chi.Mux {
	h := NewMeetingQueries(svc)

	r := chi.NewRouter()
	r.Get("/api/v1/meetings", h.List)
	r.Get("/api/v1/meetings/search", h.Search)
	r.Get("/api/v1/meetings/{meetingID}/status", h.Status)
	r.Get("/api/v1/meetings/{meetingID}/transcript", h.Transcript)
	r.Post("/api/v1/meetings/{meetingID}/retry", h.Retry)
	r.Post("/api/v1/meetings/{meetingID}/question", h.Question)
	r.Delete("/api/v1/meetings/{meetingID}", h.Delete)

	return r
}

// queryCall — запрос к защищённому маршруту так же, как в бою: через middleware проверки токена.
// Нулевой идентичности означает «запрос без токена».
func queryCall(t *testing.T, svc MeetingQueryService, method, path, body string, principal *auth.Principal) *httptest.ResponseRecorder {
	t.Helper()

	var verifier middleware.TokenVerifier = &verifierStub{err: auth.ErrMissingToken}
	if principal != nil {
		verifier = &verifierStub{principal: *principal}
	}

	httpRequest := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	httpRequest.Header.Set("Content-Type", middleware.ContentTypeJSON)

	if principal != nil {
		httpRequest.Header.Set("Authorization", "Bearer "+testToken)
	}

	rec := httptest.NewRecorder()
	middleware.Auth(verifier)(newQueryRouter(svc)).ServeHTTP(rec, httpRequest)

	return rec
}

// authorizedCall — запрос от имени тестовой учётной записи.
func authorizedCall(t *testing.T, svc MeetingQueryService, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	return queryCall(t, svc, method, path, body, &auth.Principal{ID: testUploaderID, Login: testUploaderLogin})
}

// preparedStub — сервис с заполненными ответами всех семи маршрутов: успех проверяется одним набором.
func preparedStub() *queriesStub {
	return &queriesStub{
		list: service.MeetingList{
			Meetings: []models.MeetingListItem{{
				MeetingID: testMeetingID, SourceName: "встреча.mp3", CreatedAt: queryMoment,
				Status: models.TaskCompleted, SummaryBody: summaryMarker,
			}},
			Limit: 50,
		},
		status: models.MeetingStatus{MeetingID: testMeetingID, Status: models.TaskCompleted, CreatedAt: queryMoment, StatusChangedAt: queryMoment},
		transcript: service.MeetingTranscript{
			MeetingID: testMeetingID, Transcript: transcriptMarker, Provider: "mock", CreatedAt: queryMoment,
		},
		matches: service.MeetingMatches{
			Matches: []models.MeetingMatch{{MeetingID: testMeetingID, CreatedAt: queryMoment, Status: models.TaskCompleted, Excerpt: "…обсудили бюджет…"}},
			Limit:   50,
		},
		retry:  service.MeetingRetry{MeetingID: testMeetingID, TaskID: testUploadTaskID, Status: models.TaskCreated},
		answer: service.MeetingAnswer{MeetingID: testMeetingID, Answer: answerMarker},
	}
}

// Успешные исходы семи маршрутов: коды и тела ответов — контракт, на который опирается CLI.
func TestMeetingQueriesSuccessResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
		wantBody   string
	}{
		{
			name: "список", method: http.MethodGet, path: "/api/v1/meetings", wantStatus: http.StatusOK,
			wantBody: `{"meetings":[{"meeting_id":"` + testMeetingID + `","source_name":"встреча.mp3",` +
				`"created_at":"` + queryMoment.Format(time.RFC3339Nano) + `","status":"completed","summary":"` + summaryMarker + `"}],"limit":50}`,
		},
		{
			name: "состояние", method: http.MethodGet, path: "/api/v1/meetings/" + testMeetingID + "/status", wantStatus: http.StatusOK,
			wantBody: `{"meeting_id":"` + testMeetingID + `","status":"completed","created_at":"` + queryMoment.Format(time.RFC3339Nano) +
				`","status_changed_at":"` + queryMoment.Format(time.RFC3339Nano) + `"}`,
		},
		{
			name: "транскрипция", method: http.MethodGet, path: "/api/v1/meetings/" + testMeetingID + "/transcript", wantStatus: http.StatusOK,
			wantBody: `{"meeting_id":"` + testMeetingID + `","transcript":"` + transcriptMarker + `","provider":"mock","created_at":"` +
				queryMoment.Format(time.RFC3339Nano) + `"}`,
		},
		{
			name: "поиск", method: http.MethodGet, path: "/api/v1/meetings/search?keyword=бюджет", wantStatus: http.StatusOK,
			wantBody: `{"matches":[{"meeting_id":"` + testMeetingID + `","created_at":"` + queryMoment.Format(time.RFC3339Nano) +
				`","status":"completed","excerpt":"…обсудили бюджет…"}],"limit":50}`,
		},
		{
			name: "повтор", method: http.MethodPost, path: "/api/v1/meetings/" + testMeetingID + "/retry", wantStatus: http.StatusOK,
			wantBody: `{"meeting_id":"` + testMeetingID + `","task_id":"` + testUploadTaskID + `","status":"created"}`,
		},
		{
			name: "вопрос", method: http.MethodPost, path: "/api/v1/meetings/" + testMeetingID + "/question",
			body: `{"question":"` + questionMarker + `"}`, wantStatus: http.StatusOK,
			wantBody: `{"meeting_id":"` + testMeetingID + `","answer":"` + answerMarker + `"}`,
		},
		{name: "удаление", method: http.MethodDelete, path: "/api/v1/meetings/" + testMeetingID, wantStatus: http.StatusNoContent},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stub := preparedStub()

			rec := authorizedCall(t, stub, tc.method, tc.path, tc.body)

			require.Equal(t, tc.wantStatus, rec.Code, "тело ответа: %s", rec.Body.String())

			if tc.wantBody == "" {
				assert.Empty(t, rec.Body.String(), "ответ об удалении не должен содержать тела")

				return
			}

			assert.JSONEq(t, tc.wantBody, rec.Body.String())
		})
	}
}

// Идентичность автора берётся из токена: именно она уходит в сервис владельцем выборки.
func TestMeetingQueriesUsesTokenIdentity(t *testing.T) {
	t.Parallel()

	stub := preparedStub()

	rec := authorizedCall(t, stub, http.MethodGet, "/api/v1/meetings", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, testUploaderID, stub.userID)
}

// Каждый из семи маршрутов требует токен; отказ — общий текст и код middleware.
func TestMeetingQueriesRequireToken(t *testing.T) {
	t.Parallel()

	paths := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/meetings"},
		{http.MethodGet, "/api/v1/meetings/search?keyword=%D0%B1%D1%8E"},
		{http.MethodGet, "/api/v1/meetings/" + testMeetingID + "/status"},
		{http.MethodGet, "/api/v1/meetings/" + testMeetingID + "/transcript"},
		{http.MethodPost, "/api/v1/meetings/" + testMeetingID + "/retry"},
		{http.MethodPost, "/api/v1/meetings/" + testMeetingID + "/question"},
		{http.MethodDelete, "/api/v1/meetings/" + testMeetingID},
	}

	for _, route := range paths {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			t.Parallel()

			stub := preparedStub()

			rec := queryCall(t, stub, route.method, route.path, "", nil)

			require.Equal(t, http.StatusUnauthorized, rec.Code)

			var got middleware.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, middleware.AuthenticationErrorCode, got.Code)
			assert.Zero(t, stub.calls, "без проверенной идентичности сервис вызван быть не может")
		})
	}
}

// Чужая и неизвестная встреча отвечают одинаково во всех маршрутах: по ответу её существование не
// устанавливается.
//
//nolint:paralleltest // подтесты наполняют срез ответов, который сравнивается после цикла: в параллельных подтестах он остался бы пустым.
func TestMeetingQueriesNotFoundIsIndistinguishable(t *testing.T) {
	calls := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "состояние", method: http.MethodGet, path: "/api/v1/meetings/" + testMeetingID + "/status"},
		{name: "транскрипция", method: http.MethodGet, path: "/api/v1/meetings/" + testMeetingID + "/transcript"},
		{name: "повтор", method: http.MethodPost, path: "/api/v1/meetings/" + testMeetingID + "/retry"},
		{name: "вопрос", method: http.MethodPost, path: "/api/v1/meetings/" + testMeetingID + "/question", body: `{"question":"вопрос"}`},
		{name: "удаление", method: http.MethodDelete, path: "/api/v1/meetings/" + testMeetingID},
	}

	var bodies []string

	for _, call := range calls {
		t.Run(call.name, func(t *testing.T) {
			stub := preparedStub()
			stub.err = service.ErrMeetingNotFound

			rec := authorizedCall(t, stub, call.method, call.path, call.body)

			require.Equal(t, http.StatusNotFound, rec.Code, "тело ответа: %s", rec.Body.String())

			var got middleware.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, middleware.NotFoundCode, got.Code)

			bodies = append(bodies, rec.Body.String())
		})
	}

	require.NotEmpty(t, bodies)

	for _, body := range bodies[1:] {
		assert.Equal(t, bodies[0], body, "ответы должны быть неотличимы")
	}
}

// Состояния «материалов нет» и «повтор не требуется» — 409 тем же конвертом, текстом с названием
// статуса обработки.
func TestMeetingQueriesConflictsNameCurrentState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      error
		method   string
		path     string
		body     string
		wantText string
	}{
		{
			name: "транскрипции ещё нет", err: service.ErrMaterialsNotReady, method: http.MethodGet,
			path: "/api/v1/meetings/" + testMeetingID + "/transcript", wantText: "не готовы",
		},
		{
			name: "повтор завершённой обработки", err: service.ErrRetryNotNeeded, method: http.MethodPost,
			path: "/api/v1/meetings/" + testMeetingID + "/retry", wantText: "не требуется",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stub := preparedStub()
			stub.err = tc.err

			rec := authorizedCall(t, stub, tc.method, tc.path, tc.body)

			require.Equal(t, http.StatusConflict, rec.Code, "тело ответа: %s", rec.Body.String())

			var got middleware.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, middleware.ConflictCode, got.Code)
			assert.Contains(t, got.Error, tc.wantText)
		})
	}
}

// Некорректные `keyword` и `question` — 400; повреждённое тело и неизвестное поле ответа не дают
// обращений к сервису.
func TestMeetingQueriesRejectMalformedRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		err       error
		method    string
		path      string
		body      string
		wantCalls int
	}{
		{
			name: "пустое ключевое слово", err: service.ErrInvalidKeyword, method: http.MethodGet,
			path: "/api/v1/meetings/search", wantCalls: 1,
		},
		{
			name: "длинный вопрос", err: service.ErrInvalidQuestion, method: http.MethodPost,
			path: "/api/v1/meetings/" + testMeetingID + "/question", body: `{"question":"вопрос"}`, wantCalls: 1,
		},
		{
			name: "тело не JSON", method: http.MethodPost, path: "/api/v1/meetings/" + testMeetingID + "/question",
			body: "{вопрос", wantCalls: 0,
		},
		{
			name: "неизвестное поле", method: http.MethodPost, path: "/api/v1/meetings/" + testMeetingID + "/question",
			body: `{"query":"вопрос"}`, wantCalls: 0,
		},
		{
			name: "пустое тело", method: http.MethodPost, path: "/api/v1/meetings/" + testMeetingID + "/question",
			body: "", wantCalls: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stub := preparedStub()
			stub.err = tc.err

			rec := authorizedCall(t, stub, tc.method, tc.path, tc.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, "тело ответа: %s", rec.Body.String())

			var got middleware.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, middleware.ValidationErrorCode, got.Code)
			assert.Equal(t, tc.wantCalls, stub.calls)
		})
	}
}

// Отказ зависимости не раскрывается клиенту: общий текст и код, причина остаётся в журнале.
func TestMeetingQueriesHidesDependencyFailure(t *testing.T) {
	t.Parallel()

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/meetings", ""},
		{http.MethodGet, "/api/v1/meetings/search?keyword=%D0%B1%D1%8E", ""},
		{http.MethodGet, "/api/v1/meetings/" + testMeetingID + "/status", ""},
		{http.MethodGet, "/api/v1/meetings/" + testMeetingID + "/transcript", ""},
		{http.MethodPost, "/api/v1/meetings/" + testMeetingID + "/retry", ""},
		{http.MethodPost, "/api/v1/meetings/" + testMeetingID + "/question", `{"question":"вопрос"}`},
		{http.MethodDelete, "/api/v1/meetings/" + testMeetingID, ""},
	}

	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			t.Parallel()

			stub := preparedStub()
			stub.err = errQueryDependency

			rec := authorizedCall(t, stub, route.method, route.path, route.body)

			require.Equal(t, http.StatusInternalServerError, rec.Code, "тело ответа: %s", rec.Body.String())

			var got middleware.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, middleware.ServerErrorCode, got.Code)
			assert.NotContains(t, got.Error, errQueryDependency.Error())
		})
	}
}

// Журнал выборок содержит вид операции и идентификаторы и не содержит текстов вопросов, ответов,
// транскрипций, выжимок (§19 intent.md).
func TestMeetingQueriesJournalKeepsContentOut(t *testing.T) {
	t.Parallel()

	stub := preparedStub()

	questionRec := authorizedCall(t, stub, http.MethodPost, "/api/v1/meetings/"+testMeetingID+"/question",
		`{"question":"`+questionMarker+`"}`)
	require.Equal(t, http.StatusOK, questionRec.Code)

	transcriptRec := authorizedCall(t, stub, http.MethodGet, "/api/v1/meetings/"+testMeetingID+"/transcript", "")
	require.Equal(t, http.StatusOK, transcriptRec.Code)

	retryRec := authorizedCall(t, stub, http.MethodPost, "/api/v1/meetings/"+testMeetingID+"/retry", "")
	require.Equal(t, http.StatusOK, retryRec.Code)

	denied := preparedStub()
	denied.err = service.ErrMeetingNotFound

	deniedRec := authorizedCall(t, denied, http.MethodGet, "/api/v1/meetings/"+testMeetingID+"/status", "")
	require.Equal(t, http.StatusNotFound, deniedRec.Code)

	operations := []string{questionOperation, transcriptOperation, retryOperation, statusOperation}

	var collected strings.Builder

	for _, operation := range operations {
		found := journal.entries(operation)
		require.NotEmpty(t, found, "запись журнала операции %q не найдена", operation)
		assert.Contains(t, found, "user_id="+testUploaderID)

		collected.WriteString(found)
	}

	assert.Contains(t, collected.String(), "meeting_id="+testMeetingID)
	assert.Contains(t, collected.String(), "task_id="+testUploadTaskID, "повтор пишет идентификатор задачи")

	for _, secret := range []string{questionMarker, answerMarker, transcriptMarker, summaryMarker} {
		assert.NotContains(t, collected.String(), secret, "содержимое встреч не должно попасть в журнал")
	}
}
