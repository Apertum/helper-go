package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/auth"
	"helper-go/internal/handler"
	"helper-go/internal/middleware"
	"helper-go/internal/models"
	"helper-go/internal/service"
)

// Проверка готовности должна быть доступна по фиксированному маршруту.
func TestSetupRoutesServesHealth(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)

	mock.ExpectPing()
	mock.ExpectClose()

	rec := httptest.NewRecorder()
	setupRoutes(db, handler.NewAuth(&stubAuth{}), &stubVerifier{}, handler.NewMeetings(&stubIntake{}),
		handler.NewMeetingQueries(&stubQueries{})).
		ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody))

	assert.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, db.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

// Неизвестный маршрут отвечает JSON-конвертом, а не пустым телом.
func TestRouterAnswersUnknownRouteWithJSONEnvelope(t *testing.T) {
	t.Parallel()

	router := newTestRouter(&stubVerifier{}, handler.NewAuth(&stubAuth{}))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/unknown", http.NoBody))

	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, middleware.ContentTypeJSON, rec.Header().Get("Content-Type"))

	var got middleware.APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, middleware.NotFoundCode, got.Code)
}

// Паника обработчика не должна обрывать работу сервиса.
func TestRouterConvertsPanicIntoServerError(t *testing.T) {
	t.Parallel()

	router := newRouter(routeDeps{
		health:   func(http.ResponseWriter, *http.Request) { panic("сбой обработчика") },
		auth:     handler.NewAuth(&stubAuth{}),
		tokens:   &stubVerifier{},
		meetings: handler.NewMeetings(&stubIntake{}),
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody))

	require.Equal(t, http.StatusInternalServerError, rec.Code)

	var got middleware.APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, middleware.ServerErrorCode, got.Code)
}

// Таймауты задаются на сервере целиком, поэтому действуют и для всех будущих маршрутов.
func TestNewServerSetsGlobalTimeouts(t *testing.T) {
	t.Parallel()

	srv := newServer(context.Background(), ":8080", http.NotFoundHandler())

	assert.Equal(t, ":8080", srv.Addr)
	assert.Equal(t, readHeaderTimeout, srv.ReadHeaderTimeout)
	assert.NotZero(t, srv.ReadTimeout)
	assert.NotZero(t, srv.WriteTimeout)
	assert.NotZero(t, srv.IdleTimeout)
	assert.Greater(t, shutdownTimeout, time.Duration(0))
}

// Таблица маршрутов design D9: префикс /api/v1, публичные маршруты входа, остальное под префиксом —
// по токену, `/healthz` вне префикса без токена. Проверка подлинности обязана опережать поиск
// маршрута: неизвестный путь под префиксом отвечает 401, а не 404 (spec `api-authentication`).
func TestRouterAccessTable(t *testing.T) {
	t.Parallel()

	principal := auth.Principal{ID: "id-1", Login: "ivan.petrov"}

	tests := []struct {
		name       string
		method     string
		path       string
		token      bool
		wantStatus int
	}{
		{name: "регистрация без токена", method: http.MethodPost, path: "/api/v1/auth/register", wantStatus: http.StatusCreated},
		{name: "вход без токена", method: http.MethodPost, path: "/api/v1/auth/login", wantStatus: http.StatusOK},
		{name: "обновление без токена", method: http.MethodPost, path: "/api/v1/auth/refresh", wantStatus: http.StatusOK},
		{name: "готовность без токена", method: http.MethodGet, path: "/healthz", wantStatus: http.StatusOK},
		{name: "неизвестный путь вне префикса", method: http.MethodGet, path: "/unknown", wantStatus: http.StatusNotFound},

		{name: "своя учётная запись с токеном", method: http.MethodGet, path: "/api/v1/me", token: true, wantStatus: http.StatusOK},
		{name: "своя учётная запись без токена", method: http.MethodGet, path: "/api/v1/me", wantStatus: http.StatusUnauthorized},
		{name: "выход с токеном", method: http.MethodPost, path: "/api/v1/auth/logout", token: true, wantStatus: http.StatusNoContent},
		{name: "выход без токена", method: http.MethodPost, path: "/api/v1/auth/logout", wantStatus: http.StatusUnauthorized},
		{name: "неизвестный путь под префиксом без токена", method: http.MethodGet, path: "/api/v1/unknown", wantStatus: http.StatusUnauthorized},
		{name: "неизвестный путь под префиксом с токеном", method: http.MethodGet, path: "/api/v1/unknown", token: true, wantStatus: http.StatusNotFound},
		{name: "загрузка встречи без токена", method: http.MethodPost, path: "/api/v1/meetings", wantStatus: http.StatusUnauthorized},
		{name: "список встреч без токена", method: http.MethodGet, path: "/api/v1/meetings", wantStatus: http.StatusUnauthorized},
		{name: "поиск без токена", method: http.MethodGet, path: "/api/v1/meetings/search?keyword=бюджет", wantStatus: http.StatusUnauthorized},
		{name: "состояние встречи без токена", method: http.MethodGet, path: "/api/v1/meetings/m-1/status", wantStatus: http.StatusUnauthorized},
		{name: "транскрипция встречи без токена", method: http.MethodGet, path: "/api/v1/meetings/m-1/transcript", wantStatus: http.StatusUnauthorized},
		{name: "повтор обработки без токена", method: http.MethodPost, path: "/api/v1/meetings/m-1/retry", wantStatus: http.StatusUnauthorized},
		{name: "вопрос о встрече без токена", method: http.MethodPost, path: "/api/v1/meetings/m-1/question", wantStatus: http.StatusUnauthorized},
		{name: "удаление встречи без токена", method: http.MethodDelete, path: "/api/v1/meetings/m-1", wantStatus: http.StatusUnauthorized},
		{name: "чужой метод публичного маршрута без токена", method: http.MethodGet, path: "/api/v1/auth/login", wantStatus: http.StatusUnauthorized},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			verifier := &stubVerifier{}
			if !tc.token {
				verifier.err = auth.ErrMissingToken
			} else {
				verifier.principal = principal
			}

			router := newRouter(routeDeps{
				health:   okHealth,
				auth:     handler.NewAuth(&stubAuth{principal: principal}),
				tokens:   verifier,
				meetings: handler.NewMeetings(&stubIntake{}),
				queries:  handler.NewMeetingQueries(&stubQueries{}),
			})

			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, jsonBody(authPayload))
			if tc.token {
				req.Header.Set("Authorization", "Bearer access.value")
			}

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code, "тело ответа: %s", rec.Body.String())

			if tc.wantStatus == http.StatusUnauthorized {
				var got middleware.APIError
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				assert.Equal(t, middleware.AuthenticationErrorCode, got.Code)
			}
		})
	}
}

// Ответ защищённого маршрута строится по идентичности из токена, а не по данным запроса.
func TestRouterProtectedRouteUsesTokenIdentity(t *testing.T) {
	t.Parallel()

	principal := auth.Principal{ID: "id-from-token", Login: "from-token"}
	svc := &stubAuth{principal: principal}

	router := newRouter(routeDeps{
		health:   okHealth,
		auth:     handler.NewAuth(svc),
		tokens:   &stubVerifier{principal: principal},
		meetings: handler.NewMeetings(&stubIntake{}),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/me?id=id-from-body", http.NoBody)
	req.Header.Set("Authorization", "Bearer access.value")

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "id-from-token", svc.accountID, "запрошена учётная запись из токена")
	assert.JSONEq(t, `{"id":"id-from-token","login":"from-token"}`, rec.Body.String())
}

func okHealth(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

// newTestRouter — маршрутизация тестов: обработчики подставные, приём встреч отдаёт фиксированные
// идентификаторы, выборки — фиксированные ответы и запоминают обращение.
func newTestRouter(tokens middleware.TokenVerifier, authAPI *handler.Auth) http.Handler {
	return newRouter(routeDeps{
		health:   okHealth,
		auth:     authAPI,
		tokens:   tokens,
		meetings: handler.NewMeetings(&stubIntake{}),
		queries:  handler.NewMeetingQueries(&stubQueries{}),
	})
}

// newMeetingQueryRouter — маршрутизация с запоминающим сервисом выборок: по нему тест видит, какой
// обработчик получил запрос и от чьего имени.
func newMeetingQueryRouter(principal auth.Principal, queries *stubQueries) http.Handler {
	return newRouter(routeDeps{
		health:   okHealth,
		auth:     handler.NewAuth(&stubAuth{principal: principal}),
		tokens:   &stubVerifier{principal: principal},
		meetings: handler.NewMeetings(&stubIntake{}),
		queries:  handler.NewMeetingQueries(queries),
	})
}

// Загрузка встречи живёт под префиксом и требует токен: с токеном и корректным файлом отвечает 201 с
// идентификаторами встречи и задачи обработки.
func TestRouterUploadsMeetingWithToken(t *testing.T) {
	t.Parallel()

	principal := auth.Principal{ID: "id-from-token", Login: "from-token"}
	router := newTestRouter(&stubVerifier{principal: principal}, handler.NewAuth(&stubAuth{principal: principal}))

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

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var got map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "meeting-from-test", got["meeting_id"])
	assert.Equal(t, "task-from-test", got["task_id"])
	assert.Equal(t, models.TaskCreated, got["status"])
}

// stubIntake — приём встреч тестов маршрутизации: отдаёт назначенные идентификаторы, содержимое не
// хранит.
type stubIntake struct{}

func (stubIntake) CreateWithContentAndTask(_ context.Context, userID, sourceName, contentType string,
	payload []byte,
) (models.Meeting, models.ProcessingTask, error) {
	return models.Meeting{ID: "meeting-from-test", UserID: userID, SourceName: sourceName, ContentType: contentType, SizeBytes: int64(len(payload))},
		models.ProcessingTask{ID: "task-from-test", MeetingID: "meeting-from-test", Status: models.TaskCreated}, nil
}

// jsonBody — тело запроса с содержимым в JSON; подход один для всех маршрутов авторизации, поэтому
// тело собирается в одном месте.
func jsonBody(payload string) io.Reader { return strings.NewReader(payload) }

// authPayload — набор полей, который устраивает любой из маршрутов авторизации: лишний обработчику
// безвреден, а проверка идёт на разборе нужного.
const authPayload = `{"login":"ivan.petrov","password":"secret-password-1","refresh_token":"refresh.value"}`

// stubVerifier — проверщик токена тестов маршрутизации: принимает всё и отдаёт заданную идентичность,
// либо отказывает, когда токен «не передан».
type stubVerifier struct {
	principal auth.Principal
	err       error
}

func (s *stubVerifier) VerifyAccessToken(string) (auth.Principal, error) {
	if s.err != nil {
		return auth.Principal{}, s.err
	}

	return s.principal, nil
}

// stubAuth — сервис авторизации тестов маршрутизации: отдаёт пару токенов и учётную запись того, чей
// токен проверил middleware.
type stubAuth struct {
	principal   auth.Principal
	accountID   string
	sessionBody service.Session
}

func (s *stubAuth) Register(context.Context, string, string) (service.Session, error) {
	return s.session(), nil
}

func (s *stubAuth) Login(context.Context, string, string) (service.Session, error) {
	return s.session(), nil
}

func (s *stubAuth) Refresh(context.Context, string) (service.Session, error) {
	return s.session(), nil
}

func (s *stubAuth) Account(_ context.Context, id string) (models.User, error) {
	s.accountID = id

	return models.User{ID: id, Login: s.principal.Login}, nil
}

func (s *stubAuth) Logout() error { return nil }

func (s *stubAuth) session() service.Session {
	if s.sessionBody.User.ID != "" {
		return s.sessionBody
	}

	return service.Session{
		User:   models.User{ID: s.principal.ID, Login: s.principal.Login},
		Tokens: auth.TokenPair{AccessToken: "access.value", RefreshToken: "refresh.value", AccessExpiresIn: 900, RefreshExpiresIn: 259200},
	}
}

// Выборки и действия над встречей распределяются по своим обработчикам: статический путь поиска не
// должен попасть в параметрический маршрут, а автором обязан остаться автор токена.
func TestRouterDispatchesMeetingQueries(t *testing.T) {
	t.Parallel()

	principal := auth.Principal{ID: "id-from-token", Login: "from-token"}

	tests := []struct {
		name         string
		method       string
		path         string
		body         string
		wantStatus   int
		wantOp       string
		wantMeeting  string
		wantKeyword  string
		wantQuestion string
	}{
		{name: "список", method: http.MethodGet, path: "/api/v1/meetings", wantStatus: http.StatusOK, wantOp: "list"},
		{
			name: "поиск предпочтён параметрическому маршруту", method: http.MethodGet,
			path: "/api/v1/meetings/search?keyword=бюджет", wantStatus: http.StatusOK, wantOp: "search", wantKeyword: "бюджет",
		},
		{
			name: "состояние", method: http.MethodGet, path: "/api/v1/meetings/m-1/status",
			wantStatus: http.StatusOK, wantOp: "status", wantMeeting: "m-1",
		},
		{
			name: "транскрипция", method: http.MethodGet, path: "/api/v1/meetings/m-1/transcript",
			wantStatus: http.StatusOK, wantOp: "transcript", wantMeeting: "m-1",
		},
		{
			name: "повтор", method: http.MethodPost, path: "/api/v1/meetings/m-1/retry",
			wantStatus: http.StatusOK, wantOp: "retry", wantMeeting: "m-1",
		},
		{
			name: "вопрос", method: http.MethodPost, path: "/api/v1/meetings/m-1/question",
			body: `{"question":"что решили по бюджету?"}`, wantStatus: http.StatusOK, wantOp: "question",
			wantMeeting: "m-1", wantQuestion: "что решили по бюджету?",
		},
		{
			name: "удаление", method: http.MethodDelete, path: "/api/v1/meetings/m-1",
			wantStatus: http.StatusNoContent, wantOp: "delete", wantMeeting: "m-1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			queries := &stubQueries{}

			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, jsonBody(tc.body))
			req.Header.Set("Authorization", "Bearer access.value")

			rec := httptest.NewRecorder()
			newMeetingQueryRouter(principal, queries).ServeHTTP(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code, "тело ответа: %s", rec.Body.String())
			assert.Equal(t, tc.wantOp, queries.op, "запрос должен попасть в свой обработчик")
			assert.Equal(t, principal.ID, queries.user, "владелец берётся из токена")
			assert.Equal(t, tc.wantMeeting, queries.meeting)
			assert.Equal(t, tc.wantKeyword, queries.keyword)
			assert.Equal(t, tc.wantQuestion, queries.question)
		})
	}
}

// stubQueries — сервис выборок тестов маршрутизации: запоминает вид запроса, автора и идентификатор
// встречи, ответы отдаёт фиксированные. Исходы отказов проверяются тестами самого обработчика.
type stubQueries struct {
	op       string
	user     string
	meeting  string
	keyword  string
	question string
}

func (s *stubQueries) List(_ context.Context, userID string) (service.MeetingList, error) {
	s.op, s.user = "list", userID

	return service.MeetingList{
		Meetings: []models.MeetingListItem{{MeetingID: "meeting-from-test", Status: models.TaskCompleted}},
		Limit:    50,
	}, nil
}

func (s *stubQueries) Status(_ context.Context, meetingID, userID string) (models.MeetingStatus, error) {
	s.op, s.user, s.meeting = "status", userID, meetingID

	return models.MeetingStatus{MeetingID: meetingID, Status: models.TaskCompleted}, nil
}

func (s *stubQueries) Transcript(_ context.Context, meetingID, userID string) (service.MeetingTranscript, error) {
	s.op, s.user, s.meeting = "transcript", userID, meetingID

	return service.MeetingTranscript{MeetingID: meetingID, Transcript: "полный текст", Provider: "mock"}, nil
}

func (s *stubQueries) Find(_ context.Context, userID, keyword string) (service.MeetingMatches, error) {
	s.op, s.user, s.keyword = "search", userID, keyword

	return service.MeetingMatches{Matches: []models.MeetingMatch{{MeetingID: "meeting-from-test"}}, Limit: 50}, nil
}

func (s *stubQueries) Retry(_ context.Context, meetingID, userID string) (service.MeetingRetry, error) {
	s.op, s.user, s.meeting = "retry", userID, meetingID

	return service.MeetingRetry{MeetingID: meetingID, TaskID: "task-from-test", Status: models.TaskCreated}, nil
}

func (s *stubQueries) Delete(_ context.Context, meetingID, userID string) error {
	s.op, s.user, s.meeting = "delete", userID, meetingID

	return nil
}

func (s *stubQueries) Question(_ context.Context, meetingID, userID, question string) (service.MeetingAnswer, error) {
	s.op, s.user, s.meeting, s.question = "question", userID, meetingID, question

	return service.MeetingAnswer{MeetingID: meetingID, Answer: "обсудили бюджет отдела"}, nil
}
