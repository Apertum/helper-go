package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/database"
)

// Проверки самого механизма на живой базе. Как и остальные проверки с базой, без
// TEST_DATABASE_DSN они пропускаются, а не падают. Режим предоставленной схемы проверяется
// и без внешнего TEST_DATABASE_SCHEMA: проверка заводит собственную предоставленную схему
// вида helper_tdb_prov_… и удаляет её после прогона — имя остаётся в тестовом префиксе.

// requireDB — та же дисциплина пропуска, что у пакетов с базой.
func requireDB(t *testing.T) {
	t.Helper()

	if strings.TrimSpace(os.Getenv(EnvDSN)) == "" {
		t.Skipf("%s не задана: проверка требует доступный PostgreSQL", EnvDSN)
	}
}

// baseDSN возвращает строку подключения из переменной окружения (прогон уже проверен requireDB).
func baseDSN(t *testing.T) string {
	t.Helper()

	dsn := strings.TrimSpace(os.Getenv(EnvDSN))
	require.NotEmpty(t, dsn)

	return dsn
}

// ownSchemaPrefix — префикс собственных схем проверок этого пакета.
const ownSchemaPrefix = "helper_tdb_"

// newHandle готовит схему и гарантирует уборку даже при падении середины проверки.
func newHandle(t *testing.T) *Handle {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	handle, err := Prepare(ctx, ownSchemaPrefix)
	if errors.Is(err, ErrNoDSN) {
		t.Skipf("%s не задана: проверка требует доступный PostgreSQL", EnvDSN)
	}

	require.NoError(t, err, "подготовка схемы не удалась")

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()

		if finishErr := handle.Finish(cctx); finishErr != nil {
			t.Errorf("уборка схемы не выполнена: %v", finishErr)
		}
	})

	return handle
}

func connect(t *testing.T, h *Handle) *sql.DB {
	t.Helper()

	db, err := database.Open(context.Background(), h.DSN())
	require.NoError(t, err, "подключение к схеме %s не удалось", h.Schema())

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return db
}

func testContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	return ctx
}

func execOK(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()

	//nolint:queryargs // Запрос целиком передаёт вызывающий тест: здесь только выполнение, значений для плейсхолдеров в его запросах нет.
	_, err := db.ExecContext(testContext(t), query, args...)
	require.NoErrorf(t, err, "запрос не выполнен: %s", query)
}

// useProvidedSchema объявляет предоставленную схему: внешнюю, если прогон её задал, либо
// собственную временную helper_tdb_prov_…. Возвращает подключение к базе вне схемы прогона —
// им заводят посторонний объект и сверяют его сохранность.
func useProvidedSchema(t *testing.T) (conn *sql.DB, schema string) {
	t.Helper()

	requireDB(t)

	db, err := database.Open(context.Background(), baseDSN(t))
	require.NoError(t, err, "подключение к базе для настройки схемы не удалось")

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	if external := strings.TrimSpace(os.Getenv(EnvSchema)); external != "" {
		return db, external
	}

	//nolint:queryargs // Имя схемы строит код теста из константного префикса: это идентификатор, а не значение.
	name := fmt.Sprintf("helper_tdb_prov_%d", time.Now().UnixNano())

	execOK(t, db, "CREATE SCHEMA "+name)

	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		//nolint:queryargs // В DDL имя схемы плейсхолдером не передать: объект создал этот же прогон по константному префиксу.
		if _, dropErr := db.ExecContext(cctx, "DROP SCHEMA IF EXISTS "+name+" CASCADE"); dropErr != nil {
			t.Errorf("временная предоставленная схема %s не удалена: %v", name, dropErr)
		}
	})

	t.Setenv(EnvSchema, name)

	return db, name
}

// Встроенный режим: схема создаётся, миграции встают в неё, Finish удаляет схему целиком.
func TestOwnSchemaAppliesMigrationsAndDropsItself(t *testing.T) {
	requireDB(t)
	t.Setenv(EnvSchema, "")

	h := newHandle(t)
	require.NoError(t, h.Migrate(testContext(t)))
	assert.False(t, h.Provided())

	ctx := testContext(t)
	db := connect(t, h)

	for _, table := range []string{"processing_tasks", "schema_migrations"} {
		exists, err := TableExists(ctx, db, table)
		require.NoError(t, err)
		assert.Truef(t, exists, "миграции не создали %s", table)
	}

	require.NoError(t, h.Finish(ctx))

	var stillThere bool

	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NOT NULL", h.Schema()).Scan(&stillThere))
	assert.False(t, stillThere, "собственная схема обязана быть удалена прогоном")
}

// Предоставленная схема: две последовательные проверки проходят без ручного вмешательства;
// данные между прогонами не переходят, а canary-таблица, журнал версий и посторонний объект
// остаются нетронутыми.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestProvidedSchemaRunsSequentially(t *testing.T) {
	outside, providedSchema := useProvidedSchema(t)

	const login = "helper_tdb_sequential"

	execOK(t, outside, `
		CREATE TABLE IF NOT EXISTS `+providedSchema+`.helper_tdb_outside (id integer PRIMARY KEY, note text NOT NULL DEFAULT 'чужие данные')`)
	execOK(t, outside, "INSERT INTO "+providedSchema+".helper_tdb_outside (id) VALUES (1) ON CONFLICT DO NOTHING")

	first := newHandle(t)
	require.NoError(t, first.Migrate(testContext(t)))
	assert.True(t, first.Provided())

	ctx := testContext(t)
	db := connect(t, first)

	_, err := db.ExecContext(ctx, `INSERT INTO users (login, password_hash) VALUES ($1, $2)`, login, DummyPasswordHash())
	require.NoError(t, err)

	count, err := CountRows(ctx, db, "users")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	require.NoError(t, first.Finish(ctx))

	// Второй прогон стартует в той же схеме без ручных шагов: журнал сохранён, таблицы очищены.
	second := newHandle(t)
	require.NoErrorf(t, second.Migrate(testContext(t)), "повторное применение миграций не считается ошибкой")

	ctx2 := testContext(t)
	db2 := connect(t, second)

	count, err = CountRows(ctx2, db2, "users")
	require.NoError(t, err)
	assert.Zero(t, count, "данные предыдущего прогона не должны переходить")

	for _, table := range []string{canaryTable, "schema_migrations"} {
		kept, existsErr := TableExists(ctx2, db2, table)
		require.NoError(t, existsErr)
		assert.Truef(t, kept, "%s обязана пережить прогоны предоставленной схемы", table)
	}

	// Посторонний объект прогоны не тронули: он в той же схеме, но вне набора миграций.
	outsideSchema := second.Schema()

	var note string

	require.NoError(t, outside.QueryRowContext(ctx2,
		//nolint:queryargs // Имя схемы даёт Handle этого же прогона (своя — по константному префиксу, предоставленная — с проверкой префикса): это идентификатор объекта, плейсхолдером его не передать.
		"SELECT note FROM "+outsideSchema+".helper_tdb_outside WHERE id = 1").Scan(&note))
	assert.Equal(t, "чужие данные", note, "данные посторонней таблицы изменены")

	require.NoError(t, second.Finish(ctx2))
}

// Учётная запись прогона убирается по требованию вызывающего теста.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestDeleteUserRemovesTestAccount(t *testing.T) {
	useProvidedSchema(t)

	h := newHandle(t)
	require.NoError(t, h.Migrate(testContext(t)))

	db := connect(t, h)
	ctx := testContext(t)

	_, err := db.ExecContext(ctx, `INSERT INTO users (login, password_hash) VALUES ($1, $2)`, "helper_tdb_del", DummyPasswordHash())
	require.NoError(t, err)

	require.NoError(t, DeleteUser(ctx, db, "helper_tdb_del"))

	count, err := CountRows(ctx, db, "users")
	require.NoError(t, err)
	assert.Zero(t, count)

	require.NoError(t, h.Finish(ctx))
}

// История переходов читается общим механизмом в порядке вставки, пустые значения становятся
// пустыми строками.
func TestEventsOfReadsHistoryInOrder(t *testing.T) {
	requireDB(t)
	t.Setenv(EnvSchema, "")

	h := newHandle(t)
	require.NoError(t, h.Migrate(testContext(t)))

	db := connect(t, h)
	ctx := testContext(t)

	var userID, meetingID, taskID string

	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO users (login, password_hash) VALUES ($1, $2) RETURNING id`, "helper_tdb_events", DummyPasswordHash()).Scan(&userID))
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO meetings (user_id, source_name, content_type, size_bytes) VALUES ($1, 'встреча.mp3', 'audio/mpeg', 5) RETURNING id`,
		userID).Scan(&meetingID))
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO processing_tasks (meeting_id, status) VALUES ($1, 'created') RETURNING id`, meetingID).Scan(&taskID))

	for _, step := range []struct{ from, to, reason string }{
		{"", "created", ""},
		{"created", "processing", ""},
		{"processing", "failed", "клиент недоступен"},
	} {
		_, err := db.ExecContext(ctx, `
			INSERT INTO task_status_events (task_id, from_status, to_status, reason)
			VALUES ($1, NULLIF($2, ''), $3, NULLIF($4, ''))`, taskID, step.from, step.to, step.reason)
		require.NoError(t, err)
	}

	events, err := EventsOf(ctx, db, taskID)
	require.NoError(t, err)
	require.Len(t, events, 3)
	assert.Equal(t, StatusEvent{To: "created"}, events[0])
	assert.Equal(t, StatusEvent{From: "created", To: "processing"}, events[1])
	assert.Equal(t, StatusEvent{From: "processing", To: "failed", Reason: "клиент недоступен"}, events[2])

	empty, err := EventsOf(ctx, db, "00000000-0000-0000-0000-000000000000")
	require.NoError(t, err)
	assert.Empty(t, empty, "пустая история не считается ошибкой")

	require.NoError(t, h.Finish(ctx))
}

// Повторный Finish безопасен: проверка вызывает его явно, а t.Cleanup повторяет гарантию уборки.
func TestFinishIsIdempotent(t *testing.T) {
	requireDB(t)
	t.Setenv(EnvSchema, "")

	h := newHandle(t)

	ctx := testContext(t)
	require.NoError(t, h.Finish(ctx))
	require.NoError(t, h.Finish(ctx))
}
