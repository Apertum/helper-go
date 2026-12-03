package repository

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/database"
	"helper-go/internal/testdb"
)

// Интеграционные проверки пакета работают через общий механизм internal/testdb: без
// TEST_DATABASE_DSN прогон пропускается, схема — собственная уникальная или предоставленная
// переменной TEST_DATABASE_SCHEMA. Префикс helper_repo_ сохранён: на него ссылается README.
const repoSchemaPrefix = "helper_repo_"

// usersVersion — версия изменения, создающего таблицу users (migrations/000001_create_users).
const usersVersion = uint(1)

// testDSN возвращает строку подключения к схеме прогона с применёнными изменениями схемы.
func testDSN(t *testing.T) string {
	t.Helper()

	return prepareRun(t, true)
}

// testDSNBare возвращает схему без предварительного применения изменений: проверкам применения
// миграций нужен журнал версий в исходном состоянии.
func testDSNBare(t *testing.T) string {
	t.Helper()

	return prepareRun(t, false)
}

func prepareRun(t *testing.T, applyChanges bool) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	handle, err := testdb.Prepare(ctx, repoSchemaPrefix)
	if errors.Is(err, testdb.ErrNoDSN) {
		t.Skipf("%s не задана: тест требует доступный PostgreSQL", testdb.EnvDSN)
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

	if applyChanges {
		require.NoError(t, handle.Migrate(ctx), "изменения схемы не применены")
	}

	return handle.DSN()
}

// migrationsDir возвращает абсолютный путь каталога файлов схемы: тест применяет настоящие файлы,
// а не заготовленные копии.
func migrationsDir(t *testing.T) string {
	t.Helper()

	dir, err := testdb.MigrationsDir()
	require.NoError(t, err, "каталог миграций не определён")

	return dir
}

// connect открывает пул соединений теста и закрывает его по завершении.
func connect(t *testing.T, dsn string) *sql.DB {
	t.Helper()

	db, err := database.Open(context.Background(), dsn)
	require.NoErrorf(t, err, "подключение к тестовой базе (%s) не удалось", database.RedactDSN(dsn))

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return db
}

// tableExists проверяет таблицу в текущей схеме подключения.
func tableExists(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()

	exists, err := testdb.TableExists(context.Background(), db, table)
	require.NoError(t, err)

	return exists
}

// maxVersion возвращает максимальную применённую версию схемы; отсутствующий журнал — ноль.
func maxVersion(t *testing.T, db *sql.DB) uint {
	t.Helper()

	if !tableExists(t, db, "schema_migrations") {
		return 0
	}

	var version uint

	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version))

	return version
}

// countLogins возвращает число учётных записей с указанным логином.
func countLogins(t *testing.T, db *sql.DB, login string) int {
	t.Helper()

	var count int

	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM users WHERE login = $1`, login).Scan(&count))

	return count
}

// TestUsersMigrationAppliesOnce проверяет на реальной базе, что изменение 000001 заводит таблицу
// users в схеме прогона, повторный вызов даёт состояние «изменений нет» и не трогает данные,
// а журнал версий остаётся в той же схеме.
func TestUsersMigrationAppliesOnce(t *testing.T) {
	t.Parallel()

	const login = "helper_users_migration"

	dsn := testDSNBare(t)
	db := connect(t, dsn)

	dir := migrationsDir(t)
	require.NoError(t, database.RunMigrations(dsn, dir), "первый вызов обязан применить изменение")

	assert.True(t, tableExists(t, db, "users"), "миграция не создала таблицу users")
	assert.True(t, tableExists(t, db, "schema_migrations"), "журнал версий обязан появиться в схеме подключения")
	assert.GreaterOrEqual(t, maxVersion(t, db), usersVersion)

	_, err := db.ExecContext(t.Context(), `INSERT INTO users (login, password_hash) VALUES ($1, $2)`, login, testdb.DummyPasswordHash())
	require.NoError(t, err)

	require.NoError(t, database.RunMigrations(dsn, dir), "повторный вызов не должен считаться ошибкой")
	assert.Equal(t, 1, countLogins(t, db, login), "повторное применение не должно трогать данные")
}

// TestUsersCreateRejectsDuplicateLogin — единственная проверка design D3: отличить нарушение
// уникальности от прочей ошибки драйвера можно только на настоящем PostgreSQL, моки отдают ровно ту
// ошибку, которую им подложили. Прогон без TEST_DATABASE_DSN подтверждением этого не считается.
func TestUsersCreateRejectsDuplicateLogin(t *testing.T) {
	t.Parallel()

	const login = "helper_duplicate_login"

	db := connect(t, testDSN(t))

	repo := NewUsers(db)
	ctx := context.Background()

	id, err := repo.Create(ctx, login, testdb.DummyPasswordHash())
	require.NoError(t, err, "первая вставка обязана пройти")
	assert.NotEmpty(t, id, "идентификатор назначает схема")

	_, err = repo.Create(ctx, login, testdb.DummyPasswordHash())
	require.ErrorIs(t, err, ErrLoginTaken, "повторный логин обязан различаться как занятый")

	assert.Equal(t, 1, countLogins(t, db, login), "второй запрос не должен оставить строку")

	byLogin, err := repo.ByLogin(ctx, login)
	require.NoError(t, err)
	assert.Equal(t, id, byLogin.ID)

	byID, err := repo.ByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, byLogin, byID, "чтение по логину и по идентификатору даёт одну и ту же запись")

	_, err = repo.ByLogin(ctx, "net-takogo-LOGIN")
	require.ErrorIs(t, err, ErrUserNotFound)
}
