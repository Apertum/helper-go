// Package config разбирает настройки запуска сервиса.
//
// Источники для каждой настройки: переменная окружения, флаг командной строки и значение по
// умолчанию. Порядок старшинства — непустая переменная окружения, затем явно переданный флаг
// (флаг, совпадающий со значением по умолчанию, явным не считается), затем значение по умолчанию.
// Уровень журналирования задаётся только переменной окружения.
//
// Разбор не выполняет побочных действий: ни файлов, ни каталогов, ни сетевых соединений. Он же
// отбраковывает значения, с которыми запуск продолжать нельзя, называя в ошибке настройку, её
// источник и причину. Строка подключения в тексты ошибок не попадает.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
)

// Имена переменных окружения, которые читает пакет.
const (
	EnvAddress        = "RUN_ADDRESS"
	EnvDatabaseDSN    = "DATABASE_DSN"
	EnvMigrationsPath = "MIGRATIONS_PATH"
	EnvLogLevel       = "LOG_LEVEL"
	EnvJWTSigningKey  = "JWT_SIGNING_KEY"
	// EnvSpeechProvider и EnvLLMProvider — имена настроек выбора клиентов внешних сервисов.
	// Значение выбирает реализацию, а не адрес: сетевых адресов у процесса нет.
	EnvSpeechProvider = "SPEECH_PROVIDER"
	EnvLLMProvider    = "LLM_PROVIDER"
)

// Значения по умолчанию и границы проверки адреса.
const (
	defaultAddress        = ":8080"
	defaultMigrationsPath = "migrations"
	defaultLogLevel       = "info"

	minPort = 1
	maxPort = 65535

	// defaultProvider — единственная доступная реализация внешнего клиента: заглушка. Настройка
	// оставлена как точка расширения, чтобы вызывающий код не переписывался при появлении настоящего
	// клиента (design D7).
	defaultProvider = "mock"
)

// minSigningKeyLen — нижняя граница длины ключа подписи токенов в байтах. Значение равно длине
// ключа HMAC-SHA256: более короткий ключ означал бы перебор вместо стойкости подписи.
const minSigningKeyLen = 32

// logLevels — значения, принимаемые настройкой LOG_LEVEL.
var logLevels = []string{"debug", "info", "trace"}

// providerValues — значения, принимаемые настройками выбора клиентов. Одно: заглушка.
var providerValues = []string{defaultProvider}

// Причины отказа разбора настроек: ошибка определяется статически, а конкретика — имя настройки,
// её источник, значение и допустимый перечень — добавляется в тексте вызова. Так отказ остаётся
// читаемым для оператора и различимым для вызывающего кода через errors.Is.
var (
	errSettingRequired = errors.New("обязательная настройка не задана")
	errSettingValue    = errors.New("значение настройки не подходит")
	errAddressFormat   = errors.New("адрес слушателя разобран неверно")
	errPortRange       = errors.New("порт слушателя вне допустимого диапазона")
	errSigningKeyShort = errors.New("ключ подписи токенов короче допустимого")
)

// Config содержит настройки запуска процесса.
type Config struct {
	// Address — адрес HTTP-сервера. Флаг: -a | ENV: RUN_ADDRESS | по умолчанию ":8080".
	Address string
	// DatabaseDSN — строка подключения к PostgreSQL. Флаг: -d | ENV: DATABASE_DSN | обязателен.
	DatabaseDSN string
	// MigrationsPath — каталог файлов миграций. Флаг: -m | ENV: MIGRATIONS_PATH | по умолчанию "migrations".
	MigrationsPath string
	// LogLevel — уровень журналирования. ENV: LOG_LEVEL | по умолчанию "info" | флага нет.
	LogLevel string
	// JWTSigningKey — ключ подписи токенов. Флаг: -j | ENV: JWT_SIGNING_KEY | обязателен, не короче
	// minSigningKeyLen байт. Значение в тексты ошибок не попадает.
	JWTSigningKey string
	// SpeechProvider — реализация распознавания речи. Флаг: -sp | ENV: SPEECH_PROVIDER | по умолчанию
	// defaultProvider; иных допустимых значений пока нет.
	SpeechProvider string
	// LLMProvider — реализация текстовой модели. Флаг: -lp | ENV: LLM_PROVIDER | по умолчанию
	// defaultProvider.
	LLMProvider string
}

// LoadFromEnvironment разбирает аргументы процесса и окружение процесса.
func LoadFromEnvironment() (*Config, error) {
	return Load(os.Args[1:])
}

// Load разбирает args и окружение, возвращая готовые настройки или ошибку валидации.
//
// При ошибке настройки не возвращаются: вызывающий код не должен успеть применить половину
// разобранных значений.
func Load(args []string) (*Config, error) {
	fs := flag.NewFlagSet("helper", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	address := fs.String("a", defaultAddress, "адрес HTTP-сервера (переопределяет "+EnvAddress+")")
	dsn := fs.String("d", "", "строка подключения к PostgreSQL (переопределяет "+EnvDatabaseDSN+")")
	migrationsPath := fs.String("m", defaultMigrationsPath, "каталог файлов миграций (переопределяет "+EnvMigrationsPath+")")
	signingKey := fs.String("j", "", "ключ подписи токенов (переопределяет "+EnvJWTSigningKey+")")
	speechProvider := fs.String("sp", defaultProvider, "реализация распознавания речи (переопределяет "+EnvSpeechProvider+")")
	llmProvider := fs.String("lp", defaultProvider, "реализация текстовой модели (переопределяет "+EnvLLMProvider+")")

	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("разбор аргументов запуска: %w", err)
	}

	// Явно переданные флаги: сравнение со значением по умолчанию не отличило бы осознанный
	// -a :8080 от отсутствующего флага.
	set := map[string]bool{}

	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	cfg := &Config{
		Address:        resolve(os.Getenv(EnvAddress), set["a"], *address, defaultAddress),
		DatabaseDSN:    resolve(os.Getenv(EnvDatabaseDSN), set["d"], *dsn, ""),
		MigrationsPath: resolve(os.Getenv(EnvMigrationsPath), set["m"], *migrationsPath, defaultMigrationsPath),
		JWTSigningKey:  resolve(os.Getenv(EnvJWTSigningKey), set["j"], *signingKey, ""),
		SpeechProvider: resolve(os.Getenv(EnvSpeechProvider), set["sp"], *speechProvider, defaultProvider),
		LLMProvider:    resolve(os.Getenv(EnvLLMProvider), set["lp"], *llmProvider, defaultProvider),
	}

	if cfg.DatabaseDSN == "" {
		return nil, fmt.Errorf("%w: %s — задайте строку подключения переменной окружения %s либо флагом -d",
			errSettingRequired, EnvDatabaseDSN, EnvDatabaseDSN)
	}

	if err := checkListenAddr(sourceOf(EnvAddress, set["a"], "-a"), cfg.Address); err != nil {
		return nil, err
	}

	level, levelSource := logLevelSource()
	if !isKnownLogLevel(level) {
		return nil, fmt.Errorf("%w: %s=%q (%s) — допустимые значения %s",
			errSettingValue, EnvLogLevel, level, levelSource, strings.Join(logLevels, ", "))
	}

	cfg.LogLevel = level

	if err := checkSigningKey(sourceOf(EnvJWTSigningKey, set["j"], "-j"), cfg.JWTSigningKey); err != nil {
		return nil, err
	}

	speech, err := providerValue(EnvSpeechProvider, sourceOf(EnvSpeechProvider, set["sp"], "-sp"), cfg.SpeechProvider)
	if err != nil {
		return nil, err
	}

	model, err := providerValue(EnvLLMProvider, sourceOf(EnvLLMProvider, set["lp"], "-lp"), cfg.LLMProvider)
	if err != nil {
		return nil, err
	}

	cfg.SpeechProvider, cfg.LLMProvider = speech, model

	return cfg, nil
}

// resolve выбирает значение настройки по старшинству источников: непустая переменная окружения,
// затем явно переданный флаг, затем значение по умолчанию. Пустая переменная означает «источник
// молчит» — по тому же правилу, по которому непустая перебивает флаг.
func resolve(envValue string, flagSet bool, flagValue, defaultValue string) string {
	switch {
	case envValue != "":
		return envValue
	case flagSet:
		return flagValue
	default:
		return defaultValue
	}
}

// sourceOf возвращает название применимого источника настройки — оно попадает в текст ошибки,
// чтобы оператор видел, какой способ задания править.
//
//nolint:revive // flag-parameter: признак заданности флага приходит из flagset и не выводим из значения.
func sourceOf(envName string, flagSet bool, flagName string) string {
	if os.Getenv(envName) != "" {
		return "переменная окружения " + envName
	}

	if flagSet {
		return "флаг " + flagName
	}

	return "значение по умолчанию"
}

// logLevelSource даёт уровень журналирования вместе с названием его источника: флага у настройки
// нет, поэтому источников два — переменная окружения и значение по умолчанию.
func logLevelSource() (value, source string) {
	if v := os.Getenv(EnvLogLevel); v != "" {
		return v, "переменная окружения " + EnvLogLevel
	}

	return defaultLogLevel, "значение по умолчанию"
}

// isKnownLogLevel проверяет значение по списку logLevels, без регистра.
func isKnownLogLevel(level string) bool {
	for _, known := range logLevels {
		if strings.EqualFold(level, known) {
			return true
		}
	}

	return false
}

// checkListenAddr проверяет адрес слушателя: хост (пустой — все интерфейсы) и числовой порт
// от minPort до maxPort. Проверка локальная: ни DNS, ни соединений не выполняется.
func checkListenAddr(source, raw string) error {
	_, port, err := net.SplitHostPort(raw)
	//nolint:errorreturn // Текст SplitHostPort английский и про синтаксис: формулировка проверки уже называет нужную форму адреса.
	if err != nil {
		return fmt.Errorf("%w: %s=%q (%s) — нужен адрес вида host:port либо :port", errAddressFormat, source, raw, EnvAddress)
	}

	number, err := strconv.Atoi(port)
	//nolint:errorreturn // Atoi различает только «не число», а текст проверки называет диапазон: второй строки не будет.
	if err != nil || number < minPort || number > maxPort {
		return fmt.Errorf("%w: %s=%q (%s) — порт должен быть числом от %d до %d",
			errPortRange, source, raw, EnvAddress, minPort, maxPort)
	}

	return nil
}

// checkSigningKey проверяет ключ подписи токенов: настройка обязательна, значение короче
// minSigningKeyLen байт отвергается. Значение в сообщение не попадает — по нему восстановили бы
// подпись любого токена, а длина о недостаточности сообщает достаточно.
func checkSigningKey(source, key string) error {
	switch {
	case key == "":
		return fmt.Errorf("%w: %s — задайте ключ подписи токенов переменной окружения %s либо флагом -j",
			errSettingRequired, EnvJWTSigningKey, EnvJWTSigningKey)
	case len(key) < minSigningKeyLen:
		return fmt.Errorf("%w (%s): нужно не менее %d байт, получено %d", errSigningKeyShort, source, minSigningKeyLen, len(key))
	default:
		return nil
	}
}

// providerValue проверяет выбор реализации внешнего клиента и возвращает каноническое имя реализации.
// Настройка выбирает реализацию, а не адрес внешнего сервиса: внешних адресов у процесса нет (design D7).
// Иное значение отвергается с именем настройки, названием источника и перечнем допустимых — опечатка в
// значении не должна превращаться в молчаливый возврат к заглушке.
func providerValue(envName, source, raw string) (string, error) {
	for _, allowed := range providerValues {
		if strings.EqualFold(raw, allowed) {
			return allowed, nil
		}
	}

	return "", fmt.Errorf("%w: %s=%q (%s) — допустимые значения %s",
		errSettingValue, envName, raw, source, strings.Join(providerValues, ", "))
}
