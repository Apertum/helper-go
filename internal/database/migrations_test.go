package database

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Тесты без базы проверяют только собственную проверку каталога: применение изменений схемы
// требует PostgreSQL и покрыто интеграционным тестом (integration_test.go).
func TestRunMigrationsMissingDirectory(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "absent")

	err := RunMigrations("postgres://localhost:1/helper", path)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "каталог миграций")
	assert.Contains(t, err.Error(), path)
}

func TestRunMigrationsPathIsNotDirectory(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "000001_init.up.sql")
	require.NoError(t, os.WriteFile(path, []byte("CREATE TABLE helper_not_a_directory (id integer);\n"), 0o600))

	err := RunMigrations("postgres://localhost:1/helper", path)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "это не каталог")
}

// TestCheckMigrationsDirEmptyIsNotError фиксирует различие из спеки: пустой каталог легален
// (он заполняется по мере разработки схемы), отсутствующий — ошибка запуска.
func TestCheckMigrationsDirEmptyIsNotError(t *testing.T) {
	t.Parallel()

	require.NoError(t, checkMigrationsDir(t.TempDir()))
}

// Пустой каталог не должен доходить до драйвера: проверка не требует базы, а запуск сервиса
// продолжится, даже если база уже содержит применённую версию.
func TestRunMigrationsEmptyDirectorySkipsDriver(t *testing.T) {
	t.Parallel()

	require.NoError(t, RunMigrations("postgres://localhost:1/absent", t.TempDir()))
}

// writeMigrationFiles создаёт пару файлов изменения с указанным номером версии и уникальным именем
// таблицы.
func writeMigrationFiles(t *testing.T, dir string, version uint, table string) {
	t.Helper()

	up := "CREATE TABLE " + table + " (id integer primary key);\n"
	down := "DROP TABLE " + table + ";\n"

	base := filepath.Join(dir, fmt.Sprintf("%08d_create_%s", version, table))

	require.NoError(t, os.WriteFile(base+".up.sql", []byte(up), 0o600))
	require.NoError(t, os.WriteFile(base+".down.sql", []byte(down), 0o600))
}
