package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Тесты собираются вокруг run: разбор, настройки, клиент и вывод проверяются вместе, как их видит
// пользователь, а не по отдельности через экспортируемые функции (design D9). Терминал не подменяется:
// команды входа получают пароль фикстурой secretReader, а чтение с терминала проверяет тест читателя.

// allCommandNames — набор команд, который справка обязана перечислить полностью.
var allCommandNames = []string{
	commandStart, commandLogin, commandLogout, commandLoad, commandList, commandStatus, commandGet,
	commandFind, commandChat, commandRetry, commandDelete,
}

// testPassword — значение, известное тесту: именно поэтому его отсутствие в выводе проверяемо.
const testPassword = "secret-password-value"

// runConfig — параметры прогона утилиты. Значения настроек задаёт тест целиком: окружение разработчика
// с подставленным .env иначе подменило бы адрес и каталог сеанса.
type runConfig struct {
	address string
	secrets secretReader
	saved   *session
	env     map[string]string
	args    []string
}

type runResult struct {
	code   int
	stdout string
	stderr string
}

// runCLI выполняет команду в изолированном каталоге сеанса. Адрес подставного сервиса передаётся так же,
// как его передаёт пользователь — флагом сразу за именем команды.
func runCLI(t *testing.T, cfg runConfig) runResult {
	t.Helper()

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envAPIAddress, "")
	t.Setenv(envLogin, "")

	for name, value := range cfg.env {
		t.Setenv(name, value)
	}

	if cfg.saved != nil {
		require.NoError(t, sessionFiles.save(*cfg.saved))
	}

	var stdout, stderr strings.Builder

	code := run(withAddress(cfg), &stdout, &stderr, cfg.secrets)

	return runResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// withAddress вставляет флаг адреса сразу за именем команды: порядок флагов разбирается так же, как в
// настоящей командной строке.
func withAddress(cfg runConfig) []string {
	if cfg.address == "" || len(cfg.args) == 0 {
		return cfg.args
	}

	args := make([]string, 0, len(cfg.args)+2)
	args = append(args, cfg.args[0], flagAPIAddress, cfg.address)

	return append(args, cfg.args[1:]...)
}

// listRun — прогон команды с действующим сеансом: большинство команд без токена не доходит до сервиса.
func listRun(t *testing.T, address string, args ...string) runResult {
	t.Helper()

	stored := validSession()

	return runCLI(t, runConfig{address: address, secrets: fixedSecrets{value: testPassword}, saved: &stored, args: args})
}

// accountRun — прогон команды входа: логин берётся из переменной окружения, пароль — из фикстуры.
func accountRun(t *testing.T, address string, args ...string) runResult {
	t.Helper()

	return runCLI(t, runConfig{
		address: address,
		secrets: fixedSecrets{value: testPassword},
		env:     map[string]string{envLogin: "tester"},
		args:    args,
	})
}

func validSession() session {
	return session{
		Login:           "tester",
		AccessToken:     "access-token-value",
		RefreshToken:    "refresh-token-value",
		AccessExpiresAt: time.Now().Add(time.Hour),
	}
}

type fixedSecrets struct{ value string }

func (f fixedSecrets) readSecret(string) (string, error) { return f.value, nil }

type failingSecrets struct{ err error }

func (f failingSecrets) readSecret(string) (string, error) { return "", f.err }

type recordingSecrets struct {
	prompts []string
	value   string
}

func (r *recordingSecrets) readSecret(prompt string) (string, error) {
	r.prompts = append(r.prompts, prompt)

	return r.value, nil
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestHelpListsEveryCommand(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("справка не должна обращаться к сервису")
	})

	for _, arg := range []string{"-h", "--help", "help"} {
		result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, args: []string{arg}})

		assert.Equal(t, exitOK, result.code, "справка — штатный исход")

		for _, name := range allCommandNames {
			assert.Contains(t, result.stdout, name, "команда %s должна быть в справке", name)
		}
	}

	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestCommandHelpPrintsWithoutService(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("справка команды не должна обращаться к сервису")
	})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, args: []string{commandList, "-h"}})

	assert.Equal(t, exitOK, result.code)
	assert.Contains(t, result.stdout, "Использование: "+binaryName+" "+commandList)
	assert.Contains(t, result.stdout, envAPIAddress)
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestEmptyArgumentsPrintUsage(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}})

	assert.Equal(t, exitOK, result.code)
	assert.Contains(t, result.stdout, "Использование:")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestUnknownCommandIsUsageError(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, args: []string{"transcript", "123"}})

	assert.Equal(t, exitUsage, result.code)
	assert.Contains(t, result.stderr, "неизвестная команда")

	for _, name := range allCommandNames {
		assert.Contains(t, result.stderr, name, "отказ обязан перечислить доступные команды")
	}
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestFlagFirstArgumentIsUsageError(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{},
		args: []string{flagAPIAddress, "http://127.0.0.1:9090", commandList}})

	assert.Equal(t, exitUsage, result.code)
	assert.Contains(t, result.stderr, "первым аргументом")
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestMissingRequiredArgumentIsUsageError(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, args: []string{commandStatus}})

	assert.Equal(t, exitUsage, result.code)
	assert.Contains(t, result.stderr, commandStatus)
	assert.Contains(t, result.stderr, "<идентификатор встречи>")
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestTooManyArgumentsIsUsageError(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{},
		args: []string{commandGet, "id", "лишний"}})

	assert.Equal(t, exitUsage, result.code)
	assert.Contains(t, result.stderr, "лишний аргумент")
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestPasswordNotAllowedAsFlag(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("разбор отказал — запрос отправлен быть не мог")
	})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{value: testPassword},
		env: map[string]string{envLogin: "tester"}, args: []string{commandLogin, "-p", testPassword}})

	assert.Equal(t, exitUsage, result.code, "флага пароля у утилиты нет")
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestPasswordPromptNamesAccount(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})

	secrets := &recordingSecrets{value: testPassword}

	result := runCLI(t, runConfig{address: stub.address(), secrets: secrets,
		env: map[string]string{envLogin: "tester"}, args: []string{commandLogin}})

	assert.Equal(t, exitFailure, result.code, "без ответа сервиса вход не выполнен")
	require.Len(t, secrets.prompts, 1)
	assert.Contains(t, secrets.prompts[0], "tester")
	assert.NotContains(t, secrets.prompts[0], testPassword)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoginSendsCredentialsAndSavesSession(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"id": "user-1", "login": "tester", "access_token": "access-token-value",
		"refresh_token": "refresh-token-value", "expires_in": 900, "refresh_expires_in": 259200,
	})

	result := accountRun(t, stub.address(), commandLogin)

	require.Equal(t, exitOK, result.code, result.stderr)
	require.Equal(t, 1, stub.count())

	request := stub.last()
	assert.Equal(t, http.MethodPost, request.method)
	assert.Equal(t, apiPrefix+"/auth/login", request.path)
	assert.Empty(t, request.authorization, "вход выполняется без токена")

	var sent credentials
	require.NoError(t, json.Unmarshal(request.body, &sent))
	assert.Equal(t, credentials{Login: "tester", Password: testPassword}, sent)

	stored, err := sessionFiles.read()
	require.NoError(t, err)
	assert.Equal(t, "access-token-value", stored.AccessToken)
	assert.False(t, stored.AccessExpiresAt.IsZero(), "срок токена доступа сохраняется")
	assert.Empty(t, result.stderr)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestStartRegistersAndSavesSession(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusCreated, map[string]any{
		"id": "user-1", "login": "tester", "access_token": "a", "refresh_token": "r", "expires_in": 900,
	})

	result := accountRun(t, stub.address(), commandStart)

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.Equal(t, apiPrefix+"/auth/register", stub.last().path)

	stored, err := sessionFiles.read()
	require.NoError(t, err)
	assert.Equal(t, "tester", stored.Login)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoginRefusesToAskPasswordWhenStorageUnavailable(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("без хранилища сеанса запрос входа отправлять не нужно")
	})

	// Каталог сеанса выведен в путь внутри обычного файла: создать его нельзя, и это тот случай, когда
	// токен некуда сохранить.
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(blocker, []byte("file"), 0o600))

	secrets := &recordingSecrets{value: testPassword}

	result := runCLI(t, runConfig{address: stub.address(), secrets: secrets,
		env:  map[string]string{envLogin: "tester", "XDG_CONFIG_HOME": filepath.Join(blocker, "config")},
		args: []string{commandLogin}})

	assert.Equal(t, exitFailure, result.code)
	assert.Empty(t, secrets.prompts, "пароль не спрашивается, когда его некуда сохранить")
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoginWithoutPasswordInputFails(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("при неотвеченном приглашении запроса быть не должно")
	})

	result := runCLI(t, runConfig{address: stub.address(), secrets: failingSecrets{err: errPasswordNeedsTerminal},
		env: map[string]string{envLogin: "tester"}, args: []string{commandLogin}})

	assert.Equal(t, exitFailure, result.code)
	assert.Contains(t, result.stderr, "терминала")
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestRegistrationConflictShowsServiceText(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.refuse(http.StatusConflict, "CONFLICT_ERROR", "логин уже занят")

	result := accountRun(t, stub.address(), commandStart)

	assert.Equal(t, exitFailure, result.code)
	assert.Contains(t, result.stderr, "логин уже занят")
	assert.Contains(t, result.stderr, "CONFLICT_ERROR")

	_, err := sessionFiles.read()
	assert.ErrorIs(t, err, errNoSession, "неудачная регистрация сеанс не создаёт")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestListSendsAuthorizedRequestAndPrintsTable(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meetings": []map[string]any{
			{"meeting_id": "m-2", "source_name": "вторая.txt", "created_at": "2026-12-01T10:00:00Z",
				"status": "completed", "summary": "выжимка второй встречи"},
			{"meeting_id": "m-1", "source_name": "первая.txt", "created_at": "2026-11-30T09:00:00Z",
				"status": "queued"},
		},
		"limit": 50,
	})

	result := listRun(t, stub.address(), commandList)

	require.Equal(t, exitOK, result.code, result.stderr)

	request := stub.last()
	assert.Equal(t, http.MethodGet, request.method)
	assert.Equal(t, apiPrefix+"/meetings", request.path)
	assert.Equal(t, "Bearer access-token-value", request.authorization)

	header, first, rest := firstThreeLines(result.stdout)
	assert.Contains(t, header, "идентификатор")
	assert.Contains(t, first, "m-2")
	assert.Contains(t, rest, "m-1")
	assert.NotContains(t, rest, "…", "короткие значения не обрезаются")
	assert.Empty(t, result.stderr, "в успешном списке диагностики быть не должно")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestListColumnsKeepOrderDespiteAnswerFields(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meetings": []map[string]any{{"summary": "выжимка", "status": "completed",
			"created_at": "2026-12-01T10:00:00Z", "source_name": "a.txt", "meeting_id": "m-1"}},
		"limit": 50,
	})

	result := listRun(t, stub.address(), commandList)

	require.Equal(t, exitOK, result.code, result.stderr)

	header, _, _ := firstThreeLines(result.stdout)

	positions := []int{
		strings.Index(header, "идентификатор"),
		strings.Index(header, "создана"),
		strings.Index(header, "статус"),
		strings.Index(header, "файл"),
		strings.Index(header, "выжимка"),
	}

	for i := 1; i < len(positions); i++ {
		require.NotEqual(t, -1, positions[i], "колонка %d не найдена в шапке: %s", i, header)
		assert.Less(t, positions[i-1], positions[i], "порядок колонок нарушен: %s", header)
	}
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestEmptyListIsNotAnError(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{"meetings": []map[string]any{}, "limit": 50})

	result := listRun(t, stub.address(), commandList)

	assert.Equal(t, exitOK, result.code)
	assert.Empty(t, result.stdout)
	assert.Contains(t, result.stderr, "встреч нет")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestTruncatedSelectionIsStated(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meetings": []map[string]any{{"meeting_id": "m-1", "status": "completed"}},
		"limit":    1,
	})

	result := listRun(t, stub.address(), commandList)

	assert.Equal(t, exitOK, result.code)
	assert.Contains(t, result.stderr, "показаны первые 1")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLongSummaryIsClippedAndIdentifierIsNot(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meetings": []map[string]any{{"meeting_id": "m-1", "source_name": "a.txt", "status": "completed",
			"summary": strings.Repeat("д", cellSummaryRunes+20)}},
		"limit": 50,
	})

	result := listRun(t, stub.address(), commandList)

	require.Equal(t, exitOK, result.code, result.stderr)

	_, row, _ := firstThreeLines(result.stdout)

	assert.Contains(t, row, ellipsis)
	assert.Contains(t, row, "m-1", "идентификатор обрезке не подлежит")

	// Ширина строки списка ограничена суммой колонок и разделителей: выжимка обрезается по своей, а
	// идентификатор в неё не лезет.
	listWidth := cellIDRunes + cellNameRunes + cellWhenRunes + cellStatusRunes + cellSummaryRunes + cellGap*4
	assert.LessOrEqual(t, len([]rune(row)), listWidth+len(ellipsis))
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestStatusPrintsFailReason(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meeting_id": "m-1", "status": "failed", "created_at": "2026-12-01T10:00:00Z",
		"status_changed_at": "2026-12-01T10:05:00Z", "fail_reason": "речевой клиент не ответил",
	})

	result := listRun(t, stub.address(), commandStatus, "m-1")

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.Equal(t, apiPrefix+"/meetings/m-1/status", stub.last().path)
	assert.Contains(t, result.stdout, "failed")
	assert.Contains(t, result.stdout, "речевой клиент не ответил")
	assert.Contains(t, result.stdout, "2026-12-01 10:05:00")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestStatusWithoutFailReasonOmitsIt(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meeting_id": "m-1", "status": "completed", "created_at": "2026-12-01T10:00:00Z",
		"status_changed_at": "2026-12-01T10:05:00Z",
	})

	result := listRun(t, stub.address(), commandStatus, "m-1")

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.NotContains(t, result.stdout, "причина отказа")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestTranscriptPrintedVerbatim(t *testing.T) {
	transcript := "первая реплика\nвторая реплика\n\nтретья после пустой строки"

	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meeting_id": "m-1", "transcript": transcript, "provider": "mock",
		"created_at": "2026-12-01T10:00:00Z",
	})

	result := listRun(t, stub.address(), commandGet, "m-1")

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.Equal(t, transcript, result.stdout, "текст выводится без обрамления и без изменения переносов")
	assert.Empty(t, result.stderr, "служебных полей ответа в выводе быть не должно")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestFindEscapesKeywordAndPrintsMatches(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"matches": []map[string]any{{"meeting_id": "m-1", "created_at": "2026-12-01T10:00:00Z",
			"status": "completed", "excerpt": "...бюджет..."}},
		"limit": 50,
	})

	result := listRun(t, stub.address(), commandFind, "бюджет проект")

	require.Equal(t, exitOK, result.code, result.stderr)

	request := stub.last()
	assert.Equal(t, apiPrefix+"/meetings/search", request.path)
	assert.Contains(t, request.rawQuery, "%D0%B1%D1%8E%D0%B4%D0%B6%D0%B5%D1%82")
	assert.Contains(t, result.stdout, "бюджет")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestFindWithoutMatchesIsNotAnError(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{"matches": []map[string]any{}, "limit": 50})

	result := listRun(t, stub.address(), commandFind, "нет-такого")

	assert.Equal(t, exitOK, result.code)
	assert.Empty(t, result.stdout)
	assert.Contains(t, result.stderr, "совпадений нет")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestChatSendsQuestionAndPrintsAnswer(t *testing.T) {
	const question = "какие решения приняли"

	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{"meeting_id": "m-1", "answer": "решили собрать отчёт"})

	result := listRun(t, stub.address(), commandChat, "m-1", question)

	require.Equal(t, exitOK, result.code, result.stderr)

	request := stub.last()
	assert.Equal(t, http.MethodPost, request.method)
	assert.Equal(t, apiPrefix+"/meetings/m-1/question", request.path)

	var sent questionRequest
	require.NoError(t, json.Unmarshal(request.body, &sent))
	assert.Equal(t, question, sent.Question)

	assert.Equal(t, "решили собрать отчёт\n", result.stdout)
	assert.NotContains(t, result.stderr, question, "текст вопроса в диагностике не нужен")
	assert.Equal(t, 1, stub.count(), "одной команде — один запрос")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestRetryOnCompletedMeetingFailsWithServiceText(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.refuse(http.StatusConflict, "CONFLICT_ERROR", "повтор обработки не требуется")

	result := listRun(t, stub.address(), commandRetry, "m-1")

	assert.Equal(t, exitFailure, result.code)
	assert.Contains(t, result.stderr, "повтор обработки не требуется")
	assert.Contains(t, result.stderr, "CONFLICT_ERROR")
	assert.Contains(t, result.stderr, strconv.Itoa(http.StatusConflict))
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestDeleteConfirmationAndCode(t *testing.T) {
	stub := newStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	result := listRun(t, stub.address(), commandDelete, "m-1")

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.Equal(t, http.MethodDelete, stub.last().method)
	assert.Equal(t, apiPrefix+"/meetings/m-1", stub.last().path)
	assert.Contains(t, result.stdout, "m-1")
	assert.Empty(t, result.stderr)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestNotFoundShowsServiceTextCodeAndStatus(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.refuse(http.StatusNotFound, "NOT_FOUND", "встреча не найдена")

	result := listRun(t, stub.address(), commandGet, "m-unknown")

	assert.Equal(t, exitFailure, result.code)
	assert.Contains(t, result.stderr, "встреча не найдена")
	assert.Contains(t, result.stderr, "NOT_FOUND")
	assert.Contains(t, result.stderr, strconv.Itoa(http.StatusNotFound))
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestPayloadTooLargeShowsServiceText(t *testing.T) {
	file := writeTempFile(t, "запись.txt", strings.Repeat("a", 16))

	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.refuse(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "размер содержимого превышает предел")

	result := listRun(t, stub.address(), commandLoad, file)

	assert.Equal(t, exitFailure, result.code)
	assert.Contains(t, result.stderr, "размер содержимого превышает предел")
	assert.Contains(t, result.stderr, strconv.Itoa(http.StatusRequestEntityTooLarge))
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestNonEnvelopeFailureShownAsIs(t *testing.T) {
	body := "<html><body><h1>Bad Gateway</h1></body></html>"

	stub := newStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, body)
	})

	result := listRun(t, stub.address(), commandList)

	assert.Equal(t, exitFailure, result.code)
	assert.Contains(t, result.stderr, strconv.Itoa(http.StatusBadGateway))
	assert.Contains(t, result.stderr, body)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestMissingSessionHintsLogin(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("без сохранённого сеанса запрос к сервису отправлять не нужно")
	})

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{}, args: []string{commandList}})

	assert.Equal(t, exitFailure, result.code)
	assert.Contains(t, result.stderr, commandLogin)
	assert.Zero(t, stub.count())
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestTokensAndPasswordStayOutOfOutput(t *testing.T) {
	stub := newStub(t, func(http.ResponseWriter, *http.Request) {})
	stub.answer(http.StatusOK, map[string]any{
		"meeting_id": "m-1", "transcript": "текст встречи", "provider": "mock",
		"created_at": "2026-12-01T10:00:00Z",
	})

	stored := validSession()

	result := runCLI(t, runConfig{address: stub.address(), secrets: fixedSecrets{value: testPassword},
		saved: &stored, args: []string{commandGet, "m-1"}})

	require.Equal(t, exitOK, result.code, result.stderr)
	assert.NotContains(t, result.stderr, stored.AccessToken)
	assert.NotContains(t, result.stderr, stored.RefreshToken)
	assert.NotContains(t, result.stdout, testPassword)
	assert.NotContains(t, result.stderr, testPassword)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestOneCommandMakesOneRequest(t *testing.T) {
	cases := []struct {
		name string
		args []string
		path string
	}{
		{name: commandList, args: []string{commandList}, path: apiPrefix + "/meetings"},
		{name: commandStatus, args: []string{commandStatus, "m-1"}, path: apiPrefix + "/meetings/m-1/status"},
		{name: commandGet, args: []string{commandGet, "m-1"}, path: apiPrefix + "/meetings/m-1/transcript"},
		{name: commandRetry, args: []string{commandRetry, "m-1"}, path: apiPrefix + "/meetings/m-1/retry"},
		{name: commandDelete, args: []string{commandDelete, "m-1"}, path: apiPrefix + "/meetings/m-1"},
	}

	//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStub(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})

			result := listRun(t, stub.address(), tc.args...)

			require.Equal(t, exitOK, result.code, result.stderr)
			require.Equal(t, 1, stub.count())
			assert.Equal(t, tc.path, stub.last().path)
		})
	}
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestMeetingIdentifierIsEscapedInPath(t *testing.T) {
	stub := newStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	result := listRun(t, stub.address(), commandDelete, "m-1/../m-2")

	require.Equal(t, exitOK, result.code, result.stderr)
	// Идентификатор обязан уйти в пути экранированным: иначе «..» в нём меняет маршрут запроса.
	assert.Equal(t, apiPrefix+"/meetings/m-1%2F..%2Fm-2", stub.last().escapedPath)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestInvalidAddressIsRejectedBeforeNetwork(t *testing.T) {
	result := runCLI(t, runConfig{address: "", secrets: fixedSecrets{},
		env: map[string]string{envAPIAddress: "localhost:8080"}, args: []string{commandList}})

	assert.Equal(t, exitUsage, result.code)
	assert.Contains(t, result.stderr, envAPIAddress)
	assert.Contains(t, result.stderr, flagAPIAddress)
	assert.Contains(t, result.stderr, "переменной окружения")
}
