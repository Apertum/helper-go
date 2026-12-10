package config

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirupsen/logrus"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Лимиты файла логов зафиксированы кодом и не настраиваются.
const (
	logDirPerm    = 0o750 // права каталога логов
	logMaxSizeMB  = 1     // размер одного файла до ротации
	logMaxAgeDay  = 7     // сколько дней хранить архивные файлы
	logMaxBackups = 3     // сколько архивных файлов держать сверх текущего
	logTimeLayout = "02.01_15:04:05.000"
)

// Путь файла логов — непубличная переменная: тестам нужен свой каталог, а новой настройки у
// процесса быть не должно.
var logFilePath = filepath.Join("logs", "app.log")

// logFile — открытый приёмник журнала. Переменная нужна, чтобы повторный LogsInit закрыл прежний
// файл: открытым он остаётся занятым, а Windows не даёт удалить каталог с занятым файлом.
var logFile *lumberjack.Logger

// LogsInit настраивает журналирование: человекочитаемая консоль и JSON-файл с ротацией.
//
// Вызывается после разбора конфигурации — до него пишет logrus дефолтным форматом. Повторный вызов
// заменяет прежние настройки, а не копит приёмники. Ошибка возвращается, если каталог логов создать
// не удалось: продолжение работы без файла логов означало бы потерю диагностики.
func LogsInit(level string) error {
	lvl, err := parseLevel(level)
	if err != nil {
		return err
	}

	if err = os.MkdirAll(filepath.Dir(logFilePath), logDirPerm); err != nil {
		return fmt.Errorf("создание каталога логов %s: %w", filepath.Dir(logFilePath), err)
	}

	// Прежний файл закрывается до смены приёмника: открытым он оставался бы занятым до выхода
	// процесса, и повторный вызов копировал бы дескрипторы вместо замены приёмника.
	if logFile != nil {
		if err = logFile.Close(); err != nil {
			return fmt.Errorf("закрытие прежнего файла логов: %w", err)
		}
	}

	logFile = &lumberjack.Logger{
		Filename:   logFilePath,
		MaxSize:    logMaxSizeMB,
		MaxAge:     logMaxAgeDay,
		MaxBackups: logMaxBackups,
		Compress:   true,
		LocalTime:  true,
	}

	logrus.SetLevel(lvl)
	logrus.SetFormatter(&consoleFormatter{})

	// Хук ставится один: ReplaceHooks убирает предыдущие, иначе повторный вызов дублировал бы записи.
	logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
	logrus.AddHook(&jsonFileHook{
		out: logFile,
		// Отладочные уровни в файл не пишутся: он остаётся журналом значимых событий.
		levels: []logrus.Level{
			logrus.PanicLevel,
			logrus.FatalLevel,
			logrus.ErrorLevel,
			logrus.WarnLevel,
			logrus.InfoLevel,
		},
	})

	return nil
}

// parseLevel переводит значение настройки LOG_LEVEL в уровень logrus. Допустимые значения заданы
// logLevels; неизвестное значение — ошибка, а не молчаливое понижение до значения по умолчанию.
func parseLevel(level string) (logrus.Level, error) {
	var lvl logrus.Level

	switch strings.ToLower(level) {
	case "debug":
		lvl = logrus.DebugLevel
	case defaultLogLevel:
		lvl = logrus.InfoLevel
	case "trace":
		lvl = logrus.TraceLevel
	default:
		return lvl, fmt.Errorf("%w: %s=%q — допустимые значения %s", errSettingValue, EnvLogLevel, level, strings.Join(logLevels, ", "))
	}

	return lvl, nil
}

// consoleFormatter печатает запись одной строкой: время, коротко уровень, сообщение и поля.
//
// В отличие от формата эталона, поля выводятся тоже — иначе причину ошибки приходится дублировать
// в тексте сообщения.
type consoleFormatter struct{}

// Format реализует logrus.Formatter.
func (*consoleFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	var sb strings.Builder

	sb.WriteString(entry.Time.Format(logTimeLayout))
	fmt.Fprintf(&sb, " [%s] %q", levelMark(entry.Level), entry.Message)

	for _, key := range slices.Sorted(maps.Keys(entry.Data)) {
		fmt.Fprintf(&sb, " %s=%v", key, entry.Data[key])
	}

	sb.WriteByte('\n')

	return []byte(sb.String()), nil
}

// levelMark даёт одну букву уровня: I, W, E и так далее.
func levelMark(level logrus.Level) string {
	mark := level.String()
	if mark == "" {
		return "?"
	}

	return strings.ToUpper(mark[:1])
}

// jsonFileHook дублирует записи указанного уровня в файл в формате JSON.
type jsonFileHook struct {
	out    io.Writer
	levels []logrus.Level
}

// Levels реализует logrus.Hook.
func (h *jsonFileHook) Levels() []logrus.Level {
	return h.levels
}

// Fire реализует logrus.Hook.
func (h *jsonFileHook) Fire(entry *logrus.Entry) error {
	line, err := (&logrus.JSONFormatter{}).Format(entry)
	if err != nil {
		return fmt.Errorf("форматирование записи в файл логов: %w", err)
	}

	if _, err = h.out.Write(line); err != nil {
		return fmt.Errorf("запись в файл логов %s: %w", logFilePath, err)
	}

	return nil
}
