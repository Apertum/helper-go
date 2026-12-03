package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

// Сквозной прогон против собранного сервиса: команды утилиты вызываются тем же кодом, что и из main, а
// пароль даёт фикстура — чтение с терминала проверяет отдельный тест читателя. Без TEST_DATABASE_DSN
// прогон пропускается.

// Ожидание обработки рассчитано на mock-задержки (300 мс распознавание, 200 мс выжимка) с запасом на
// подъём процесса и очередь задач.
const (
	e2eWaitBudget = 60 * time.Second
	e2ePollPeriod = 300 * time.Millisecond
	e2eMeeting    = "план встречи.txt"
	e2eKeyword    = "расшифровки"
	e2eQuestion   = "какие решения приняли"
	e2eLogin      = "cli-tester"
)

func TestEndToEndAgainstBuiltService(t *testing.T) {
	dsn := mustDedicatedDatabaseDSN(t)
	service := startService(t, dsn)

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envAPIAddress, service.address)
	t.Setenv(envLogin, e2eLogin)

	var transcript strings.Builder

	require.Equal(t, exitOK, e2eCall(t, &transcript, commandStart), "регистрация не выполнена")

	sessionPath, err := sessionFiles.path()
	require.NoError(t, err)
	require.FileExists(t, sessionPath, "регистрация обязана сохранить сеанс")

	issued, err := sessionFiles.read()
	require.NoError(t, err)

	meetingID := e2eLoad(t, &transcript)
	require.Equal(t, models.TaskCompleted, mustE2eWaitStatus(t, &transcript, meetingID), "обработка не завершилась")

	output := e2eCommand(t, &transcript, commandList)
	require.Equal(t, exitOK, output.code)
	assert.Contains(t, output.stdout, meetingID, "список обязан содержать загруженную встречу")
	assert.Contains(t, output.stdout, e2eMeeting, "список обязан назвать исходный файл")

	output = e2eCommand(t, &transcript, commandGet, meetingID)
	require.Equal(t, exitOK, output.code, "транскрипция не получена")
	assert.Contains(t, output.stdout, e2eKeyword, "mock подписывает расшифровку своим текстом")

	output = e2eCommand(t, &transcript, commandFind, e2eKeyword)
	require.Equal(t, exitOK, output.code)
	assert.Contains(t, output.stdout, meetingID, "поиск обязан найти загруженную встречу")

	output = e2eCommand(t, &transcript, commandChat, meetingID, e2eQuestion)
	require.Equal(t, exitOK, output.code, "вопрос не обработан")
	assert.Contains(t, output.stdout, "по тексту встречи")

	// Повтор завершённой обработки — штатный отказ сервиса: он не выполняется и остаётся кодом 1.
	output = e2eCommand(t, &transcript, commandRetry, meetingID)
	assert.Equal(t, exitFailure, output.code, "повтор завершённой встречи не обязан выполняться")
	assert.NotEmpty(t, output.stderr, "причина отказа сервиса называется")

	require.Equal(t, exitOK, e2eCommand(t, &transcript, commandDelete, meetingID).code)
	require.Equal(t, exitOK, e2eCommand(t, &transcript, commandLogout).code)
	require.NoFileExists(t, sessionPath, "logout удаляет файл сеанса")

	// Артефакты прогона: ни пароля, ни токенов, ни строки подключения.
	logged := service.log()
	artifacts := map[string]string{"вывод утилиты": transcript.String(), "журнал сервиса": logged}
	secrets := []string{testPassword, dsn, issued.AccessToken, issued.RefreshToken}

	for name, artifact := range artifacts {
		for _, secret := range secrets {
			assert.NotContains(t, artifact, secret, "%s содержит секрет", name)
		}
	}
}

type e2eOutput struct {
	code   int
	stdout string
	stderr string
}

// e2eCommand выполняет команду тем же путём, что main, и возвращает её вывод; всё напечатанное за прогон
// остаётся в общем журнале проверки секретов.
func e2eCommand(t *testing.T, transcript *strings.Builder, args ...string) e2eOutput {
	t.Helper()

	var stdout, stderr strings.Builder

	code := run(args, &stdout, &stderr, fixedSecrets{value: testPassword})

	transcript.WriteString(stdout.String())
	transcript.WriteString(stderr.String())

	return e2eOutput{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func e2eCall(t *testing.T, transcript *strings.Builder, args ...string) int {
	t.Helper()

	return e2eCommand(t, transcript, args...).code
}

// e2eLoad загружает файл с диска и возвращает идентификатор встречи из ответа утилиты.
func e2eLoad(t *testing.T, transcript *strings.Builder) string {
	t.Helper()

	content := strings.Repeat("обсудили сроки и ответственных. ", 8)
	path := writeTempFile(t, e2eMeeting, content)

	output := e2eCommand(t, transcript, commandLoad, path)
	require.Equalf(t, exitOK, output.code, "загрузка не выполнена: %s", output.stderr)

	meetingID, found := labelValue(output.stdout, "встреча")
	require.Truef(t, found, "идентификатор встречи не напечатан: %s", output.stdout)

	return meetingID
}

// e2eWaitStatus опрашивает состояние обработки до терминального. `failed` возвращается как есть: отказ
// mock-клиентов виден тестом, а не прячется в ожидании.
func mustE2eWaitStatus(t *testing.T, transcript *strings.Builder, meetingID string) string {
	t.Helper()

	deadline := time.Now().Add(e2eWaitBudget)

	for {
		output := e2eCommand(t, transcript, commandStatus, meetingID)

		status, _ := labelValue(output.stdout, "статус")
		switch status {
		case models.TaskCompleted, models.TaskFailed:
			return status
		case "":
			require.Equalf(t, exitOK, output.code, "состояние встречи недоступно: %s", output.stderr)
		}

		if time.Now().After(deadline) {
			t.Fatalf("обработка встречи %s не завершилась за %s: %s", meetingID, e2eWaitBudget.String(),
				transcript.String())
		}

		time.Sleep(e2ePollPeriod)
	}
}

// labelValue читает значение подписанной строки вывода одиночной команды.
func labelValue(output, name string) (string, bool) {
	for line := range strings.SplitSeq(output, "\n") {
		value, found := strings.CutPrefix(line, name+": ")
		if found {
			return strings.TrimSpace(value), true
		}
	}

	return "", false
}
