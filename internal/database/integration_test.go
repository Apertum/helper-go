package database

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// envTestDatabaseDSN — строка подключения к тестовой базе: контейнер на своей машине либо уже
// существующая схема с логином и паролем. Тесты работают внутри указанной схемы, ничего в ней не
// пересоздают и удаляют только собственные объекты. DSN в сообщения не попадает — используется
// RedactDSN.
const envTestDatabaseDSN = "TEST_DATABASE_DSN"

func testDSN(t *testing.T) string {
	t.Helper()

	dsn := os.Getenv(envTestDatabaseDSN)
	if dsn == "" {
		t.Skipf("%s не задана: тест требует доступный PostgreSQL", envTestDatabaseDSN)
	}

	return dsn
}

// dbSchemaPrefix — префикс схемы проверки применения миграций. Механизм internal/testdb этому
// пакету недоступен из-за циклической зависимости (testdb построен на internal/database),
// поэтому правила изоляции повторены локально: имя уникально, пересоздавать разрешено только
// схемы вида helper_*, чужие имена отвергаются до первого обращения к базе.
const dbSchemaPrefix = "helper_db_"

var (
	dbSchemaNamePattern = regexp.MustCompile(`^helper_[a-z0-9_]*$`)
	dbSchemaSeq         atomic.Int64
)

// isolatedDSN возвращает строку подключения к собственной пустой схеме прогона.
func isolatedDSN(t *testing.T) string {
	t.Helper()

	raw := testDSN(t)

	require.Truef(t, dbSchemaNamePattern.MatchString(dbSchemaPrefix+"x"), "префикс %s вне тестового набора имён", dbSchemaPrefix)

	//nolint:queryargs // Имя схемы строит код теста из константного префикса: это идентификатор, а не значение.
	schema := fmt.Sprintf("%s%d_%d", dbSchemaPrefix, time.Now().Unix(), dbSchemaSeq.Add(1))

	parsed, err := url.Parse(raw)
	require.NoErrorf(t, err, "разобрать строку подключения не удалось: %s", RedactDSN(raw))

	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()

	dsn := parsed.String()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := Open(ctx, dsn)
	require.NoErrorf(t, err, "подключение к тестовой базе (%s) не удалось", RedactDSN(dsn))

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	if _, ddlErr := db.ExecContext(ctx, "CREATE SCHEMA "+schema); ddlErr != nil {
		t.Fatalf("схема %s не создана: %v", schema, ddlErr)
	}

	// Схема создаётся новой на каждый прогон, поэтому журнал версий пуст и ручной уборки
	// перед прогоном не требуется; после прогона схема удаляется вместе с содержимым.
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()

		cdb, openErr := Open(cctx, dsn)
		if openErr != nil {
			t.Errorf("схема %s не удалена: подключение к базе не удалось: %v", schema, openErr)

			return
		}

		defer func() { _ = cdb.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

		//nolint:queryargs // В DDL имя схемы плейсхолдером не передать: объект создал этот же прогон по константному префиксу.
		if _, dropErr := cdb.ExecContext(cctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); dropErr != nil {
			t.Errorf("схема %s не удалена: %v", schema, dropErr)
		}
	})

	return dsn
}

// TestOpenLimitsPoolConnections проверяет сценарий спеки: обращений больше, чем разрешено открытых
// соединений, лишние ждут освобождение соединения вместо создания новых.
func TestOpenLimitsPoolConnections(t *testing.T) {
	t.Parallel()

	db, err := Open(context.Background(), testDSN(t))
	require.NoError(t, err)

	defer func() { require.NoError(t, db.Close()) }()

	const attempts = maxOpenConns + 5

	start := make(chan struct{})
	wg := sync.WaitGroup{}
	failures := make(chan error, attempts)

	for range attempts {
		wg.Go(func() {
			<-start

			// pg_sleep держит соединение, иначе обращения успевают пройти по одному и ожиданий не будет.
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			rows, queryErr := db.QueryContext(ctx, "SELECT pg_sleep(0.2)")
			if queryErr != nil {
				failures <- fmt.Errorf("запрос к базе: %w", queryErr)

				return
			}

			for rows.Next() {
			}

			if rowsErr := rows.Err(); rowsErr != nil {
				failures <- fmt.Errorf("чтение ответа: %w", rowsErr)
			}

			_ = rows.Close() //nolint:errdiscarded // Ответ выбран до конца, ошибке закрытия реагировать нечем.
		})
	}

	close(start)
	wg.Wait()
	close(failures)

	for err := range failures {
		require.NoError(t, err)
	}

	stats := db.Stats()
	assert.Equal(t, maxOpenConns, stats.MaxOpenConnections)
	assert.Positive(t, stats.WaitCount, "обращения сверх предела пула должны были ждать соединение")
	assert.LessOrEqual(t, stats.OpenConnections, maxOpenConns)
}

// TestRunMigrationsAppliesOnce проверяет применение на реальной базе: изменение создаёт таблицу,
// повторный запуск ничего не меняет и не считает это ошибкой, пустой каталог легален. Тест берёт
// следующий свободный номер изменения от собственной пустой схемы и возвращает её журнал версий в
// исходное состояние, не касаясь схемы остальных прогонов.
func TestRunMigrationsAppliesOnce(t *testing.T) {
	t.Parallel()

	dsn := isolatedDSN(t)
	//nolint:queryargs // Имя таблицы строит код теста из константного префикса: это идентификатор, а не значение.
	table := fmt.Sprintf("helper_foundation_%d", time.Now().UnixNano())

	db := connect(t, dsn)

	hadCatalog := tableExists(t, dsn, migrationsTable)
	version := maxAppliedVersion(t, dsn) + 1

	dir := t.TempDir()
	writeMigrationFiles(t, dir, version, table)

	t.Cleanup(func() {
		// Контекст теста отменяется до вызова уборки, поэтому уборка живёт на собственном сроке.
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()

		//nolint:queryargs // В DDL имя таблицы плейсхолдером не передать: объект создал этот же прогон по константному префиксу.
		if _, err := db.ExecContext(cctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Errorf("тест оставил после себя таблицу %s: %v", table, err)
		}

		// Версия общей базы не должна сдвинуться из-за прогона теста.
		var err error

		if hadCatalog {
			_, err = db.ExecContext(cctx, "DELETE FROM "+migrationsTable+" WHERE version >= $1", version)
		} else {
			_, err = db.ExecContext(cctx, "DROP TABLE IF EXISTS "+migrationsTable)
		}

		if err != nil {
			t.Errorf("тест не вернул журнал версий в исходное состояние: %v", err)
		}
	})

	require.NoError(t, RunMigrations(dsn, dir), "первый запуск обязан применить изменение")
	assert.True(t, tableExists(t, dsn, table), "миграция не создала таблицу %s", table)
	assert.True(t, tableExists(t, dsn, migrationsTable), "журнал версий обязан появиться в той же схеме")
	assert.Equal(t, version, maxAppliedVersion(t, dsn))

	_, err := db.ExecContext(t.Context(), "INSERT INTO "+table+" (id) VALUES (1)") //nolint:gosec // G202: имя таблицы — константа теста.
	require.NoError(t, err)

	require.NoError(t, RunMigrations(dsn, dir), "повторный запуск не должен считаться ошибкой")
	assert.True(t, tableExists(t, dsn, table))
	assert.Equal(t, 1, countRows(t, dsn, table), "повторное применение не должно трогать данные")

	// Пустой каталог — легальное состояние: изменений нет, запуск продолжается даже когда база уже
	// содержит применённую версию.
	require.NoError(t, RunMigrations(dsn, t.TempDir()))
}

// maxAppliedVersion возвращает максимальную применённую версию журнала схемы; пустой журнал — ноль.
func maxAppliedVersion(t *testing.T, dsn string) uint {
	t.Helper()

	if !tableExists(t, dsn, migrationsTable) {
		return 0
	}

	var version uint

	require.NoError(t, connect(t, dsn).QueryRowContext(t.Context(), "SELECT COALESCE(MAX(version), 0) FROM "+migrationsTable).Scan(&version))

	return version
}

// connect открывает соединение для служебных запросов теста.
func connect(t *testing.T, dsn string) *sql.DB {
	t.Helper()

	db, err := Open(context.Background(), dsn)
	require.NoErrorf(t, err, "подключение к тестовой базе (%s) не удалось", RedactDSN(dsn))

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return db
}

// tableExists проверяет наличие таблицы в текущей схеме подключения.
func tableExists(t *testing.T, dsn, table string) bool {
	t.Helper()

	var exists bool

	err := connect(t, dsn).QueryRowContext(t.Context(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = current_schema() AND table_name = $1
		)`, table).Scan(&exists)
	require.NoError(t, err)

	return exists
}

// countRows возвращает число строк таблицы теста.
func countRows(t *testing.T, dsn, table string) int {
	t.Helper()

	var count int

	//nolint:queryargs // Имя таблицы строит этот же тест из литерала с временным суффиксом и сам создаёт её миграцией: это идентификатор объекта, а не значение.
	require.NoError(t, connect(t, dsn).QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count))

	return count
}
