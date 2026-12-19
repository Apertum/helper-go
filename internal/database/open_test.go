package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretDSN — строка подключения с паролем: по нему проверяют, что тексты ошибок его не раскрывают.
const secretDSN = "postgres://app:secretpass@localhost:5432/helper?sslmode=disable" //nolint:gosec // G101: вымышленный пароль: по нему проверяют маскирование.

// withDriver подменяет открытие соединений драйвером go-sqlmock, чтобы проверить проверку
// доступности без реальной базы. Закрытия expects обязывает тест объявить ExpectClose, если он сам
// или ожидаемый путь кода закрывает пул; в t.Cleanup остаток закрывается молча — его задача
// освободить соединение, а не утверждать факт.
func withDriver(t *testing.T) sqlmock.Sqlmock {
	t.Helper()

	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)

	old := openFn
	openFn = func(string, string) (*sql.DB, error) { return db, nil }

	t.Cleanup(func() {
		openFn = old
		_ = db.Close() //nolint:errdiscarded // Мнимое соединение закрывают в уборке.
	})

	return mock
}

//nolint:paralleltest // тест подменяет общее состояние процесса (вывод журнала, каталог) — параллельные проверки перетирают его.
func TestOpenReturnsPingError(t *testing.T) {
	mock := withDriver(t)
	mock.ExpectPing().WillReturnError(errors.New("connection refused"))
	mock.ExpectClose()

	db, err := Open(context.Background(), secretDSN)

	require.Error(t, err)
	assert.Nil(t, db)
	assert.Contains(t, err.Error(), "connection refused")
	assert.NotContains(t, err.Error(), "закрытие пула", "закрытие после неудачной проверки прошло штатно")
	assert.NotContains(t, err.Error(), "secretpass", "пароль из строки подключения в ошибку не попадает")
	assert.NoError(t, mock.ExpectationsWereMet())
}

//nolint:paralleltest // тест подменяет общее состояние процесса (вывод журнала, каталог) — параллельные проверки перетирают его.
func TestOpenAppliesPoolLimits(t *testing.T) {
	mock := withDriver(t)
	mock.ExpectPing()
	mock.ExpectClose()

	db, err := Open(context.Background(), secretDSN)

	require.NoError(t, err)

	assert.Equal(t, maxOpenConns, db.Stats().MaxOpenConnections)

	// Закрытие до проверки ожиданий: ExpectationsWereMet обязано видеть исполненным и ExpectClose.
	require.NoError(t, db.Close())
	assert.NoError(t, mock.ExpectationsWereMet())
}

//nolint:paralleltest // тест подменяет переменную верхнего уровня пакета: параллельные проверки читают чужое значение.
func TestOpenWrapsDriverError(t *testing.T) {
	old := openFn
	openFn = func(string, string) (*sql.DB, error) { return nil, errors.New("неизвестный драйвер") }

	t.Cleanup(func() { openFn = old })

	db, err := Open(context.Background(), "host=localhost")

	require.Error(t, err)
	assert.Nil(t, db)
	assert.Contains(t, err.Error(), "открытие пула соединений PostgreSQL")
	assert.NotContains(t, err.Error(), "host=", "строка подключения в ошибке не воспроизводится")
}
