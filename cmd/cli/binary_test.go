package main

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/config"
	"helper-go/internal/testdb"
)

// Проверки собранной утилиты по образцу cmd/helper/binary_test.go: вызов справочный, разбор отказов и
// сквозной прогон против собранного сервиса. Сборка идёт в служебный каталог репозитория: /tmp бывает
// смонтирован с noexec, и собранный оттуда бинарник не запустить.

const (
	envTestDatabaseDSN = "TEST_DATABASE_DSN"
	cliSchemaPrefix    = "helper_cli_"
	cliSigningKey      = "cli-binary-test-signing-key-012345678"

	// serviceBinaryName — имя сервиса, собираемого для сквозного прогона; расширение добавляет exeName.
	serviceBinaryName = "helper"
)

// Справочный вызов собранного бинарника: код 0, сервис не нужен.
func TestBuiltBinaryPrintsUsage(t *testing.T) {
	t.Parallel()

	binary := buildCLI(t)

	result := mustRunBinary(t, binary, isolateConfig(t), "-h")

	assert.Equal(t, 0, result.code, result.log)
	assert.Contains(t, result.log, "Использование:")
	assert.Contains(t, result.log, commandChat)
}

func TestBuiltBinaryRejectsUnknownCommand(t *testing.T) {
	t.Parallel()

	binary := buildCLI(t)

	result := mustRunBinary(t, binary, isolateConfig(t), "transcript", "123")

	assert.Equal(t, 2, result.code, result.log)
	assert.Contains(t, result.log, "неизвестная команда")
}

// Команде нужен токен: без сохранённого сеанса утилита обязана остановиться до обращения в сеть.
func TestBuiltBinaryAsksToLoginWithoutSession(t *testing.T) {
	t.Parallel()

	binary := buildCLI(t)

	result := mustRunBinary(t, binary, isolateConfig(t), commandList, flagAPIAddress, "http://"+freeAddressOf(t))

	assert.Equal(t, 1, result.code, result.log)
	assert.Contains(t, result.log, commandLogin)
}

// Адрес в сообщении об отказе соединиться полезен пользователю; токены в выводе появления быть не может.
func TestBuiltBinaryShowsAddressAndKeepsTokensHidden(t *testing.T) {
	t.Parallel()

	binary := buildCLI(t)
	configHome := isolateConfig(t)

	address := freeAddressOf(t)
	saveSessionForSubprocess(t, configHome)

	result := mustRunBinary(t, binary, configHome, commandList, flagAPIAddress, "http://"+address)

	assert.Equal(t, 1, result.code, result.log)
	assert.Contains(t, result.log, address)
	assert.NotContains(t, result.log, "access-token-value", "токен доступа в вывод не попадает")
	assert.NotContains(t, result.log, "refresh-token-value", "обновляющий токен в вывод не попадает")
}

type binaryRun struct {
	code int
	log  string
}

// isolateConfig возвращает пустой каталог конфигурации: сеанс прогона не должен зависеть от того, что
// лежит в профиле разработчика.
func isolateConfig(t *testing.T) string {
	t.Helper()

	return t.TempDir()
}

// buildCLI собирает саму утилиту.
func buildCLI(t *testing.T) string {
	t.Helper()

	return mustGoBuild(t, ".", binaryName)
}

// buildService собирает сервис, против которого идёт сквозной прогон.
func buildService(t *testing.T) string {
	t.Helper()

	return mustGoBuild(t, filepath.Join("..", "helper"), serviceBinaryName)
}

func mustGoBuild(t *testing.T, packagePath, name string) string {
	t.Helper()

	dir := mustBinaryWorkDir(t)
	binary := filepath.Join(dir, exeName(name))

	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, packagePath).CombinedOutput()
	if err != nil {
		t.Skipf("сборка %s недоступна (%v): %s", name, err, firstLineOf(string(out)))
	}

	return binary
}

func mustBinaryWorkDir(t *testing.T) string {
	t.Helper()

	root := filepath.Join("..", "..", ".tmp", "binary-test")

	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Skipf("служебный каталог сборки недоступен: %v", err)
	}

	dir, err := os.MkdirTemp(root, "cli-") //nolint:usetesting // из /tmp запуск бинарника в этом окружении запрещён.
	require.NoError(t, err)

	absolute, err := filepath.Abs(dir)
	require.NoError(t, err)

	//nolint:errdiscarded // Уборка временного каталога: его отсутствие ошибкой не считают.
	t.Cleanup(func() { _ = os.RemoveAll(absolute) })

	return absolute
}

// runBinary выполняет собранный бинарник с изолированным каталогом конфигурации.
func mustRunBinary(t *testing.T, binary, configHome string, args ...string) binaryRun {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = filepath.Dir(binary)

	cmd.Env = append(os.Environ(), envConfigDir+"="+configHome, envAPIAddress+"=", envLogin+"=")

	out, err := cmd.CombinedOutput()
	mustSkipIfProcessDenied(t, err, string(out))

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("запуск бинарника не удался: %v: %s", err, firstLineOf(string(out)))
	}

	return binaryRun{code: exitCodeOf(err), log: string(out)}
}

// saveSessionForSubprocess пишет файл сеанса руками: дочерний процесс читает то же хранилище, что и
// пользователь, а вход без терминала невозможен.
func saveSessionForSubprocess(t *testing.T, configHome string) {
	t.Helper()

	dir := filepath.Join(configHome, sessionDirName)
	require.NoError(t, os.MkdirAll(dir, sessionDirPerm))

	expiresAt := time.Now().Add(time.Hour).Format(time.RFC3339Nano)

	path := filepath.Join(dir, sessionFileName)
	require.NoError(t, os.WriteFile(path, []byte(`{"login":"tester","access_token":"access-token-value",`+
		`"refresh_token":"refresh-token-value","access_expires_at":"`+expiresAt+`"}`), sessionFilePerm))
}

func freeAddressOf(t *testing.T) string {
	t.Helper()

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	return listener.Addr().String()
}

func exitCodeOf(err error) int {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}

	return 0
}

// mustSkipIfProcessDenied пропускает тест, когда запуск дочернего процесса запретил само окружение.
// Признак берётся из кода ошибки: сообщения ОС на Windows локализованы и по тексту не узнаваемы.
func mustSkipIfProcessDenied(t *testing.T, err error, log string) {
	t.Helper()

	if err == nil {
		return
	}

	if errors.Is(err, fs.ErrPermission) {
		t.Skipf("запуск дочернего процесса недоступен в этом окружении: %v: %s", err, firstLineOf(log))
	}
}

func firstLineOf(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")

	return line
}

// serviceProcess — собранный сервис в отдельном каталоге с отдельной схемой: прогоны утилиты не должны
// видеть встречи друг друга через общую очередь.
type serviceProcess struct {
	address string
	log     func() string
	stop    func()
}

// startService поднимает сервис на свободном адресе и ждёт проверки готовности.
func startService(t *testing.T, dsn string) serviceProcess {
	t.Helper()

	binary := buildService(t)
	dir := filepath.Dir(binary)
	logPath := filepath.Join(dir, "service.log")

	logFile, err := os.Create(logPath)
	require.NoError(t, err)

	address := freeAddressOf(t)

	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Dir = dir
	cmd.Env = serviceEnv(t, dsn, address)
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if startErr := cmd.Start(); startErr != nil {
		mustSkipIfProcessDenied(t, startErr, "")
	}

	done := make(chan error, 1)

	go func() { done <- cmd.Wait() }()

	mustWaitHealthyAt(t, address, done)

	stopped := false

	stop := func() {
		if stopped {
			return
		}

		stopped = true

		_ = logFile.Close() //nolint:errdiscarded // Файл журнала закрывают перед остановкой процесса.

		// Остановка тем же сигналом, что даёт оператор; где ОС его не доставляет (Windows) — сразу
		// принудительно, иначе стоп ждал бы своего таймаута.
		stopLikeOperator(cmd.Process)

		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill() //nolint:errdiscarded // Процесс убивают по таймауту остановки: он мог завершиться и сам.
		}
	}

	t.Cleanup(func() {
		stop()

		logged, _ := os.ReadFile(logPath) //nolint:errdiscarded // Журнал читают для справок в логе теста, пустое содержимое допустимо.
		t.Logf("журнал сервиса:\n%s", firstBytesOf(string(logged)))
	})

	require.NoError(t, logFile.Close())

	return serviceProcess{
		address: "http://" + address,
		log: func() string {
			logged, _ := os.ReadFile(logPath) //nolint:errdiscarded // Журнал читают для справок в логе теста, пустое содержимое допустимо.

			return string(logged)
		},
		stop: stop,
	}
}

// serviceEnv — окружение сервиса: управляемые настройки задаёт тест целиком, чтобы переменные оболочки
// разработчика не подменили адрес и строку подключения.
func serviceEnv(t *testing.T, dsn, address string) []string {
	t.Helper()

	env := make([]string, 0, len(os.Environ())+len(serviceManagedEnv))

	for _, pair := range os.Environ() {
		name, _, _ := strings.Cut(pair, "=")
		if !managedEnv(name) {
			env = append(env, pair)
		}
	}

	migrations, err := filepath.Abs(filepath.Join("..", "..", "migrations"))
	require.NoError(t, err)

	return append(env,
		config.EnvDatabaseDSN+"="+dsn,
		config.EnvAddress+"="+address,
		config.EnvLogLevel+"=info",
		config.EnvMigrationsPath+"="+migrations,
		config.EnvJWTSigningKey+"="+cliSigningKey,
	)
}

// serviceManagedEnv — настройки сервиса, значение которых задаёт тест.
var serviceManagedEnv = []string{
	config.EnvDatabaseDSN,
	config.EnvAddress,
	config.EnvLogLevel,
	config.EnvMigrationsPath,
	config.EnvJWTSigningKey,
}

// managedEnv решает, относится ли имя переменной окружения к управляемым. Сравнение без учёта регистра:
// на Windows имена регистронезависимы, и точное совпадение оставило бы в окружении дочернего процесса две
// записи одной настройки с разными значениями.
func managedEnv(name string) bool {
	return slices.ContainsFunc(serviceManagedEnv, func(managed string) bool {
		return strings.EqualFold(name, managed)
	})
}

func mustWaitHealthyAt(t *testing.T, address string, done <-chan error) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("сервис завершился до готовности: %v", err)
		default:
		}

		resp, err := http.Get("http://" + address + "/healthz") //nolint:noctx // опрос живёт до готовности.
		if err == nil {
			_ = resp.Body.Close() //nolint:errdiscarded // Ответ пробного обращения закрывают сразу, его содержимое не разбирают.

			if resp.StatusCode == http.StatusOK {
				return
			}
		}

		time.Sleep(100 * time.Millisecond)
	}

	t.Fatal("сервис не ответил на проверку готовности за 30 с")
}

// dedicatedDatabaseDSN — строка подключения к схеме прогона через общий механизм internal/testdb:
// в собственном режиме создаёт схему с префиксом `helper_cli_` и удаляет её по завершении,
// при TEST_DATABASE_SCHEMA работает в предоставленной схеме и не трогает её границ.
// Без переменной с DSN тест пропускается.
func mustDedicatedDatabaseDSN(t *testing.T) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	handle, err := testdb.Prepare(ctx, cliSchemaPrefix)
	if errors.Is(err, testdb.ErrNoDSN) {
		t.Skipf("переменная %s не задана: сквозной прогон требует PostgreSQL", envTestDatabaseDSN)
	}

	require.NoError(t, err, "подготовка тестовой схемы не удалась")

	t.Logf("тестовая схема: %s", handle.Schema())

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()

		if finishErr := handle.Finish(cctx); finishErr != nil {
			t.Errorf("уборка схемы %s не выполнена: %v", handle.Schema(), finishErr)
		}
	})

	require.NoError(t, handle.Migrate(ctx), "изменения схемы не применены")

	return handle.DSN()
}

func firstBytesOf(text string) string {
	const limit = 4 << 10

	if len(text) <= limit {
		return text
	}

	return text[:limit] + "\n… (журнал усечён)"
}
