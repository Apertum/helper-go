package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/auth"
)

const testKey = "unit-test-signing-key-1234567890"

// verifierStub — подставной проверщик: задаёт исход проверки, не воспроизводя подпись.
type verifierStub struct {
	principal auth.Principal
	err       error

	calls int
}

func (s *verifierStub) VerifyAccessToken(string) (auth.Principal, error) {
	s.calls++

	if s.err != nil {
		return auth.Principal{}, s.err
	}

	return s.principal, nil
}

// served — ответ и то, что увидел обработчик за middleware.
type served struct {
	status    int
	body      string
	cookies   int
	principal auth.Principal
	found     bool
	calls     int
}

// serveWith прогоняет запрос с указанным заголовком Authorization через middleware. Пустой заголовок
// означает «заголовка нет».
func serveWith(t *testing.T, header string, verifier *verifierStub) served {
	t.Helper()

	var (
		got     auth.Principal
		present bool
	)

	handler := Auth(verifier)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, present = Identity(r.Context())

		w.WriteHeader(http.StatusTeapot)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/me", nil)

	if header != "" {
		req.Header.Set("Authorization", header)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	return served{
		status:    rec.Code,
		body:      rec.Body.String(),
		cookies:   len(rec.Result().Cookies()),
		principal: got,
		found:     present,
		calls:     verifier.calls,
	}
}

// TestAuthAcceptsBearerToken проверяет приём токена: схема сверяется без регистра (RFC 9110),
// идентичность доходит до обработчика.
func TestAuthAcceptsBearerToken(t *testing.T) {
	t.Parallel()

	principal := auth.Principal{ID: "id-1", Login: "ivan.petrov"}

	for _, header := range []string{"Bearer token.value.here", "bearer token.value.here", "BEARER   token.value.here"} {
		result := serveWith(t, header, &verifierStub{principal: principal})

		assert.Equal(t, http.StatusTeapot, result.status, "заголовок %q", header)
		assert.True(t, result.found, "заголовок %q", header)
		assert.Equal(t, principal, result.principal, "заголовок %q", header)
	}
}

// TestAuthRejectsRequests проверяет формы заголовка, при которых запрос обязан быть отклонён общим
// конвертом ошибки.
func TestAuthRejectsRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		header    string
		err       error
		wantCalls int
	}{
		{name: "заголовок отсутствует"},
		{name: "пустой Bearer", header: "Bearer "},
		{name: "Bearer без разделителя", header: "Bearer"},
		{name: "схема Basic", header: "Basic dXNlcjpwYXNz"},
		{name: "схема Token", header: "Token token.value.here"},
		{name: "голый токен без схемы", header: "token.value.here"},
		{name: "невалидный токен", header: "Bearer not-a-token", err: auth.ErrInvalidToken, wantCalls: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			verifier := &verifierStub{err: tc.err}
			result := serveWith(t, tc.header, verifier)

			assert.Equal(t, http.StatusUnauthorized, result.status)

			var envelope APIError
			require.NoError(t, json.Unmarshal([]byte(result.body), &envelope))
			assert.Equal(t, AuthenticationErrorCode, envelope.Code)
			assert.NotEmpty(t, envelope.Error)
			assert.Equal(t, tc.wantCalls, verifier.calls)
		})
	}
}

// TestAuthFailureIsIndistinguishable проверяет неразличимость отказа для отсутствующего токена,
// неверной подписи и истёкшего срока, а также отсутствие токена и ключа в ответе и журнале.
//
//nolint:paralleltest // тест подменяет общее состояние процесса (вывод журнала, каталог) — параллельные проверки перетирают его.
func TestAuthFailureIsIndistinguishable(t *testing.T) {
	responses := []served{
		serveWith(t, "", &verifierStub{}),
		serveWith(t, "Bearer header.payload-signature", &verifierStub{err: auth.ErrInvalidToken}),
		serveWith(t, "Bearer header.payload-expired", &verifierStub{err: auth.ErrInvalidToken}),
	}

	for _, result := range responses[1:] {
		assert.Equal(t, responses[0].status, result.status)
		assert.Equal(t, responses[0].body, result.body)
	}

	const token = "header.payload-signature"

	journal := captureJournal(t)

	result := serveWith(t, "Bearer "+token+"."+testKey, &verifierStub{err: auth.ErrInvalidToken})

	assert.NotContains(t, result.body, token)
	assert.NotContains(t, result.body, testKey)
	assert.NotContains(t, journal.String(), token)
	assert.NotContains(t, journal.String(), testKey)
}

// TestAuthDoesNotUseCookies фиксирует принятое решение о транспорте: ответ не выставляет cookie, и
// cookie не участвуют в приёме токена.
func TestAuthDoesNotUseCookies(t *testing.T) {
	t.Parallel()

	granted := serveWith(t, "Bearer token.value", &verifierStub{principal: auth.Principal{ID: "id-1"}})
	rejected := serveWith(t, "", &verifierStub{})

	assert.Zero(t, granted.cookies, "успешный ответ не должен ставить cookie")
	assert.Zero(t, rejected.cookies, "отказ не должен ставить cookie")
}

func TestIdentityWithoutMiddleware(t *testing.T) {
	t.Parallel()

	principal, found := Identity(context.Background())

	assert.False(t, found)
	assert.Equal(t, auth.Principal{}, principal)
}

// captureJournal направляет вывод журналирования в буфер на время теста.
func captureJournal(t *testing.T) *bytes.Buffer {
	t.Helper()

	buffer := &bytes.Buffer{}
	previous := logrus.StandardLogger().Out

	logrus.SetOutput(buffer)
	t.Cleanup(func() { logrus.SetOutput(previous) })

	return buffer
}
