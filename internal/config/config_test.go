package config

import (
	"net"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretDSN — строка подключения с паролем: по ней проверяют, что значения настроек не попадают
// в тексты ошибок.
//
//nolint:gosec // G101: пароль вымышлен, он нужен как раз для проверки маскирования.
const secretDSN = "postgres://app:secretpass@localhost:5432/helper"

// testSigningKey — ключ подписи допустимой длины: нужен тестам прочих настроек, которые без него
// завершились бы ошибкой разбора.
const testSigningKey = "unit-test-signing-key-1234567890"

// clearEnv обнуляет весь перечень переменных, которые читает пакет, чтобы значение из окружения
// запуска не подменило ожидаемое.
func clearEnv(t *testing.T) {
	t.Helper()

	for _, name := range []string{EnvAddress, EnvDatabaseDSN, EnvMigrationsPath, EnvLogLevel, EnvJWTSigningKey,
		EnvSpeechProvider, EnvLLMProvider} {
		t.Setenv(name, "")
	}
}

func TestLoadPriority(t *testing.T) {
	tests := []struct {
		name    string
		envAddr string
		args    []string
		want    string
	}{
		{
			name:    "переменная окружения старше флага",
			envAddr: ":9090",
			args:    []string{"-a", ":8081"},
			want:    ":9090",
		},
		{
			name: "явно переданный флаг старше значения по умолчанию",
			args: []string{"-a", ":8081"},
			want: ":8081",
		},
		{
			name: "нет источников — значение по умолчанию",
			args: nil,
			want: defaultAddress,
		},
		{
			name:    "пустая переменная означает молчащий источник",
			envAddr: "",
			args:    []string{"-a", ":8082"},
			want:    ":8082",
		},
		{
			name: "флаг со значением по умолчанию считается явно переданным",
			args: []string{"-a", defaultAddress},
			want: defaultAddress,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(EnvAddress, tc.envAddr)
			t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
			t.Setenv(EnvJWTSigningKey, testSigningKey)

			cfg, err := Load(tc.args)

			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Address)
		})
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
	t.Setenv(EnvJWTSigningKey, testSigningKey)

	cfg, err := Load(nil)

	require.NoError(t, err)
	assert.Equal(t, defaultAddress, cfg.Address)
	assert.Equal(t, defaultMigrationsPath, cfg.MigrationsPath)
	assert.Equal(t, defaultLogLevel, cfg.LogLevel)
	assert.Equal(t, "postgres://localhost:5432/helper", cfg.DatabaseDSN)
	assert.Equal(t, testSigningKey, cfg.JWTSigningKey)
}

func TestLoadFlagsAndEnvironment(t *testing.T) {
	tests := []struct {
		name     string
		envDSN   string
		envPath  string
		args     []string
		wantDSN  string
		wantPath string
	}{
		{
			name:     "флаги задают строку подключения и каталог миграций",
			args:     []string{"-d", "dsn-from-flag", "-m", "other/migrations"},
			wantDSN:  "dsn-from-flag",
			wantPath: "other/migrations",
		},
		{
			name:     "переменные окружения перебивают флаги",
			envDSN:   "dsn-from-env",
			envPath:  "env/migrations",
			args:     []string{"-d", "dsn-from-flag", "-m", "flag/migrations"},
			wantDSN:  "dsn-from-env",
			wantPath: "env/migrations",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(EnvDatabaseDSN, tc.envDSN)
			t.Setenv(EnvMigrationsPath, tc.envPath)
			t.Setenv(EnvJWTSigningKey, testSigningKey)

			cfg, err := Load(tc.args)

			require.NoError(t, err)
			assert.Equal(t, tc.wantDSN, cfg.DatabaseDSN)
			assert.Equal(t, tc.wantPath, cfg.MigrationsPath)
		})
	}
}

func TestLoadValidationErrors(t *testing.T) {
	const dsnFlag = "dsn"

	tests := []struct {
		name        string
		envDSN      string
		envLogLevel string
		args        []string
		wantParts   []string
		denied      string
	}{
		{
			name:      "обязательная строка подключения отсутствует",
			args:      nil,
			wantParts: []string{EnvDatabaseDSN, "переменной окружения", "-d"},
		},
		{
			name:      "адрес без порта",
			envDSN:    dsnFlag,
			args:      []string{"-a", "localhost"},
			wantParts: []string{"localhost", EnvAddress, "host:port"},
		},
		{
			name:      "порт вне диапазона",
			envDSN:    dsnFlag,
			args:      []string{"-a", ":70000"},
			wantParts: []string{":70000", EnvAddress, "порт"},
		},
		{
			name:      "порт ноль",
			envDSN:    dsnFlag,
			args:      []string{"-a", ":0"},
			wantParts: []string{":0", "порт"},
		},
		{
			name:        "неизвестный уровень журналирования",
			envDSN:      dsnFlag,
			envLogLevel: "verbose",
			args:        nil,
			wantParts:   []string{EnvLogLevel, "verbose", "переменная окружения", "debug", "info", "trace"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(EnvDatabaseDSN, tc.envDSN)
			t.Setenv(EnvLogLevel, tc.envLogLevel)

			cfg, err := Load(tc.args)

			require.Error(t, err)
			assert.Nil(t, cfg, "при ошибке настройки не возвращаются")

			for _, part := range tc.wantParts {
				assert.Contains(t, err.Error(), part)
			}
		})
	}
}

func TestLoadErrorMessageWithoutDSNValue(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDatabaseDSN, secretDSN)
	t.Setenv(EnvLogLevel, "verbose")

	cfg, err := Load(nil)

	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.NotContains(t, err.Error(), "secretpass")
	assert.NotContains(t, err.Error(), secretDSN)
	assert.Contains(t, err.Error(), EnvLogLevel)
}

// TestLoadUnknownFlagRejected проверяет, что ошибка разбора аргументов возвращается, а не
// игнорируется: процесс обязан завершиться до побочных эффектов.
func TestLoadUnknownFlagRejected(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")

	cfg, err := Load([]string{"-x"})

	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "разбор аргументов запуска")
}

// TestLoadHasNoSideEffects проверяет требование «валидация до побочных эффектов»: неудачный разбор
// не создаёт файлов и каталогов в рабочем каталоге.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestLoadHasNoSideEffects(t *testing.T) {
	before, err := os.ReadDir(".")
	require.NoError(t, err)

	clearEnv(t)

	_, err = Load(nil)
	require.Error(t, err, "без строки подключения разбор обязан не удаваться")

	_, err = Load([]string{"-a", "bad", "-d", "x"})
	require.Error(t, err, "с неверным адресом разбор обязан не удаваться")

	// ключ подписи отсутствует при корректных остальных настройках
	_, err = Load([]string{"-d", "x", "-a", ":1"})
	require.Error(t, err, "без ключа подписи разбор обязан не удаваться")
	// корректные аргументы, чтобы сравнение было честным
	_, err = Load([]string{"-d", "x", "-a", ":1", "-j", testSigningKey})
	require.NoError(t, err)

	after, err := os.ReadDir(".")
	require.NoError(t, err)
	require.Len(t, after, len(before))

	names := make([]string, 0, len(before))
	for _, e := range before {
		names = append(names, e.Name())
	}

	for _, e := range after {
		assert.True(t, slices.Contains(names, e.Name()), "появился новый путь: %s", e.Name())
	}
}

// TestLoadSigningKeyPriority проверяет старшинство источников ключа подписи. Значения по умолчанию
// у настройки нет: оба источника молчат — разбор отвергается, а не отдаёт пустой ключ.
func TestLoadSigningKeyPriority(t *testing.T) {
	const flagKey = "flag-signing-key-0123456789abcde"

	tests := []struct {
		name   string
		envKey string
		args   []string
		want   string
	}{
		{
			name:   "переменная окружения старше флага",
			envKey: testSigningKey,
			args:   []string{"-j", flagKey},
			want:   testSigningKey,
		},
		{
			name: "явно переданный флаг используется",
			args: []string{"-j", flagKey},
			want: flagKey,
		},
		{
			name:   "пустая переменная означает молчащий источник",
			envKey: "",
			args:   []string{"-j", flagKey},
			want:   flagKey,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
			t.Setenv(EnvJWTSigningKey, tc.envKey)

			cfg, err := Load(tc.args)

			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.JWTSigningKey)
		})
	}
}

// TestLoadSigningKeyRequired проверяет, что отсутствие ключа прерывает разбор с именем настройки и
// обоими способами её задать: без ключа сервис выдал бы токены на неизвестном значении.
func TestLoadSigningKeyRequired(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")

	cfg, err := Load(nil)

	require.Error(t, err)
	assert.Nil(t, cfg, "при ошибке настройки не возвращаются")

	for _, part := range []string{EnvJWTSigningKey, "не задан", "переменной окружения", "-j"} {
		assert.Contains(t, err.Error(), part)
	}
}

// TestLoadSigningKeyLength проверяет границу длины ключа: 32 байта принимаются, всё короче
// отвергается с указанием требуемой длины.
func TestLoadSigningKeyLength(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{name: "пустой ключ отвергается", key: "", wantErr: true},
		{name: "на байт меньше границы", key: strings.Repeat("k", minSigningKeyLen-1), wantErr: true},
		{name: "ровно граница", key: strings.Repeat("k", minSigningKeyLen)},
		{name: "заметно короче границы", key: "short-key", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
			t.Setenv(EnvJWTSigningKey, tc.key)

			cfg, err := Load(nil)

			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, cfg)

				if tc.key != "" {
					assert.Contains(t, err.Error(), "не менее")
					assert.Contains(t, err.Error(), "32")
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.key, cfg.JWTSigningKey)
		})
	}
}

// TestLoadSigningKeyErrorWithoutKeyValue проверяет, что в сообщении нет ни значения из переменной
// окружения, ни значения из флага: длина сообщает о проблеме сама по себе.
func TestLoadSigningKeyErrorWithoutKeyValue(t *testing.T) {
	const (
		envKey  = "secret-signing-value"
		flagKey = "another-secret-flag-value"
	)

	clearEnv(t)
	t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
	t.Setenv(EnvJWTSigningKey, envKey)

	cfg, err := Load([]string{"-j", flagKey})

	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.NotContains(t, err.Error(), envKey)
	assert.NotContains(t, err.Error(), flagKey)
	assert.Contains(t, err.Error(), EnvJWTSigningKey)
}

// Выбор клиента — имя реализации, а не адрес внешнего сервиса: иных реализаций, кроме заглушки, пока
// нет, поэтому значение по умолчанию совпадает с единственным доступным, а опечатка отвергается на
// разборе, а не превращается в молчаливый возврат к заглушке.
func TestLoadProviderSettings(t *testing.T) {
	tests := []struct {
		name        string
		envSpeech   string
		envLLM      string
		args        []string
		wantSpeech  string
		wantLLM     string
		wantErrPart []string
	}{
		{
			name:       "нет источников — значение по умолчанию",
			wantSpeech: defaultProvider,
			wantLLM:    defaultProvider,
		},
		{
			name:       "явно переданный флаг используется",
			args:       []string{"-sp", "mock", "-lp", "mock"},
			wantSpeech: defaultProvider,
			wantLLM:    defaultProvider,
		},
		{
			name:       "переменная окружения старше флага",
			envSpeech:  "mock",
			envLLM:     "mock",
			args:       []string{"-sp", "неизвестный", "-lp", "неизвестный"},
			wantSpeech: defaultProvider,
			wantLLM:    defaultProvider,
		},
		{
			name:        "неизвестное значение распознавания отвергается",
			envSpeech:   "whisper",
			wantErrPart: []string{EnvSpeechProvider, "whisper", "переменная окружения", defaultProvider},
		},
		{
			name:        "неизвестное значение модели отвергается",
			args:        []string{"-lp", "gpt"},
			wantErrPart: []string{EnvLLMProvider, "gpt", "флаг -lp", defaultProvider},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
			t.Setenv(EnvJWTSigningKey, testSigningKey)
			t.Setenv(EnvSpeechProvider, tc.envSpeech)
			t.Setenv(EnvLLMProvider, tc.envLLM)

			cfg, err := Load(tc.args)

			if len(tc.wantErrPart) > 0 {
				require.Error(t, err)
				assert.Nil(t, cfg, "при ошибке настройки не возвращаются")

				for _, part := range tc.wantErrPart {
					assert.Contains(t, err.Error(), part)
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantSpeech, cfg.SpeechProvider)
			assert.Equal(t, tc.wantLLM, cfg.LLMProvider)
		})
	}
}

// Значение сверяется без регистра, а в настройки попадает каноническое имя: оно пишется в столбец
// provider записей результатов, и разнобой в регистре испортил бы группировку.
func TestLoadProviderSettingIsCaseInsensitive(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
	t.Setenv(EnvJWTSigningKey, testSigningKey)
	t.Setenv(EnvSpeechProvider, "MOCK")

	cfg, err := Load([]string{"-lp", "Mock"})

	require.NoError(t, err)
	assert.Equal(t, defaultProvider, cfg.SpeechProvider)
	assert.Equal(t, defaultProvider, cfg.LLMProvider)
}

// Разбор настроек выбора клиентов не должен занимать сетевые адреса и плодить каталоги: проверка идёт
// до любых побочных действий процесса, а адрес по умолчанию остаётся свободным.
func TestLoadProviderSettingsHaveNoSideEffects(t *testing.T) {
	before, err := os.ReadDir(".")
	require.NoError(t, err)

	clearEnv(t)
	t.Setenv(EnvDatabaseDSN, "postgres://localhost:5432/helper")
	t.Setenv(EnvJWTSigningKey, testSigningKey)

	_, err = Load(nil)
	require.NoError(t, err)

	_, err = Load([]string{"-sp", "неизвестный"})
	require.Error(t, err)

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", defaultAddress)
	require.NoErrorf(t, err, "разбор настроек занял адрес %s", defaultAddress)

	require.NoError(t, listener.Close())

	after, err := os.ReadDir(".")
	require.NoError(t, err)
	require.Len(t, after, len(before))
}
