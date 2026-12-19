// Package testdb — единый механизм доступа проверок к настоящей PostgreSQL: выбор схемы
// (собственная или предоставленная переменной TEST_DATABASE_SCHEMA), подключение, применение
// миграций и уборка только собственных объектов. Продуктовые пакеты и бинарники пакет не
// импортируют: функции работают только в процессе теста и не знают testing.TB — решение
// пропускать или падать принимает пакет-вызыватель (по ошибке ErrNoDSN).
package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"helper-go/internal/database"
)

// Переменные, задающие доступ к тестовой базе. Их читает только процесс теста;
// сервис этих имён не знает (internal/config остаётся неизменным).
const (
	EnvDSN    = "TEST_DATABASE_DSN"
	EnvSchema = "TEST_DATABASE_SCHEMA"
)

// schemaPrefix — префикс, за пределами которого проверки менять базу не вправе ни в каком
// режиме: он отличает собственные объекты тестов от чужих данных.
const schemaPrefix = "helper_"

// Бюджет ожидания блокировки предоставленной схемы: проверка ждёт освобождения схемы соседним
// прогоном, а не работает параллельно — общая очередь иначе перемешала бы задачи.
const (
	lockWaitBudget = 10 * time.Minute
	lockPollPause  = 50 * time.Millisecond
)

// ErrNoDSN — переменная TEST_DATABASE_DSN не задана: вызывающий тест обязан отметиться
// пропуском, а не падением.
var ErrNoDSN = errors.New("строка подключения к тестовой базе не задана")

// Причины отказа подготовить прогон. Имя схемы, префикс и строку подключения подставляет текст
// вызова: сообщение остаётся полезным человеку в логе прогона, а вызывающий тест различает отказы
// через errors.Is.
var (
	// ErrSchemaAbsent — схема из TEST_DATABASE_SCHEMA в базе отсутствует.
	ErrSchemaAbsent = errors.New("предоставленная схема отсутствует в базе")
	// ErrSchemaForbidden — имя предоставленной схемы вне тестового префикса.
	ErrSchemaForbidden = errors.New("имя схемы запрещено")
	// ErrPrefixForbidden — префикс собственной схемы вне тестового набора имён.
	ErrPrefixForbidden = errors.New("префикс схемы запрещён")
	// ErrDSNNotURL — строка подключения не в URL-форме, параметры драйвера передать нельзя.
	ErrDSNNotURL = errors.New("строка подключения должна быть в URL-форме postgres://")
	// ErrDSNUnparsed — строку подключения не удалось разобрать. Первопричину не переносим: текст
	// разбора повторяет строку подключения с паролем.
	ErrDSNUnparsed = errors.New("разобрать строку подключения не удалось")
	// ErrNoCallerFile — компилятор не оставил путь файла пакета, каталог миграций недоступен.
	ErrNoCallerFile = errors.New("не удалось определить каталог файла пакета testdb")
	// ErrConnectFailed — база для служебной операции прогона не открылась.
	ErrConnectFailed = errors.New("подключение к тестовой базе не удалось")
	// ErrCanaryBroken — маркер сохранности схемы читается не как одна строка.
	ErrCanaryBroken = errors.New("маркер сохранности схемы повреждён")
	// ErrSchemaBusy — схему держит соседний прогон дольше бюджета ожидания.
	ErrSchemaBusy = errors.New("схема занята другим прогоном")
)

// ErrIdentName — имя таблицы содержит символы, недопустимые для подстановки в запрос.
var ErrIdentName = errors.New("имя таблицы содержит символы вне [a-z0-9_]")

// schemaNamePattern — единственный вид имени схемы, с которым проверки работают: строчные
// буквы, цифры и подчёркивания после префикса. В такое имя не попадёт ни кавычка, ни пробел,
// поэтому идентификатор в SQL допустим без экранирования.
var schemaNamePattern = regexp.MustCompile(`^helper_[a-z0-9_]*$`)

// schemaSeq даёт именам собственных схем уникальные суффиксы: два прогона одной базы не должны
// найти друг друга через одно имя.
var schemaSeq atomic.Int64

// projectTables — таблицы, которые создают миграции проекта: уборка в предоставленной схеме
// касается только их. Порядок не важен: одна команда TRUNCATE ... CASCADE обходит связи сразу.
var projectTables = []string{
	"users",
	"meeting_contents",
	"meetings",
	"processing_tasks",
	"task_status_events",
	"transcripts",
	"summaries",
}

// canaryTable/canaryNote — маркёр сохранности чужих объектов в предоставленной схеме: таблица
// вне набора миграций с известным содержимым. Проверка её отсутствия означает, что уборка
// тронула то, что ей не принадлежит.
const (
	canaryTable = "helper_schema_canary"
	canaryNote  = "объект вне миграций: проверять сохранность"
)

// Handle — подготовленная схема одного прогона: строка подключения на неё и правило уборки.
// Методы не рассчитаны на параллельную работу одного обработчика из разных горутин.
type Handle struct {
	lock     *schemaLock
	dsn      string
	schema   string
	provided bool
	finished bool
}

// Prepare готовит схему проверки: при заданной TEST_DATABASE_SCHEMA работает внутри названной
// схемы (не создавая и не удаляя её, с блокировкой на время проверки), иначе заводит собственную
// уникальную схему вида `<prefix><unix>_<seq>` и удаляет её в Finish. Ошибки возвращаются до
// любых изменений базы: чужое имя схемы отвергается сразу.
func Prepare(ctx context.Context, prefix string) (*Handle, error) {
	raw := strings.TrimSpace(os.Getenv(EnvDSN))
	if raw == "" {
		return nil, fmt.Errorf("%w: переменная %s пуста", ErrNoDSN, EnvDSN)
	}

	schema, provided, err := planSchema(prefix, strings.TrimSpace(os.Getenv(EnvSchema)))
	if err != nil {
		return nil, err
	}

	dsn, err := WithSearchPath(raw, schema)
	if err != nil {
		return nil, err
	}

	h := &Handle{dsn: dsn, schema: schema, provided: provided}

	db, err := database.Open(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("подключение к тестовой базе (%s) не удалось: %w", database.RedactDSN(dsn), err)
	}

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	if provided {
		return h, prepareProvided(ctx, db, h)
	}

	// Имя схемы проверено schemaNamePattern выше; идентификатор схемы в DDL параметром не передаётся.
	if _, ddlErr := db.ExecContext(ctx, "CREATE SCHEMA "+schema); ddlErr != nil { //nolint:gosec // G701 см. комментарий выше.
		return nil, fmt.Errorf("схема %s не создана: %w", schema, ddlErr)
	}

	return h, nil
}

// prepareProvided обслуживает режим предоставленной схемы: существование схемы, блокировка
// прогона и восстановление canary-маркера.
func prepareProvided(ctx context.Context, db *sql.DB, h *Handle) error {
	var exists bool

	if err := db.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NOT NULL", h.schema).Scan(&exists); err != nil {
		return fmt.Errorf("проверить наличие предоставленной схемы %s не удалось: %w", h.schema, err)
	}

	if !exists {
		return fmt.Errorf("%w %s: создайте её или снимите %s", ErrSchemaAbsent, h.schema, EnvSchema)
	}

	lock, err := acquireSchemaLock(ctx, h.dsn, h.schema)
	if err != nil {
		return err
	}

	h.lock = lock

	return ensureCanary(ctx, lock.conn)
}

// DSN возвращает строку подключения к схеме прогона. В вывод она не попадает: значения содержат
// креды, для сообщений служит database.RedactDSN.
func (h *Handle) DSN() string { return h.dsn }

// Schema возвращает имя схемы прогона.
func (h *Handle) Schema() string { return h.schema }

// Provided сообщает режим: true — схема предоставлена переменной TEST_DATABASE_SCHEMA.
func (h *Handle) Provided() bool { return h.provided }

// Migrate применяет изменения схемы тем же механизмом, что сервис, — к схеме прогона. В режиме
// предоставленной схемы таблицы миграций очищаются сразу после применения: прогон всегда стартует
// с пустой очереди, а чужие объекты и журнал версий остаются нетронутыми.
func (h *Handle) Migrate(ctx context.Context) error {
	dir, err := MigrationsDir()
	if err != nil {
		return err
	}

	if err = database.RunMigrations(h.dsn, dir); err != nil {
		return fmt.Errorf("изменения схемы %s не применены: %w", h.schema, err)
	}

	if !h.provided {
		return nil
	}

	db, err := database.Open(ctx, h.dsn)
	if err != nil {
		return fmt.Errorf("подключение для очистки таблиц не удалось: %w", err)
	}

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return resetProjectTables(ctx, db)
}

// Finish убирает за прогоном. Собственная схема удаляется целиком. В предоставленной схеме
// остаются её границы: таблицы миграций очищаются от данных (журнал версий сохраняется, чтобы
// повторный прогон не переменял изменения заново), затем проверяется целость canary-маркера и
// снимается блокировка.
func (h *Handle) Finish(ctx context.Context) error {
	if h.finished {
		return nil
	}

	h.finished = true

	if !h.provided {
		return h.dropOwnSchema(ctx)
	}

	var errs []error

	if err := resetProjectTables(ctx, h.lock.conn); err != nil {
		errs = append(errs, err)
	}

	if err := verifyCanary(ctx, h.lock.conn); err != nil {
		errs = append(errs, err)
	}

	if err := h.lock.release(ctx); err != nil {
		errs = append(errs, err)
	}

	h.lock = nil

	return errors.Join(errs...)
}

// dropOwnSchema удаляет собственную схему прогона вместе с содержимым.
func (h *Handle) dropOwnSchema(ctx context.Context) error {
	db, err := database.Open(ctx, h.dsn)
	if err != nil {
		return fmt.Errorf("%w: схема %s не удалена: %w", ErrConnectFailed, h.schema, err)
	}

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	if _, err = db.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+h.schema+" CASCADE"); err != nil {
		return fmt.Errorf("схема %s не удалена: %w", h.schema, err)
	}

	return nil
}

// planSchema выбирает имя и режим схемы. Возвращает ошибку до обращения к базе, если имя
// предоставленной схемы лежит вне тестового префикса.
func planSchema(prefix, provided string) (schema string, isProvided bool, err error) {
	if provided != "" {
		if !schemaNamePattern.MatchString(provided) {
			return "", false, fmt.Errorf("%w: схема %q, разрешены только схемы с префиксом %q",
				ErrSchemaForbidden, provided, schemaPrefix)
		}

		return provided, true, nil
	}

	if !schemaNamePattern.MatchString(prefix) {
		return "", false, fmt.Errorf("%w: префикс %q обязан начинаться с %q и содержать"+
			" строчные буквы, цифры и подчёркивания", ErrPrefixForbidden, prefix, schemaPrefix)
	}

	return fmt.Sprintf("%s%d_%d", prefix, time.Now().Unix(), schemaSeq.Add(1)), false, nil
}

// WithSearchPath возвращает строку подключения с указанным search_path (значение заменяется).
// Поддерживается URL-форма: только она переносит параметры query драйверу без потери прочитанного.
func WithSearchPath(rawDSN, schema string) (string, error) {
	if !strings.Contains(rawDSN, "://") {
		return "", fmt.Errorf("%w: получено (%s)", ErrDSNNotURL, database.RedactDSN(rawDSN))
	}

	parsed, err := url.Parse(rawDSN)
	//nolint:errorreturn // url.Parse включает в текст всю строку подключения с паролем: в отказе только разрешение из RedactDSN.
	if err != nil {
		return "", fmt.Errorf("%w (%s)", ErrDSNUnparsed, database.RedactDSN(rawDSN))
	}

	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}

// MigrationsDir возвращает абсолютный путь каталога изменений схемы: проверка применяет
// настоящие файлы проекта, а не заготовленные копии.
func MigrationsDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", ErrNoCallerFile
	}

	dir, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", "..", "migrations"))
	if err != nil {
		return "", fmt.Errorf("путь к каталогу миграций: %w", err)
	}

	return dir, nil
}

// executor — операции, одинаковые у пула *sql.DB и у отдельного соединения *sql.Conn: уборка
// выполняется либо пулом, либо соединением-держателем блокировки.
type executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// resetProjectTables очищает таблицы миграций, оставляя журнал версий и чужие объекты схемы.
func resetProjectTables(ctx context.Context, db executor) error {
	query := "TRUNCATE TABLE " + strings.Join(projectTables, ", ") + " RESTART IDENTITY CASCADE"

	if _, err := db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("таблицы миграций не очищены: %w", err)
	}

	return nil
}

// ensureCanary заводит маркер сохранности с известным содержимым: таблица вне набора миграций,
// поэтому любая уборка, тронувшая её, видна проверке.
func ensureCanary(ctx context.Context, db executor) error {
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+canaryTable+" (note text NOT NULL)"); err != nil {
		return fmt.Errorf("маркер сохранности схемы не создан: %w", err)
	}

	// Два отдельных обращения: драйвер не выполняет несколько команд одним подготовленным запросом.
	if _, err := db.ExecContext(ctx, "DELETE FROM "+canaryTable); err != nil {
		return fmt.Errorf("маркер сохранности схемы не очищен: %w", err)
	}

	if _, err := db.ExecContext(ctx, "INSERT INTO "+canaryTable+" (note) VALUES ($1)", canaryNote); err != nil {
		return fmt.Errorf("маркер сохранности схемы не заполнен: %w", err)
	}

	return nil
}

// verifyCanary сверяет содержимое маркера: пропажа таблицы или строки означает, что прогон
// изменил посторонний объект.
func verifyCanary(ctx context.Context, db executor) error {
	var kept int

	err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM "+canaryTable+" WHERE note = $1", canaryNote).Scan(&kept)
	if err != nil {
		return fmt.Errorf("маркер сохранности схемы %s не найден или не читается: %w", canaryTable, err)
	}

	if kept != 1 {
		return fmt.Errorf("%w %s: ожидалась одна строка, найдено %d", ErrCanaryBroken, canaryTable, kept)
	}

	return nil
}

// schemaLock — сессионная advisory-блокировка предоставленной схемы на отдельном соединении:
// проверки нескольких пакетов и прогонов работают в общей схеме по очереди.
type schemaLock struct {
	db   *sql.DB
	conn *sql.Conn
	key  int64
}

// acquireSchemaLock ждёт освобождения схемы и занимает её. Ключ выводится из имени схемы,
// поэтому разные процессы договариваются о ней без общих таблиц.
func acquireSchemaLock(ctx context.Context, dsn, schema string) (*schemaLock, error) {
	hash := fnv.New64a()

	if _, err := hash.Write([]byte(schema)); err != nil {
		return nil, fmt.Errorf("ключ блокировки схемы %s не вычислен: %w", schema, err)
	}

	// Старший бит снимается: ключ advisory lock — знаковое int64, а переполнение при приведении
	// осталось бы молчаливым.
	key := int64(hash.Sum64() & math.MaxInt64)

	db, err := database.Open(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("%w: блокировка схемы %s не выполнена: %w", ErrConnectFailed, schema, err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close() //nolint:errdiscarded // Основной отказ уже возвращён, ошибка уборки его только затенит.

		return nil, fmt.Errorf("соединение для блокировки схемы %s не получено: %w", schema, err)
	}

	deadline := time.Now().Add(lockWaitBudget)
	budget := lockWaitBudget.String()

	for {
		var acquired bool

		if lockErr := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); lockErr != nil {
			_ = conn.Close() //nolint:errdiscarded // Основной отказ уже возвращён, ошибка уборки его только затенит.

			_ = db.Close() //nolint:errdiscarded // Основной отказ уже возвращён, ошибка уборки его только затенит.

			return nil, fmt.Errorf("запрос блокировки схемы %s не выполнен: %w", schema, lockErr)
		}

		if acquired {
			return &schemaLock{db: db, conn: conn, key: key}, nil
		}

		if time.Now().After(deadline) {
			_ = conn.Close() //nolint:errdiscarded // Основной отказ уже возвращён, ошибка уборки его только затенит.

			_ = db.Close() //nolint:errdiscarded // Основной отказ уже возвращён, ошибка уборки его только затенит.

			return nil, fmt.Errorf("%w %s дольше %s: выполните один прогон за разом",
				ErrSchemaBusy, schema, budget)
		}

		select {
		case <-ctx.Done():
			_ = conn.Close() //nolint:errdiscarded // Основной отказ уже возвращён, ошибка уборки его только затенит.

			_ = db.Close() //nolint:errdiscarded // Основной отказ уже возвращён, ошибка уборки его только затенит.

			return nil, fmt.Errorf("ожидание схемы %s прервано: %w", schema, ctx.Err())
		case <-time.After(lockPollPause):
		}
	}
}

// release снимает блокировку и закрывает соединение держателя.
func (l *schemaLock) release(ctx context.Context) error {
	_, err := l.conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", l.key)

	connErr := l.conn.Close()
	dbErr := l.db.Close()

	return errors.Join(err, connErr, dbErr)
}
