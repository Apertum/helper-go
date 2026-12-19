package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// serviceStub — подставный сервис: записывает принятые запросы и отвечает тем, что настроено тестом.
// Порядок прогонов в пакете последовательный, поэтому журнал запросов без синхронизации.
type serviceStub struct {
	t        *testing.T
	server   *httptest.Server
	requests []capturedRequest
	handler  http.HandlerFunc
}

type capturedRequest struct {
	method        string
	path          string
	escapedPath   string
	rawQuery      string
	authorization string
	contentType   string
	body          []byte
}

func newStub(t *testing.T, handler http.HandlerFunc) *serviceStub {
	t.Helper()

	stub := &serviceStub{t: t, handler: handler}
	stub.server = httptest.NewServer(http.HandlerFunc(stub.capture))

	t.Cleanup(stub.server.Close)

	return stub
}

func (s *serviceStub) capture(w http.ResponseWriter, r *http.Request) {
	body, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		// FailNow из горутины подставного сервера запрещён, поэтому отказ только регистрируется:
		// испорченное тело тест увидит по собственной проверке.
		s.t.Errorf("тело запроса к подставному сервису не прочитано: %v", readErr)
	}

	s.requests = append(s.requests, capturedRequest{
		method:        r.Method,
		path:          r.URL.Path,
		escapedPath:   r.URL.EscapedPath(),
		rawQuery:      r.URL.RawQuery,
		authorization: r.Header.Get("Authorization"),
		contentType:   r.Header.Get("Content-Type"),
		body:          body,
	})

	s.handler(w, r)
}

func (s *serviceStub) address() string { return s.server.URL }

func (s *serviceStub) count() int { return len(s.requests) }

func (s *serviceStub) last() capturedRequest {
	s.t.Helper()

	require.NotEmpty(s.t, s.requests, "подставный сервис не принял ни одного запроса")

	return s.requests[len(s.requests)-1]
}

// answer настраивает ответ успехом: тело сериализуется как есть.
func (s *serviceStub) answer(status int, body any) {
	s.t.Helper()

	data, err := json.Marshal(body)
	require.NoError(s.t, err)

	s.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(data) //nolint:errdiscarded // Ответ тестового обработчика читает клиент, ошибке записи реагировать нечем.
	}
}

// refuse настраивает ответ конвертом отказа сервиса.
func (s *serviceStub) refuse(status int, code, text string) {
	s.t.Helper()

	s.answer(status, map[string]string{"error": text, "code": code})
}

// answers настраивает несколько ответов по порядку: так проверяется обновление токена и число запросов.
func (s *serviceStub) answers(replies ...reply) {
	s.t.Helper()

	index := 0

	s.handler = func(w http.ResponseWriter, r *http.Request) {
		if index >= len(replies) {
			s.t.Errorf("подставный сервис получил запрос #%d %s %s, а ответов подготовлено %d",
				index+1, r.Method, r.URL.Path, len(replies))
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		current := replies[index]
		index++

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(current.status)

		if current.body != nil {
			data, err := json.Marshal(current.body)
			if err != nil {
				s.t.Errorf("подставный сервис не собрал тело ответа: %v", err)
				w.WriteHeader(http.StatusInternalServerError)

				return
			}

			_, _ = w.Write(data) //nolint:errdiscarded // Ответ тестового обработчика читает клиент, ошибке записи реагировать нечем.
		}
	}
}

type reply struct {
	status int
	body   any
}

// tokenPair — ответ register/login/refresh одним и тем же составом полей.
func tokenPair(access, refresh string, expiresIn int64) reply {
	return reply{status: http.StatusOK, body: map[string]any{
		"id": "user-1", "login": "tester", "access_token": access, "refresh_token": refresh,
		"expires_in": expiresIn, "refresh_expires_in": 259200,
	}}
}

// errorReply — отказ сервиса авторизации: состояние и код ошибки фиксированы, меняется только текст.
func errorReply(text string) reply {
	return reply{status: http.StatusUnauthorized,
		body: map[string]string{"error": text, "code": "AUTHENTICATION_ERROR"}}
}

// writeTempFile создаёт файл содержимым для команд загрузки.
func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// sparseFile создаёт файл заданного размера без записи содержимого: предпроверка размера обязана
// отработать на файле в 32 МиБ так же, как на обычном.
func sparseFile(t *testing.T, name string, size int64) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)

	file, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, file.Truncate(size))
	require.NoError(t, file.Close())

	return path
}

func firstThreeLines(text string) (first, second, third string) {
	parts := strings.SplitN(strings.TrimRight(text, "\n"), "\n", 3)

	switch len(parts) {
	case 0:
		return "", "", ""
	case 1:
		return parts[0], "", ""
	case 2:
		return parts[0], parts[1], ""
	default:
		return parts[0], parts[1], parts[2]
	}
}
