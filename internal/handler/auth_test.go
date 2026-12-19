package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/auth"
	"helper-go/internal/middleware"
	"helper-go/internal/models"
	"helper-go/internal/service"
)

const (
	testID       = "11111111-1111-4111-8111-111111111111"
	testLogin    = "ivan.petrov"
	testPassword = "secret-password-1"
	testHash     = "$2a$10$uCh4ObhoGdDKUG6S2SPzCuC0UNiCh2h1IjdCestH2rMJYxye/i3iq"
	testToken    = "access.token.value"
)

var errStorage = errors.New("сбой хранилища")

// testSession — пара токенов, какую выдаёт сервис.
func testSession() service.Session {
	return service.Session{
		User: models.User{ID: testID, Login: testLogin},
		Tokens: auth.TokenPair{
			AccessToken:      testToken,
			RefreshToken:     "refresh.token.value",
			AccessExpiresIn:  900,
			RefreshExpiresIn: 259200,
		},
	}
}

// serviceStub — подставной сервис: задаёт исход операции и запоминает, чем её вызвали.
type serviceStub struct {
	session service.Session
	err     error

	registerLogin    string
	registerPassword string
	registerCalls    int
	loginLogin       string
	loginPassword    string
	loginCalls       int
	refreshToken     string
	refreshCalls     int
	accountID        string
	accountCalls     int
	logoutCalls      int
}

func (s *serviceStub) Register(_ context.Context, login, password string) (service.Session, error) {
	s.registerLogin, s.registerPassword, s.registerCalls = login, password, s.registerCalls+1

	return s.result()
}

func (s *serviceStub) Login(_ context.Context, login, password string) (service.Session, error) {
	s.loginLogin, s.loginPassword, s.loginCalls = login, password, s.loginCalls+1

	return s.result()
}

func (s *serviceStub) Refresh(_ context.Context, refreshToken string) (service.Session, error) {
	s.refreshToken, s.refreshCalls = refreshToken, s.refreshCalls+1

	return s.result()
}

func (s *serviceStub) Account(_ context.Context, id string) (models.User, error) {
	s.accountID, s.accountCalls = id, s.accountCalls+1

	if s.err != nil {
		return models.User{}, s.err
	}

	if s.session.User.ID == "" {
		return testSession().User, nil
	}

	return s.session.User, nil
}

func (s *serviceStub) Logout() error {
	s.logoutCalls++

	return s.err
}

func (s *serviceStub) result() (service.Session, error) {
	if s.err != nil {
		return service.Session{}, s.err
	}

	if s.session.User.ID == "" {
		return testSession(), nil
	}

	return s.session, nil
}

// verifierStub — подставной проверщик токена: имитирует работу middleware.Auth без подписи.
type verifierStub struct {
	principal auth.Principal
	err       error
}

func (v *verifierStub) VerifyAccessToken(string) (auth.Principal, error) {
	if v.err != nil {
		return auth.Principal{}, v.err
	}

	return v.principal, nil
}

// request — как пришёл запрос: тело, строка запроса и идентичность из проверенного токена (nil —
// токена нет).
type request struct {
	body      string
	query     string
	principal *auth.Principal
}

// serve прогоняет обработчик так же, как роутер: публичный маршрут — напрямую, защищённый — через
// middleware проверки токена, который кладёт идентичность в контекст тем же путём, что и в бою.
func serve(t *testing.T, handlerFunc http.HandlerFunc, req request, public bool) *httptest.ResponseRecorder {
	t.Helper()

	var handler http.Handler = handlerFunc

	if !public {
		var verifier middleware.TokenVerifier = &verifierStub{err: auth.ErrMissingToken}
		if req.principal != nil {
			verifier = &verifierStub{principal: *req.principal}
		}

		handler = middleware.Auth(verifier)(handlerFunc)
	}

	path := "/api/v1/auth/call"
	if req.query != "" {
		path = fmt.Sprintf("%s?%s", path, req.query)
	}

	httpRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(req.body))
	httpRequest.Header.Set("Content-Type", middleware.ContentTypeJSON)

	if req.principal != nil {
		httpRequest.Header.Set("Authorization", "Bearer "+testToken)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpRequest)

	return rec
}

// publicCall — вызов с публичного маршрута: register, login, refresh.
func publicCall(t *testing.T, handlerFunc http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()

	return serve(t, handlerFunc, request{body: body}, true)
}

// guardedCall — вызов защищённого маршрута: с идентичностью из токена либо без токена.
func guardedCall(t *testing.T, handlerFunc http.HandlerFunc, req request) *httptest.ResponseRecorder {
	t.Helper()

	return serve(t, handlerFunc, req, false)
}

// envelope — разобранный конверт ошибки.
func envelope(t *testing.T, rec *httptest.ResponseRecorder) middleware.APIError {
	t.Helper()

	var got middleware.APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got), "тело: %s", rec.Body.String())

	return got
}

// 8.1 — форма ответов зафиксирована контрактом с CLI.
func TestAuthResponseFields(t *testing.T) {
	t.Parallel()

	body, err := json.Marshal(AuthResponse{ //nolint:gosec // G117: ответ авторизации держит токены по контракту.
		ID:               testID,
		Login:            testLogin,
		AccessToken:      testToken,
		RefreshToken:     "refresh.value",
		AccessExpiresIn:  900,
		RefreshExpiresIn: 259200,
	})
	require.NoError(t, err)

	assert.JSONEq(t, `{"id":"`+testID+`","login":"`+testLogin+`","access_token":"`+testToken+`",`+
		`"refresh_token":"refresh.value","expires_in":900,"refresh_expires_in":259200}`, string(body))
}

func TestMeResponseFields(t *testing.T) {
	t.Parallel()

	body, err := json.Marshal(MeResponse{ID: testID, Login: testLogin})
	require.NoError(t, err)

	assert.JSONEq(t, `{"id":"`+testID+`","login":"`+testLogin+`"}`, string(body))
}

// Тела запросов принимают только заявленные поля: неизвестное поле клиента не становится параметром,
// а пароль не сериализуется ни в одном ответе.
func TestRequestDTOFieldNames(t *testing.T) {
	t.Parallel()

	var register RegisterRequest
	require.NoError(t, json.Unmarshal([]byte(`{"login":"`+testLogin+`","password":"`+testPassword+`","role":"admin"}`), &register))
	assert.Equal(t, RegisterRequest{Login: testLogin, Password: testPassword}, register)

	var login LoginRequest
	require.NoError(t, json.Unmarshal([]byte(`{"login":"`+testLogin+`","password":"`+testPassword+`"}`), &login))
	assert.Equal(t, LoginRequest{Login: testLogin, Password: testPassword}, login)

	var refresh RefreshRequest
	require.NoError(t, json.Unmarshal([]byte(`{"refresh_token":"refresh.value"}`), &refresh))
	assert.Equal(t, RefreshRequest{RefreshToken: "refresh.value"}, refresh)
}

// 8.2 — регистрация.
func TestRegisterSuccess(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{}
	rec := publicCall(t, NewAuth(svc).Register, `{"login":"`+testLogin+`","password":"`+testPassword+`"}`)

	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, testLogin, svc.registerLogin)
	assert.Equal(t, testPassword, svc.registerPassword)

	var got AuthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, testSession().User.ID, got.ID)
	assert.Equal(t, testLogin, got.Login)
	assert.Equal(t, testToken, got.AccessToken)
	assert.Equal(t, "refresh.token.value", got.RefreshToken)
	assert.EqualValues(t, 900, got.AccessExpiresIn)
	assert.EqualValues(t, 259200, got.RefreshExpiresIn)
}

func TestRegisterRejections(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		body       string
		err        error
		wantStatus int
		wantCode   middleware.ErrorCode
	}{
		{name: "битый JSON", body: `{`, wantStatus: http.StatusBadRequest, wantCode: middleware.ValidationErrorCode},
		{name: "пустое тело", body: ``, wantStatus: http.StatusBadRequest, wantCode: middleware.ValidationErrorCode},
		{name: "пустой логин", body: `{"login":"","password":"` + testPassword + `"}`, wantStatus: http.StatusBadRequest, wantCode: middleware.ValidationErrorCode},
		{name: "пустой пароль", body: `{"login":"` + testLogin + `","password":""}`, wantStatus: http.StatusBadRequest, wantCode: middleware.ValidationErrorCode},
		{name: "короткий логин", body: `{"login":"ab","password":"` + testPassword + `"}`, err: service.ErrInvalidLogin, wantStatus: http.StatusBadRequest, wantCode: middleware.ValidationErrorCode},
		{name: "слабый пароль", body: `{"login":"` + testLogin + `","password":"short"}`, err: service.ErrInvalidPassword, wantStatus: http.StatusBadRequest, wantCode: middleware.ValidationErrorCode},
		{name: "занятый логин", body: `{"login":"` + testLogin + `","password":"` + testPassword + `"}`, err: service.ErrLoginTaken, wantStatus: http.StatusConflict, wantCode: middleware.ConflictCode},
		{name: "сбой хранилища", body: `{"login":"` + testLogin + `","password":"` + testPassword + `"}`, err: errStorage, wantStatus: http.StatusInternalServerError, wantCode: middleware.ServerErrorCode},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := &serviceStub{err: tc.err}
			rec := publicCall(t, NewAuth(svc).Register, tc.body)

			require.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantCode, envelope(t, rec).Code)
		})
	}
}

// Ни пароль, ни хеш не попадают ни в тело ответа, ни в журнал (spec `api-authentication`).
func TestRegisterNeverLeaksSecrets(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{session: service.Session{
		User:   models.User{ID: testID, Login: testLogin, PasswordHash: testHash},
		Tokens: auth.TokenPair{AccessToken: testToken, RefreshToken: "refresh.value"},
	}}

	body := `{"login":"` + testLogin + `","password":"` + testPassword + `"}`
	success := publicCall(t, NewAuth(svc).Register, body)

	svc.err = errStorage
	failure := publicCall(t, NewAuth(svc).Register, body)

	require.Equal(t, http.StatusCreated, success.Code)
	require.Equal(t, http.StatusInternalServerError, failure.Code)

	for _, text := range []string{success.Body.String(), failure.Body.String()} {
		assert.NotContains(t, text, testPassword)
		assert.NotContains(t, text, testHash)
	}

	// Причина сбоя клиенту не показывается, но остаётся в журнале — и там тоже без пароля и хеша.
	logged := journal.entries("регистрация")
	require.NotEmpty(t, logged, "сбой регистрации не попал в журнал")

	assert.Contains(t, logged, errStorage.Error())
	assert.NotContains(t, logged, testPassword)
	assert.NotContains(t, logged, testHash)
	assert.NotContains(t, failure.Body.String(), errStorage.Error())
}

// 8.3 — вход.
func TestLoginSuccess(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{}
	rec := publicCall(t, NewAuth(svc).Login, `{"login":"`+testLogin+`","password":"`+testPassword+`"}`)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, testLogin, svc.loginLogin)
	assert.Equal(t, testPassword, svc.loginPassword)
	assert.Contains(t, rec.Body.String(), `"access_token"`)
}

// Пустые поля отбраковываются до обращения к сервису: пустой запрос не должен уходить в выборку и
// тратить стоимость bcrypt (дефект эталона не переносится).
func TestLoginValidatesBeforeService(t *testing.T) {
	t.Parallel()

	tests := []string{
		`{"login":"","password":"` + testPassword + `"}`,
		`{"login":"` + testLogin + `","password":""}`,
		`{}`,
	}

	for i, body := range tests {
		svc := &serviceStub{}
		rec := publicCall(t, NewAuth(svc).Login, body)

		assert.Equal(t, http.StatusBadRequest, rec.Code, "тело: %s", body)
		assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)
		assert.Zero(t, svc.loginCalls, "сервис вызван для заведомо неверного запроса %d", i)
	}
}

// Неверный пароль и неизвестный логин неразличимы: одним значением ошибки сервис отвечает одним
// ответом обработчика.
func TestLoginFailureIsIndistinguishable(t *testing.T) {
	t.Parallel()

	body := `{"login":"` + testLogin + `","password":"` + testPassword + `"}`
	svc := &serviceStub{err: service.ErrInvalidCredentials}
	api := NewAuth(svc)

	unknown := publicCall(t, api.Login, body)
	wrongPassword := publicCall(t, api.Login, body)

	assert.Equal(t, http.StatusUnauthorized, unknown.Code)
	assert.Equal(t, unknown.Code, wrongPassword.Code)
	assert.Equal(t, unknown.Body.String(), wrongPassword.Body.String())
	assert.Equal(t, middleware.AuthenticationErrorCode, envelope(t, unknown).Code)
}

// 8.4 — обновление и выход.
func TestRefreshSuccess(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{}
	rec := publicCall(t, NewAuth(svc).Refresh, `{"refresh_token":"refresh.value"}`)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "refresh.value", svc.refreshToken)
	assert.Contains(t, rec.Body.String(), `"refresh_token"`)
}

func TestRefreshRejections(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		body       string
		err        error
		wantStatus int
		wantCode   middleware.ErrorCode
	}{
		{name: "нет поля токена", body: `{}`, wantStatus: http.StatusUnauthorized, wantCode: middleware.AuthenticationErrorCode},
		{name: "пустой токен", body: `{"refresh_token":""}`, wantStatus: http.StatusUnauthorized, wantCode: middleware.AuthenticationErrorCode},
		{name: "не обновляющий токен", body: `{"refresh_token":"access.token"}`, err: service.ErrInvalidToken, wantStatus: http.StatusUnauthorized, wantCode: middleware.AuthenticationErrorCode},
		{name: "сбой выпуска", body: `{"refresh_token":"refresh.value"}`, err: errStorage, wantStatus: http.StatusInternalServerError, wantCode: middleware.ServerErrorCode},
		{name: "не JSON", body: `[1,2]`, wantStatus: http.StatusBadRequest, wantCode: middleware.ValidationErrorCode},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := &serviceStub{err: tc.err}
			rec := publicCall(t, NewAuth(svc).Refresh, tc.body)

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantCode, envelope(t, rec).Code)
		})
	}
}

// Ответ обновления одинаков для отсутствующего и для неверного токена.
func TestRefreshFailureIsIndistinguishable(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{}
	api := NewAuth(svc)

	missing := publicCall(t, api.Refresh, `{}`)

	svc.err = service.ErrInvalidToken
	invalid := publicCall(t, api.Refresh, `{"refresh_token":"nope"}`)

	assert.Equal(t, missing.Code, invalid.Code)
	assert.Equal(t, missing.Body.String(), invalid.Body.String())
}

// Выход принимает только уже проверенный токен и отвечает 204 без тела.
func TestLogout(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{}
	granted := guardedCall(t, NewAuth(svc).Logout, request{principal: &auth.Principal{ID: testID, Login: testLogin}})

	assert.Equal(t, http.StatusNoContent, granted.Code)
	assert.Empty(t, granted.Body.String(), "у 204 не должно быть тела")
	assert.Equal(t, 1, svc.logoutCalls)

	denied := guardedCall(t, NewAuth(svc).Logout, request{})

	assert.Equal(t, http.StatusUnauthorized, denied.Code)
	assert.Equal(t, middleware.AuthenticationErrorCode, envelope(t, denied).Code)
	assert.Equal(t, 1, svc.logoutCalls, "без идентичности сервис вызывать нечего")
}

func TestLogoutReportsServiceFailure(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{err: errStorage}
	rec := guardedCall(t, NewAuth(svc).Logout, request{principal: &auth.Principal{ID: testID}})

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, middleware.ServerErrorCode, envelope(t, rec).Code)
}

// 8.5 — своя учётная запись.
func TestMeReturnsAccountFromToken(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{}
	rec := guardedCall(t, NewAuth(svc).Me, request{principal: &auth.Principal{ID: testID, Login: testLogin}})

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, testID, svc.accountID)
	assert.JSONEq(t, `{"id":"`+testID+`","login":"`+testLogin+`"}`, rec.Body.String())
}

// Идентификатор берётся из токена: одноимённые поля строки запроса и тела игнорируются (spec
// `api-authentication` — доступ к чужой учётной записи исключён на уровне разбора запроса).
func TestMeIgnoresClientSuppliedIdentity(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{}
	rec := guardedCall(t, NewAuth(svc).Me, request{
		body:      `{"id":"other-id","login":"attacker"}`,
		query:     "id=other-id&user_id=other-id&login=attacker",
		principal: &auth.Principal{ID: testID, Login: testLogin},
	})

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1, svc.accountCalls)
	assert.Equal(t, testID, svc.accountID, "в сервис ушёл идентификатор из токена")
	assert.NotContains(t, rec.Body.String(), "attacker")
	assert.NotContains(t, rec.Body.String(), "other-id")
}

// Действительный токен без учётной записи в хранилище — 401 тем же конвертом.
func TestMeWithoutAccount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   middleware.ErrorCode
	}{
		{name: "учётной записи нет", err: service.ErrInvalidCredentials, wantStatus: http.StatusUnauthorized, wantCode: middleware.AuthenticationErrorCode},
		{name: "сбой хранилища", err: errStorage, wantStatus: http.StatusInternalServerError, wantCode: middleware.ServerErrorCode},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := &serviceStub{err: tc.err}
			rec := guardedCall(t, NewAuth(svc).Me, request{principal: &auth.Principal{ID: testID}})

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantCode, envelope(t, rec).Code)
		})
	}
}

// Отказ защищённых обработчиков без токена одинаков и не содержит причины сбоя.
func TestProtectedHandlersRefuseIdentically(t *testing.T) {
	t.Parallel()

	svc := &serviceStub{err: errStorage}
	api := NewAuth(svc)

	logout := guardedCall(t, api.Logout, request{})
	me := guardedCall(t, api.Me, request{})

	assert.Equal(t, http.StatusUnauthorized, logout.Code)
	assert.Equal(t, logout.Body.String(), me.Body.String())
	assert.Equal(t, middleware.AuthenticationFailureText, envelope(t, me).Error)
	assert.NotContains(t, me.Body.String(), errStorage.Error())
}
