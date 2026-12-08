package testdb

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Выбор режима и имени схемы проверяются без базы: отказ обязан происходить до обращения к ней.
func TestPlanSchemaModeSelection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		prefix     string
		provided   string
		wantErr    string
		wantPrefix string
		wantGiven  bool
	}{
		{name: "без предоставленной схемы — собственное имя", prefix: "helper_repo_", wantPrefix: "helper_repo_", wantGiven: false},
		{name: "предоставленная схема принята как есть", prefix: "helper_repo_", provided: "helper_shared", wantPrefix: "helper_shared", wantGiven: true},
		{name: "чужая схема отвергнута", prefix: "helper_repo_", provided: "public", wantErr: `имя схемы запрещено: схема "public"`},
		{name: "имя вне префикса отвергнуто", prefix: "helper_repo_", provided: "production", wantErr: `имя схемы запрещено: схема "production"`},
		{name: "имя с недопустимыми символами отвергнуто", prefix: "helper_repo_", provided: "helper-Bad", wantErr: `имя схемы запрещено: схема "helper-Bad"`},
		{name: "чужой префикс собственной схемы отвергнут", prefix: "repo_", wantErr: `префикс схемы запрещён: префикс "repo_"`},
		{name: "пустой префикс отвергнут", prefix: "", wantErr: `префикс схемы запрещён: префикс ""`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			schema, provided, err := planSchema(test.prefix, test.provided)

			if test.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), test.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.wantGiven, provided)
			assert.True(t, strings.HasPrefix(schema, test.wantPrefix), "имя %q обязано начинаться с %q", schema, test.wantPrefix)
		})
	}
}

// Имена собственных схем различаются даже при одном префиксе: два прогона одной базы не должны
// столкнуться именами.
func TestPlanSchemaOwnNamesAreUnique(t *testing.T) {
	t.Parallel()

	seen := map[string]struct{}{}

	for range 64 {
		schema, _, err := planSchema("helper_pipe_", "")
		require.NoError(t, err)

		require.NotContains(t, seen, schema, "имя %s повторилось", schema)

		seen[schema] = struct{}{}
	}
}

// Строка подключения обязана получать search_path, сохраняя прочие параметры: иначе прогон уйдёт
// в схему подключения по умолчанию.
func TestWithSearchPathSetsSchemaAndKeepsParams(t *testing.T) {
	t.Parallel()

	dsn, err := WithSearchPath("postgres://user:pass@localhost:5432/db?sslmode=disable", "helper_repo_1_2")
	require.NoError(t, err)
	assert.Contains(t, dsn, "search_path=helper_repo_1_2")
	assert.Contains(t, dsn, "sslmode=disable")

	// Прежнее значение search_path заменяется, а не накапливается.
	dsn, err = WithSearchPath("postgres://user:pass@localhost:5432/db?search_path=public&sslmode=disable", "helper_x")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(dsn, "search_path="), "search_path обязан остаться однократным: %s", dsn)

	_, err = WithSearchPath("host=localhost dbname=db", "helper_x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "URL-форме")

	// Пароль из исходной строки не должен кочевать в текст ошибки.
	_, err = WithSearchPath("postgres://user:secretpassword@host/%zz\nzz?sslmode=disable", "helper_x")
	if err != nil {
		assert.NotContains(t, err.Error(), "secretpassword")
	}
}

// Каталог миграций находится относительно файлов пакета, а не каталога прогона: тесты разных
// пакетов получают один и тот же абсолютный путь.
func TestMigrationsDirResolvesToProjectCatalog(t *testing.T) {
	t.Parallel()

	dir, err := MigrationsDir()
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(dir), "путь обязан быть абсолютным: %s", dir)
	assert.Equal(t, "migrations", filepath.Base(dir), "путь обязан вести в каталог миграций: %s", dir)

	up, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	require.NoError(t, err)
	assert.NotEmpty(t, up, "набор изменений схемы пуст")
}

func TestCheckIdent(t *testing.T) {
	t.Parallel()

	require.NoError(t, checkIdent("users"))
	require.NoError(t, checkIdent("task_status_events"))

	for _, bad := range []string{"Users", "users; DROP TABLE users", "public.users", "", "1table"} {
		require.Error(t, checkIdent(bad), "имя %q обязано отвергаться", bad)
	}
}

func TestPasswordHashIsRealBcrypt(t *testing.T) {
	t.Parallel()

	hash, err := PasswordHash("проверочный-пароль")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(hash, "$2a$") || strings.HasPrefix(hash, "$2b$"), "хеш обязан быть bcrypt: %s", hash)
}

func TestPrepareWithoutDSNFailsWithErrNoDSN(t *testing.T) {
	t.Setenv(EnvDSN, "")
	t.Setenv(EnvSchema, "")

	_, err := Prepare(t.Context(), "helper_test_")
	require.ErrorIs(t, err, ErrNoDSN)
}

func TestPrepareRejectsForeignSchemaBeforeAnyAccess(t *testing.T) {
	// Строка подключения указана, но недоступна: отказ на имени схемы обязан произойти раньше
	// попытки подключиться — по тексту ошибки видно, что база не трогалась.
	t.Setenv(EnvDSN, "postgres://user:pass@127.0.0.1:1/none?sslmode=disable")
	t.Setenv(EnvSchema, "public")

	_, err := Prepare(t.Context(), "helper_repo_")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `имя схемы запрещено: схема "public"`)
	assert.NotErrorIs(t, err, ErrNoDSN)
}
