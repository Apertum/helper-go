package main

import (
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
)

// signingKey — ключ подписи тестового процесса: длиннее минимума, заданного настройками. Значение
// тестовое и не используется нигде кроме прогонов бинарника этим пакетом.
const signingKey = "binary-test-signing-key-0123456789abcde"

// helperBinaryName — имя собираемого сервиса; расширение добавляет exeName.
const helperBinaryName = "helper"

// Запуск собранного бинарника против недоступной базы: код 1, адрес не занят, пароль не показан.
func TestBuiltBinaryStopsWhenDatabaseUnavailable(t *testing.T) {
	t.Parallel()

	binary := mustBuildHelper(t)

	// Свободный адрес: если бы сервер успел заработать, повторно занять его не удалось бы.
	address := freeAddress(t)

	result := mustRunHelper(t, binary, address, "postgres://helper:secret@127.0.0.1:1/helper?sslmode=disable", "", signingKey)

	assert.Equal(t, 1, result.code, "без базы запуск обязан прерваться: %s", result.log)
	assert.Contains(t, result.log, "подключение к базе данных")
	assert.NotContains(t, result.log, "secret", "строка подключения в логе маскируется")
	assert.NotNil(t, mustListenAgain(t, address), "адрес не занят процессом, прерванным на базе")
}

// Ключ подписи — обязательная настройка: без неё запуск прерывается раньше, чем сервис займёт адрес,
// и в журнале остаётся имя настройки, но не её значение.
func TestBuiltBinaryStopsWithoutSigningKey(t *testing.T) {
	t.Parallel()

	binary := mustBuildHelper(t)
	address := freeAddress(t)

	result := mustRunHelper(t, binary, address, "postgres://helper:secret@127.0.0.1:1/helper?sslmode=disable", "", "")

	assert.Equal(t, 1, result.code, "без ключа запуск обязан прерваться: %s", result.log)
	assert.Contains(t, result.log, config.EnvJWTSigningKey)
	assert.NotContains(t, result.log, signingKey, "значение ключа в журнал не попадает")
	assert.NotContains(t, result.log, "secret", "строка подключения в логе маскируется")
	assert.NotNil(t, mustListenAgain(t, address), "адрес не занят процессом, прерванным на конфигурации")
}

// Полный путь — запуск, проверка готовности, сигнал, код возврата — требует реальной базы.
func TestBuiltBinaryServesHealthAndStopsGracefully(t *testing.T) {
	t.Parallel()

	dsn := mustTestDatabaseDSN(t)

	binary := mustBuildHelper(t)
	address := freeAddress(t)

	result := runHelperWithSignal(t, binary, address, dsn, migrationsDir(t))

	assert.Contains(t, result.log, "начат приём запросов")
	assert.Contains(t, result.log, "конвейер обработки встреч запущен", "собранный процесс поднимает фоновую работу")
	assert.Contains(t, result.log, "получен сигнал завершения")

	// Порядок между двумя гортинами старта не проверяется: он не задаётся кодом. Проверяется то, что
	// задано: изменения схемы применяются до приёма запросов и до фоновой работы (design D8).
	migrations := strings.Index(result.log, "изменения схемы применены")
	assert.Less(t, migrations, strings.Index(result.log, "начат приём запросов"), "схема применяется до начала приёма запросов")
	assert.Less(t, migrations, strings.Index(result.log, "конвейер обработки встреч запущен"), "схема применяется до фоновой работы")

	assert.Equal(t, 0, result.code, "штатная остановка даёт код 0: %s", result.log)
}

// helperRun — результат прогона бинарника: код возврата и объединённый вывод.
type helperRun struct {
	code int
	log  string
}

// buildHelper собирает команду helper; при недоступной сборке тест пропускается, а не считается пройденным.
func mustBuildHelper(t *testing.T) string {
	t.Helper()

	binary := filepath.Join(mustWorkDir(t), exeName(helperBinaryName))

	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".").CombinedOutput()
	if err != nil {
		t.Skipf("сборка бинарника недоступна (%v): %s", err, firstLine(string(out)))
	}

	return binary
}

// workDir возвращает каталог для сборки и запуска внутри репозитория: в части окружений каталог /tmp
// смонтирован с noexec, и собранный оттуда бинарник не запустить. Каталог служебный и в VCS не попадает.
func mustWorkDir(t *testing.T) string {
	t.Helper()

	root := filepath.Join("..", "..", ".tmp", "binary-test")

	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Skipf("служебный каталог сборки недоступен: %v", err)
	}

	dir, err := os.MkdirTemp(root, "result-") //nolint:usetesting // из /tmp запуск бинарника бывает запрещён.
	require.NoError(t, err)

	// Путь обязано быть абсолютным: дочерний процесс меняет рабочий каталог, и относительный путь
	// перестал бы указывать на собранный бинарник.
	absolute, err := filepath.Abs(dir)
	require.NoError(t, err)

	//nolint:errdiscarded // Уборка временного каталога: его отсутствие ошибкой не считают.
	t.Cleanup(func() { _ = os.RemoveAll(absolute) })

	return absolute
}

// runHelper запускает бинарник в отдельном рабочем каталоге и ждёт его завершения. Пустой key
// означает «ключ не задан» — так проверяется отказ запуска.
func mustRunHelper(t *testing.T, binary, address, dsn, migrations, key string) helperRun {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Dir = filepath.Dir(binary)
	cmd.Env = helperEnv(dsn, address, migrations, key)

	out, err := cmd.CombinedOutput()
	mustSkipIfProcessForbidden(t, err, string(out))

	// Ошибка не по коду возврата — проблема прогона, а не поведения сервиса.
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("запуск бинарника не удался: %v: %s", err, firstLine(string(out)))
	}

	return helperRun{code: exitCode(err), log: string(out)}
}

// runHelperWithSignal запускает бинарник, дожидается готовности и останавливает его тем же сигналом,
// что даёт оператор.
func runHelperWithSignal(t *testing.T, binary, address, dsn, migrations string) helperRun {
	t.Helper()

	return mustRunHelperWithWork(t, binary, address, dsn, migrations, nil)
}

// runHelperWithWork запускает бинарник, дожидается проверки готовности, выполняет работу поверх HTTP
// и останавливает процесс тем же сигналом, что даёт оператор. Работа задаётся тестами полного цикла;
// nil означает «только цикл запуска и остановки».
func mustRunHelperWithWork(t *testing.T, binary, address, dsn, migrations string, work func(baseURL string)) helperRun {
	t.Helper()

	workDir := filepath.Dir(binary)
	logPath := filepath.Join(workDir, "result.log")

	outFile, err := os.Create(logPath)
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Dir = workDir
	cmd.Env = helperEnv(dsn, address, migrations, signingKey)
	cmd.Stdout = outFile
	cmd.Stderr = outFile

	if startErr := cmd.Start(); startErr != nil {
		mustSkipIfProcessForbidden(t, startErr, "")
	}

	done := make(chan error, 1)

	go func() { done <- cmd.Wait() }()

	mustWaitHealthy(t, address, done)

	if work != nil {
		work("http://" + address)
	}

	require.NoError(t, outFile.Close())

	waitErr := mustStopLikeOperator(t, "процесс", cmd, done)

	logged, err := os.ReadFile(logPath)
	require.NoError(t, err)

	mustSkipIfProcessForbidden(t, waitErr, string(logged))

	return helperRun{code: exitCode(waitErr), log: string(logged)}
}

// errGracefulStopUnsupported — ОС не умеет доставлять дочернему процессу плановый сигнал оператора.
var errGracefulStopUnsupported = errors.New("плановая остановка сигналом оператора в этой ОС недоступна")

// mustStopLikeOperator останавливает процесс тем же сигналом, что даёт оператор, и возвращает ошибку
// его завершения. В ОС, где такой сигнал недоставим (Windows), процесс убирается принудительно, а тест
// помечается пропуском: проверять плановую остановку нечем, а незавершённый процесс отравил бы прогоны
// соседей. Ошибку доставки по другой причине тест считает падением.
func mustStopLikeOperator(t *testing.T, subject string, cmd *exec.Cmd, done <-chan error) error {
	t.Helper()

	stopErr := stopLikeOperator(cmd.Process)
	if errors.Is(stopErr, errGracefulStopUnsupported) {
		_ = cmd.Process.Kill() //nolint:errdiscarded // Принудительная уборка: планового сигнала в этой ОС нет.

		<-done

		t.Skipf("%s: плановая остановка сигналом оператора в этой ОС не проверяется: %v", subject, stopErr)
	}

	require.NoErrorf(t, stopErr, "сигнал %s не доставлен", subject)

	var waitErr error

	select {
	case waitErr = <-done:
	case <-time.After(shutdownTimeout + 5*time.Second):
		_ = cmd.Process.Kill() //nolint:errdiscarded // Процесс убивают по таймауту остановки: он мог завершиться и сам.

		t.Fatalf("%s не завершился после сигнала остановки", subject)
	}

	return waitErr
}

// helperEnv — окружение дочернего процесса. Управляемые настройки задаёт тест целиком: наследовать их
// нельзя, потому что оболочка разработчика с `set -a; . ./.env` подменила бы адрес и строку
// подключения, а в списке окружения первая запись переменной побеждает последующие. Пустой key
// означает, что ключ подписи в окружении не появляется вовсе.
func helperEnv(dsn, address, migrations, key string) []string {
	env := make([]string, 0, len(os.Environ())+len(managedEnvNames)+2)

	for _, pair := range os.Environ() {
		name, _, _ := strings.Cut(pair, "=")
		if !managedEnv(name) {
			env = append(env, pair)
		}
	}

	env = append(env, config.EnvDatabaseDSN+"="+dsn, config.EnvAddress+"="+address, config.EnvLogLevel+"=debug")

	if migrations != "" {
		env = append(env, config.EnvMigrationsPath+"="+migrations)
	}

	if key != "" {
		env = append(env, config.EnvJWTSigningKey+"="+key)
	}

	return env
}

// managedEnvNames — настройки, значение которых задаёт тест: их наследуют из окружения разработчика
// только в изменённом виде.
var managedEnvNames = []string{
	config.EnvDatabaseDSN,
	config.EnvAddress,
	config.EnvLogLevel,
	config.EnvMigrationsPath,
	config.EnvJWTSigningKey,
}

// managedEnv решает, относится ли имя переменной к управляемым настройкам. Сравнение без учёта регистра:
// на Windows имена переменных регистронезависимы, и точное совпадение оставило бы в окружении дочернего
// процесса две записи одной настройки с разными значениями.
func managedEnv(name string) bool {
	return slices.ContainsFunc(managedEnvNames, func(managed string) bool {
		return strings.EqualFold(name, managed)
	})
}

// waitHealthy опрашивает проверку готовности, пока сервис не ответит 200.
func mustWaitHealthy(t *testing.T, address string, done <-chan error) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("процесс завершился до готовности: %v", err)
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

	t.Fatal("сервис не ответил на проверку готовности за 20 с")
}

// mustSkipIfProcessForbidden пропускает тест, когда запуск дочернего процесса запретил сам окружение
// (каталог без права исполнения, политика запуска), а не сервис повёл себя неверно. Признак берётся из
// кода ошибки, а не из текста: сообщения ОС на Windows локализованы и по тексту не узнаваемы.
func mustSkipIfProcessForbidden(t *testing.T, err error, log string) {
	t.Helper()

	if err == nil {
		return
	}

	if errors.Is(err, fs.ErrPermission) {
		t.Skipf("запуск дочернего процесса недоступен в этом окружении: %v: %s", err, firstLine(log))
	}
}

// freeAddress возвращает заведомо свободный адрес вида host:port.
func freeAddress(t *testing.T) string {
	t.Helper()

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	return listener.Addr().String()
}

// listenAgain проверяет, что адрес свободен: повторное прослушивание обязано получиться.
func mustListenAgain(t *testing.T, address string) net.Listener {
	t.Helper()

	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Fatalf("адрес %s остался занят: %v", address, err)
	}

	t.Cleanup(func() { _ = listener.Close() }) //nolint:errdiscarded // Временный слушатель закрывают после теста.

	return listener
}

func exitCode(err error) int {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}

	return 0
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")

	return line
}
