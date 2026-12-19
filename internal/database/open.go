// Package database подключается к PostgreSQL и применяет изменения схемы.
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	// Драйвер pq регистрируется в database/sql самим фактом импорта: явных вызовов из пакета
	// нет, соединение открывается через sql.Open("postgres", …).
	_ "github.com/lib/pq"
)

// Лимиты пула соединений и таймаут проверки доступности зафиксированы кодом и не настраиваются.
const (
	// PingTimeout ограничивает проверку доступности базы — и при старте, и в проверке готовности.
	PingTimeout = 5 * time.Second

	maxOpenConns    = 25
	maxIdleConns    = 5
	connMaxLifetime = 5 * time.Minute
)

// driverName — имя драйвера, который регистрирует импорт lib/pq.
const driverName = "postgres"

// openFn — единственное обращение пакета к sql.Open. В тестах подменяется драйвером go-sqlmock:
// имя драйвера в вызове фиксировано, и иначе поведение проверки доступности не проверить.
var openFn = sql.Open

// Open создаёт пул соединений с явными лимитами и проверяет доступность базы ограниченным по
// времени действием.
//
// При неудачной проверке пул закрывается здесь же: вызывающий код не должен получать соединения,
// с которыми потом невозможно работать. Строка подключения в текст ошибки не попадает — для
// диагностики служит RedactDSN.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := openFn(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("открытие пула соединений PostgreSQL: %w", err)
	}

	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxIdleConns)
	db.SetConnMaxLifetime(connMaxLifetime)

	pingCtx, cancel := context.WithTimeout(ctx, PingTimeout)
	defer cancel()

	if pingErr := db.PingContext(pingCtx); pingErr != nil {
		return nil, errors.Join(
			fmt.Errorf("проверка доступности PostgreSQL: %w", pingErr),
			closeAfterFailure(db),
		)
	}

	return db, nil
}

// closeAfterFailure закрывает пул после неудачного пинга и превращает ошибку закрытия в часть
// итоговой ошибки: соединение могло открыться частично, и молчать об этом нельзя.
func closeAfterFailure(db *sql.DB) error {
	if err := db.Close(); err != nil {
		return fmt.Errorf("закрытие пула после неудачной проверки: %w", err)
	}

	return nil
}
