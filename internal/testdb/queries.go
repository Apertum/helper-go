package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"

	"golang.org/x/crypto/bcrypt"
)

// queryIdentPattern — вид имени таблицы, допустимый для подстановки в запрос тестовых выборок.
var queryIdentPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// dummyPasswordHash — значение обязательного столбца password_hash для тестовых учётных записей,
// заводимых напрямую (без сервиса хеширования): содержимое столбца схема не проверяет.
const dummyPasswordHash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy" //nolint:gosec // G101: фиктивный хеш, а не секрет.

// DummyPasswordHash возвращает фиктивное значение хеша пароля для прямых вставок в users.
func DummyPasswordHash() string { return dummyPasswordHash }

// PasswordHash вычисляет настоящий bcrypt-хеш: проверка, читающая сравнение паролей сервисом,
// заводит учётную запись тем же алгоритмом.
func PasswordHash(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)

	return string(hash), err
}

// StatusEvent — одна запись истории переходов задачи; пустые From и Reason означают отсутствие
// значения в схеме (первый переход, отказ без причины).
type StatusEvent struct {
	From   string
	To     string
	Reason string
}

// EventsOf читает историю переходов задачи в порядке вставки. Пустая история — не ошибка:
// отсутствие записей проверяет вызывающий тест.
func EventsOf(ctx context.Context, db *sql.DB, taskID string) ([]StatusEvent, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(from_status, ''), to_status, COALESCE(reason, '')
		  FROM task_status_events
		 WHERE task_id = $1
		 ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("история переходов задачи не прочитана: %w", err)
	}

	defer func() { _ = rows.Close() }() //nolint:errdiscarded // История уже выбрана в срез, ошибке закрытия сообщать некуда.

	var events []StatusEvent

	for rows.Next() {
		var event StatusEvent
		if err = rows.Scan(&event.From, &event.To, &event.Reason); err != nil {
			return nil, fmt.Errorf("запись истории переходов не прочитана: %w", err)
		}

		events = append(events, event)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение истории переходов прервано: %w", err)
	}

	return events, nil
}

// DeleteUser убирает учётную запись тестового логина: повторный прогон не должен столкнуться
// с занятым именем, а режим предоставленной схемы не оставляет за собой учётных записей.
func DeleteUser(ctx context.Context, db *sql.DB, login string) error {
	if _, err := db.ExecContext(ctx, "DELETE FROM users WHERE login = $1", login); err != nil {
		return fmt.Errorf("учётная запись %s не удалена: %w", login, err)
	}

	return nil
}

// DeleteMeetingsOfUser убирает встречи автора указанной учётной записи со всеми связанными строками:
// каскад внешних ключёв снимает содержимое, задачи, историю переходов и результаты. Прогон обязан
// чистить свои встречи — в режиме предоставленной схемы их больше некому убрать.
func DeleteMeetingsOfUser(ctx context.Context, db *sql.DB, login string) error {
	_, err := db.ExecContext(ctx,
		"DELETE FROM meetings WHERE user_id = (SELECT id FROM users WHERE login = $1)", login)
	if err != nil {
		return fmt.Errorf("тестовые встречи %s не удалены: %w", login, err)
	}

	return nil
}

// TableExists проверяет наличие таблицы в текущей схеме подключения.
func TableExists(ctx context.Context, db *sql.DB, table string) (bool, error) {
	if err := checkIdent(table); err != nil {
		return false, err
	}

	var exists bool

	err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = current_schema() AND table_name = $1
		)`, table).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("проверка таблицы %s не выполнена: %w", table, err)
	}

	return exists, nil
}

// CountRows возвращает число строк таблицы текущей схемы подключения.
func CountRows(ctx context.Context, db *sql.DB, table string) (int, error) {
	if err := checkIdent(table); err != nil {
		return 0, err
	}

	var count int

	//nolint:queryargs // Имя таблицы проверено checkIdent до подстановки: плейсхолдером идентификатор не закрыть.
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
		return 0, fmt.Errorf("подсчёт строк таблицы %s не выполнен: %w", table, err)
	}

	return count, nil
}

// checkIdent отвергает имена, недопустимые для подстановки в запрос: тестовые выборки оперируют
// именами из кода, а не вводом пользователя.
func checkIdent(name string) error {
	if !queryIdentPattern.MatchString(name) {
		return ErrIdentName
	}

	return nil
}
