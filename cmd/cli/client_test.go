package main

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Тесты клиента: обновление пары токенов, завершение сеанса, отправка файла и выбор настроек — то, что
// видно только по последовательности запросов и по содержимому сохранённого сеанса.

// TestExpiredTokenIsRefreshedBeforeProtectedRequest: просроченный токен доступа не отправляется — сначала
// обновляющий запрос, а защищённый идёт уже с новой парой.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestExpiredTokenIsRefreshedBeforeProtectedRequest(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answers(tokenPair("renewed-access", "renewed-refresh", 900),
		reply{status: http.StatusOK, body: map[string]any{"meetings": []any{}, "limit": 50}})

	stored := validSession()
	stored.AccessExpiresAt = time.Now().Add(-time.Minute)

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, saved: &stored,
		args: []string{commandList}})

	require.Equal(t, exitOK, result.code, result.stderr)
	require.Equal(t, 2, stub.count(), "ожидались обновление пары и сам запрос")

	refresh := stub.requests[0]
	assert.Equal(t, "POST "+apiPrefix+"/auth/refresh", refresh.method+" "+refresh.path)
	assert.Empty(t, refresh.authorization, "обновляющий маршрут публичный, токен едет в теле")
	assert.Contains(t, string(refresh.body), "refresh-token-value")

	protected := stub.requests[1]
	assert.Equal(t, "Bearer renewed-access", protected.authorization, "защищённый запрос идёт новым токеном")

	saved, err := sessionFiles.read()
	require.NoError(t, err)
	assert.Equal(t, "renewed-access", saved.AccessToken, "обновлённая пара сохраняется")
	assert.Equal(t, "renewed-refresh", saved.RefreshToken)
}

// TestUnauthorizedResponseRetriesOnceAfterRefresh: отказ по токену обновляет пару и повторяет запрос ровно
// один раз; третий запрос к защищённому маршруту означал бы цикл.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestUnauthorizedResponseRetriesOnceAfterRefresh(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answers(errorReply("токен недействителен"),
		tokenPair("renewed-access", "renewed-refresh", 900),
		reply{status: http.StatusOK, body: map[string]any{"meetings": []any{map[string]any{
			"meeting_id": "m-1", "source_name": "встреча.txt", "status": "completed",
			"created_at": "2026-12-01T10:00:00Z",
		}}, "limit": 50}})

	stored := validSession()

	result := listRunCLIWith(t, stub.address(), &stored, commandList)

	require.Equal(t, exitOK, result.code, result.stderr)
	require.Equal(t, 3, stub.count(), "защищённый запрос, обновление пары и один повтор")
	assert.Equal(t, []string{"/api/v1/meetings", "/api/v1/auth/refresh", "/api/v1/meetings"}, pathsOf(stub.requests))
	assert.Contains(t, result.stdout, "m-1")
}

// TestRefreshRefusalStopsCommand: обновлять токены нечем — повторного защищённого запроса быть не должно.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestRefreshRefusalStopsCommand(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answers(errorReply("нужен действующий обновляющий токен"))

	stored := validSession()
	stored.AccessExpiresAt = time.Now().Add(-time.Hour)

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, saved: &stored,
		args: []string{commandList}})

	require.Equal(t, exitFailure, result.code)
	assert.Equal(t, 1, stub.count(), "после отказа обновления защищённый запрос не повторяется")
	assert.Contains(t, result.stderr, "нужен действующий обновляющий токен", "текст сервиса передаётся без изменений")
	assert.Contains(t, result.stderr, commandLogin, "отказ поясняется подсказкой войти")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLogoutSendsRequestAndRemovesSession(t *testing.T) {
	stub := newStub(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	stored := validSession()

	result := listRunCLIWith(t, stub.address(), &stored, commandLogout)

	require.Equal(t, exitOK, result.code, result.stderr)
	require.Equal(t, 1, stub.count())
	assert.Equal(t, "POST "+apiPrefix+"/auth/logout", stub.last().method+" "+stub.last().path)
	assert.Equal(t, "Bearer access-token-value", stub.last().authorization)

	_, err := sessionFiles.read()
	assert.ErrorIs(t, err, errNoSession, "файл сеанса удалён")
}

// Завершение сеанса на сервисе ничего не отзывает, поэтому локальные токены удаляются и когда сервис
// отказал: пользователю важно, что утилита перестала их использовать.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLogoutRemovesSessionWhenServiceRefuses(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.refuse(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "сервис временно не доступен")

	stored := validSession()

	result := listRunCLIWith(t, stub.address(), &stored, commandLogout)

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.Contains(t, result.stderr, "сервис временно не доступен")

	_, err := sessionFiles.read()
	assert.ErrorIs(t, err, errNoSession)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLogoutWithoutSessionIsNotAnError(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("без сохранённого сеанса запрос входа не отправляется")
	})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, args: []string{commandLogout}})

	assert.Equal(t, exitOK, result.code)
	assert.Zero(t, stub.count())
	assert.Contains(t, result.stderr, "выходить не из чего")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoadSendsMultipartPartNamedFile(t *testing.T) {
	stub := newStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		//nolint:errdiscarded // Ответ тестового обработчика читает клиент, ошибке записи реагировать нечем.
		_, _ = w.Write([]byte(`{"meeting_id":"m-1","task_id":"t-1","status":"queued"}`))
	})

	content := "первая реплика\nвторая реплика\n"
	path := writeTempFile(t, "запись встречи.txt", content)

	result := listRun(t, stub.address(), commandLoad, path)

	require.Equal(t, exitOK, result.code, result.stderr)
	require.Equal(t, 1, stub.count())

	last := stub.last()
	assert.Contains(t, last.contentType, "multipart/form-data")

	fileName, part := multipartPartOf(t, last, uploadFormField)
	assert.Equal(t, "запись встречи.txt", fileName)
	assert.Equal(t, content, string(part))

	assert.Contains(t, result.stdout, "m-1")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoadFileOverLimitIsRejectedBeforeRequest(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("файл заведомо больше предела: запрос отправлять не нужно")
	})

	path := sparseFile(t, "huge.txt", uploadMaxBytes+1)

	result := listRun(t, stub.address(), commandLoad, path)

	assert.Equal(t, exitFailure, result.code)
	assert.Zero(t, stub.count())
	assert.Contains(t, result.stderr, path)
	assert.Contains(t, result.stderr, itoa(uploadMaxBytes+1))
	assert.Contains(t, result.stderr, itoa(uploadMaxBytes))
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoadMissingFileIsRejectedBeforeRequest(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("нужного файла нет: запрос отправлять не нужно")
	})

	path := filepath.Join(t.TempDir(), "нет-такого-файла.txt")

	result := listRun(t, stub.address(), commandLoad, path)

	assert.Equal(t, exitFailure, result.code)
	assert.Zero(t, stub.count())
	assert.Contains(t, result.stderr, path)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoadEmptyFileIsRejectedBeforeRequest(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("пустое содержимое сервис не примет: запрос отправлять не нужно")
	})

	result := listRun(t, stub.address(), commandLoad, writeTempFile(t, "empty.txt", ""))

	assert.Equal(t, exitFailure, result.code)
	assert.Zero(t, stub.count())
	assert.Contains(t, result.stderr, "пуст")
}

// Переменная окружения сильнее флага — тот же порядок приоритетов, что на сервисе.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestEnvironmentAddressWinsOverFlag(t *testing.T) {
	fromFlag := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("запрос обязан уйти на адрес из переменной")
	})
	fromEnv := newStub(t, func(w http.ResponseWriter, _ *http.Request) {
		//nolint:errdiscarded // Ответ тестового обработчика читает клиент, ошибке записи реагировать нечем.
		_, _ = w.Write([]byte(`{"meetings":[],"limit":50}`))
	})

	stored := validSession()

	result := runCLI(t, runConfig{address: fromFlag.address(), secrets: fixedSecrets{}, saved: &stored,
		env:  map[string]string{envAPIAddress: fromEnv.address()},
		args: []string{commandList}})

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.Equal(t, 1, fromEnv.count())
	assert.Zero(t, fromFlag.count())
}

// Границы ожидания заданы кодом: вопрос ждёт ответа модели дольше обычной выборки, иначе утилита
// бросала бы команду раньше, чем сервис успел бы ответить.
func TestHeavyCommandsWaitLongerThanOrdinaryOnes(t *testing.T) {
	t.Parallel()

	assert.Greater(t, heavyRequestTimeout, requestTimeout)
	// Ожидание вопроса обязано пережить серверный лимит обращения к модели (30 с) и лимит записи ответа.
	assert.Greater(t, heavyRequestTimeout, 30*time.Second)

	def, found := findCommand(commandChat)
	require.True(t, found)
	assert.True(t, def.heavy())

	def, found = findCommand(commandLoad)
	require.True(t, found)
	assert.True(t, def.heavy())

	for _, name := range []string{commandList, commandStatus, commandGet, commandFind, commandRetry, commandDelete} {
		def, found = findCommand(name)
		require.True(t, found)
		assert.False(t, def.heavy(), "команда %q ждёт обычный срок", name)
	}
}

// Превышение ожидания отличается от отказа сервиса: утилита обязана назвать адрес запроса и причину, а не
// выдать таймаут за ответ. Срок уменьшается параметром вызова, а не настройкой продукта.
func TestTimeoutIsReportedAsTransportFailure(t *testing.T) {
	t.Parallel()

	stub := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})

	client := &app{stdout: io.Discard, stderr: io.Discard, settings: settings{apiAddress: stub.address()}}

	response, err := client.send(commandStatus, "GET", apiPrefix+"/meetings/m-1/status", "token", nil,
		20*time.Millisecond)
	if response != nil {
		defer closeBody(response)
	}

	require.Error(t, err)

	var failure transportError
	require.ErrorAs(t, err, &failure)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), stub.address(), "адрес запроса называется")
	assert.NotContains(t, err.Error(), "token", "значение токена в тексте отказа не попадает")
}

// Отказ сервиса показывается его текстом на любой команде, и подсказка про вход к нему не примешивается:
// войти нужно только тогда, когда отказ касается токена.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestServiceRefusalOnEveryCommand(t *testing.T) {
	cases := []struct {
		command string
		args    []string
		path    string
	}{
		{command: commandList, path: "/meetings"},
		{command: commandStatus, args: []string{"m-1"}, path: "/meetings/m-1/status"},
		{command: commandGet, args: []string{"m-1"}, path: "/meetings/m-1/transcript"},
		{command: commandFind, args: []string{"слово"}, path: "/meetings/search"},
		{command: commandChat, args: []string{"m-1", "вопрос"}, path: "/meetings/m-1/question"},
		{command: commandRetry, args: []string{"m-1"}, path: "/meetings/m-1/retry"},
		{command: commandDelete, args: []string{"m-1"}, path: "/meetings/m-1"},
	}

	//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
			stub.refuse(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "сервис временно не доступен")

			result := listRun(t, stub.address(), append([]string{tc.command}, tc.args...)...)

			assert.Equal(t, exitFailure, result.code)
			assert.Contains(t, result.stderr, "сервис временно не доступен", "текст сервиса передаётся без изменений")
			assert.Contains(t, result.stderr, "SERVICE_UNAVAILABLE")
			assert.Contains(t, result.stderr, "503")
			assert.NotContains(t, result.stderr, commandLogin, "отказ не про токен: подсказка входа не нужна")
			assert.Equal(t, 1, stub.count(), "одной команде один запрос")
			assert.Equal(t, apiPrefix+tc.path, stub.last().path)
		})
	}
}

// Отказ по токену после обновления пары означает протухший сеанс: команда обязана предложить вход, иначе
// пользователь будет повторять её бесконечно.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestUnauthorizedAfterRefreshSuggestsLogin(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answers(errorReply("токен недействителен"),
		tokenPair("renewed-access", "renewed-refresh", 900),
		errorReply("токен недействителен"))

	stored := validSession()

	result := listRunCLIWith(t, stub.address(), &stored, commandList)

	require.Equal(t, exitFailure, result.code)
	require.Equal(t, 3, stub.count(), "повтор был ровно один")
	assert.Contains(t, result.stderr, "токен недействителен", "текст сервиса остаётся")
	assert.Contains(t, result.stderr, "выполните вход командой \"login\"", "отказ по токену объясняется входом")
}

// listRunCLIWith — прогон команды с переданным сеансом: проверка обновления токена требует известный
// сохранённый сеанс, который тест меняет сам.
func listRunCLIWith(t *testing.T, address string, stored *session, args ...string) runResult {
	t.Helper()

	return runCLI(t, runConfig{address: address, secrets: fixedSecrets{value: testPassword}, saved: stored, args: args})
}

func pathsOf(requests []capturedRequest) []string {
	paths := make([]string, 0, len(requests))
	for _, request := range requests {
		paths = append(paths, request.path)
	}

	return paths
}

// multipartPartOf разбирает принятую форму по имени части: проверка имени поля и побайтового содержимого.
func multipartPartOf(t *testing.T, request capturedRequest, field string) (fileName string, content []byte) {
	t.Helper()

	_, params, err := mime.ParseMediaType(request.contentType)
	require.NoError(t, err, "подставный сервис должен принять форму multipart")

	reader := multipart.NewReader(bytes.NewReader(request.body), params["boundary"])

	part, err := reader.NextPart()
	require.NoError(t, err)

	defer part.Close() //nolint:errcheck // разбор тестовых байтов.

	require.Equal(t, field, part.FormName())

	content, err = io.ReadAll(part)
	require.NoError(t, err)

	// Свой тип часть не объявляет: Go подставляет octet-stream, а сервис опознаёт содержимое по расширению
	// имени (internal/handler/meetings.go:70).
	assert.Contains(t, []string{"", "application/octet-stream"}, part.Header.Get("Content-Type"))

	return filepath.Base(part.FileName()), content
}

func itoa(value int64) string { return strconv.FormatInt(value, 10) }
