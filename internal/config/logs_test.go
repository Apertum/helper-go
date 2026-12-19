package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// initLogs настраивает журналирование в подкаталог временного каталога — заодно проверяется
// создание каталога, — и возвращает буфер консоли с путём файла. Глобальный logrus
// восстанавливается в t.Cleanup, поэтому тесты не должны идти параллельно.
func initLogs(t *testing.T, level string) (console *bytes.Buffer, path string) {
	t.Helper()

	path = filepath.Join(t.TempDir(), "nested", "app.log")
	logFilePath = path
	console = &bytes.Buffer{}

	old := logrus.StandardLogger()
	oldOut, oldFormatter, oldLevel := old.Out, old.Formatter, old.Level

	t.Cleanup(func() {
		// Файл закрывается до уборки временного каталога: открытым он оставался бы занятым, а Windows
		// не даёт удалить файл, открытый процессом. Очистки снимаются в обратном порядке, поэтому эта
		// опережает удаление каталога, зарегистрированное t.TempDir().
		if logFile != nil {
			require.NoError(t, logFile.Close())

			logFile = nil
		}

		logrus.SetOutput(oldOut)
		logrus.SetFormatter(oldFormatter)
		logrus.SetLevel(oldLevel)
		logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
	})

	logrus.SetOutput(console)
	require.NoError(t, LogsInit(level))

	return console, path
}

// fileRecords читает файл логов как набор JSON-записей. Отсутствующий файл означает «записей нет».
func fileRecords(t *testing.T, path string) []map[string]any {
	t.Helper()

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	require.NoError(t, err)

	var records []map[string]any

	for line := range bytes.Lines(data) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}

		var record map[string]any
		require.NoErrorf(t, json.Unmarshal(line, &record), "строка файла логов не является JSON: %s", line)
		records = append(records, record)
	}

	return records
}

//nolint:paralleltest // тест подменяет общее состояние процесса (вывод журнала, каталог) — параллельные проверки перетирают его.
func TestLogsInitWritesBothSinks(t *testing.T) {
	console, path := initLogs(t, defaultLogLevel)

	logrus.WithError(errors.New("отказ подключения")).WithField("host", "localhost").Info("проверка базы")

	assert.Contains(t, console.String(), "[I]")
	assert.Contains(t, console.String(), `"проверка базы"`)
	assert.Contains(t, console.String(), "error=отказ подключения", "поля записи обязаны быть видны в консоли")
	assert.Contains(t, console.String(), "host=localhost")

	records := fileRecords(t, path)
	require.Len(t, records, 1)
	assert.Equal(t, "проверка базы", records[0]["msg"])
	assert.Equal(t, "info", records[0]["level"])
	assert.Equal(t, "отказ подключения", records[0]["error"])
	assert.Equal(t, "localhost", records[0]["host"])
}

//nolint:paralleltest // тест подменяет общее состояние процесса (вывод журнала, каталог) — параллельные проверки перетирают его.
func TestLogsDebugLevelGoesToConsoleOnly(t *testing.T) {
	console, path := initLogs(t, "debug")

	logrus.Debug("отладочная запись")

	assert.Contains(t, console.String(), "отладочная запись")
	assert.Empty(t, fileRecords(t, path), "уровень debug в файл не пишется")
}

//nolint:paralleltest // тест подменяет общее состояние процесса (вывод журнала, каталог) — параллельные проверки перетирают его.
func TestLogsDefaultLevelHidesDebug(t *testing.T) {
	console, path := initLogs(t, defaultLogLevel)

	logrus.Debug("отладочная запись")
	logrus.Info("заметная запись")

	assert.NotContains(t, console.String(), "отладочная запись")
	assert.Contains(t, console.String(), "заметная запись")

	records := fileRecords(t, path)
	require.Len(t, records, 1)
	assert.Equal(t, "заметная запись", records[0]["msg"])
}

//nolint:paralleltest // тест подменяет общее состояние процесса (вывод журнала, каталог) — параллельные проверки перетирают его.
func TestLogsTraceLevelShowsDebugInConsole(t *testing.T) {
	console, path := initLogs(t, "trace")

	logrus.Trace("трассировка")
	logrus.Debug("отладка")

	assert.Contains(t, console.String(), "трассировка")
	assert.Contains(t, console.String(), "отладка")
	assert.Empty(t, fileRecords(t, path))
}

func TestLogsInitRejectsUnknownLevel(t *testing.T) {
	t.Parallel()

	err := LogsInit("verbose")

	require.Error(t, err)
	assert.Contains(t, err.Error(), EnvLogLevel)
	assert.Contains(t, err.Error(), "verbose")
	assert.Contains(t, err.Error(), "debug, info, trace")
}

func TestConsoleFormatterFormat(t *testing.T) {
	t.Parallel()

	entry := &logrus.Entry{
		Time:    time.Date(2026, 12, 1, 15, 4, 5, 120_000_000, time.UTC),
		Level:   logrus.WarnLevel,
		Message: "много попыток",
		Data:    logrus.Fields{"zeta": 2, "alpha": "первый"},
	}

	line, err := (&consoleFormatter{}).Format(entry)

	require.NoError(t, err)
	assert.Equal(t, "01.12_15:04:05.120 [W] \"много попыток\" alpha=первый zeta=2\n", string(line))
}
