package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

const (
	testLogin = "ivan.petrov"
	testHash  = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
	testID    = "3f2b1c9a-8d4e-4a6b-9c1d-2e5f7a8b9c0d"
)

// newMock подставляет мокированное соединение вместо настоящего пула: запрос сверяется буквально,
// поэтому расхождение с константой пакета заметно сразу.
func newMock(t *testing.T) (*Users, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return NewUsers(db), mock
}

func TestUsersCreate(t *testing.T) {
	t.Parallel()

	repo, mock := newMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(createUserQuery)).
		WithArgs(testLogin, testHash).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(testID))

	id, err := repo.Create(context.Background(), testLogin, testHash)

	require.NoError(t, err)
	assert.Equal(t, testID, id)
	require.NoError(t, mock.ExpectationsWereMet(), "вставка обязана остаться одним запросом INSERT … RETURNING")
}

// TestUsersCreateLoginTaken проверяет распознавание занятого логина по ошибке lib/pq: ответ 409
// строится на этом различении, а не на тексте сообщения.
func TestUsersCreateLoginTaken(t *testing.T) {
	t.Parallel()

	repo, mock := newMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(createUserQuery)).
		WithArgs(testLogin, testHash).
		WillReturnError(&pq.Error{Code: uniqueViolation, Message: "duplicate key value violates unique constraint"})

	id, err := repo.Create(context.Background(), testLogin, testHash)

	assert.Empty(t, id)
	require.ErrorIs(t, err, ErrLoginTaken)
	assert.NotContains(t, err.Error(), testHash, "хеш пароля не должен попадать в текст ошибки")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestUsersCreateWrapsOtherErrors проверяет, что ошибка драйвера с иным кодом не принимается за
// занятый логин и возвращается с причиной, различимой через errors.As.
func TestUsersCreateWrapsOtherErrors(t *testing.T) {
	t.Parallel()

	repo, mock := newMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(createUserQuery)).
		WithArgs(testLogin, testHash).
		WillReturnError(oversizedValueError())

	_, err := repo.Create(context.Background(), testLogin, testHash)

	require.Error(t, err)
	require.NotErrorIs(t, err, ErrLoginTaken)

	var pqErr *pq.Error
	require.ErrorAs(t, err, &pqErr)
	assert.EqualValues(t, "22001", pqErr.Code, "причина драйвера должна сохраняться")
}

// oversizedValueError — ошибка драйвера о слишком длинном значении, завёрнутая в сервисную причину.
func oversizedValueError() error {
	//nolint:formatmismatch // *pq.Error — ошибка: %w нужна, чтобы errors.As её видел.
	return fmt.Errorf("выполнение запроса: %w", &pq.Error{Code: "22001", Message: "value too long"})
}

// wrappedUniqueError — нарушение уникальности под сервисной причиной: её обязаны узнать через errors.As.
func wrappedUniqueError() error {
	//nolint:formatmismatch // *pq.Error — ошибка: %w нужна, чтобы errors.As её видел.
	return fmt.Errorf("запрос: %w", &pq.Error{Code: uniqueViolation})
}

// errBroken — ошибка соединения, которую репозиторий обязан вернуть с причиной, а не проглотить.
var errBroken = errors.New("соединение разорвано")

// readColumns и readCreatedAt — столбцы и содержимое строки учётной записи в ответах выборок.
var (
	readColumns   = []string{"id", "login", "password_hash", "created_at"}
	readCreatedAt = time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
)

func TestUsersByLoginReturnsUser(t *testing.T) {
	t.Parallel()

	repo, mock := newMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(selectUserByLoginSQL)).
		WithArgs(testLogin).
		WillReturnRows(sqlmock.NewRows(readColumns).AddRow(testID, testLogin, testHash, readCreatedAt))

	user, err := repo.ByLogin(context.Background(), testLogin)

	require.NoError(t, err)
	assert.Equal(t, models.User{ID: testID, Login: testLogin, PasswordHash: testHash, CreatedAt: readCreatedAt}, user)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUsersByIDReturnsUser(t *testing.T) {
	t.Parallel()

	repo, mock := newMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(selectUserByIDSQL)).
		WithArgs(testID).
		WillReturnRows(sqlmock.NewRows(readColumns).AddRow(testID, testLogin, testHash, readCreatedAt))

	user, err := repo.ByID(context.Background(), testID)

	require.NoError(t, err)
	assert.Equal(t, models.User{ID: testID, Login: testLogin, PasswordHash: testHash, CreatedAt: readCreatedAt}, user)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestUsersByLoginNotFound проверяет, что отсутствие строки становится различимой ошибкой сервиса,
// а ошибкой драйвера наружу не уходит.
func TestUsersByLoginNotFound(t *testing.T) {
	t.Parallel()

	repo, mock := newMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(selectUserByLoginSQL)).
		WithArgs(testLogin).
		WillReturnError(sql.ErrNoRows)

	user, err := repo.ByLogin(context.Background(), testLogin)

	require.ErrorIs(t, err, ErrUserNotFound)
	require.NotErrorIs(t, err, sql.ErrNoRows, "ошибка драйвера не должна просачиваться в слой сервиса")
	assert.Equal(t, models.User{}, user, "при ошибке частичное значение возвращаться не должно")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUsersByIDKeepsDriverError(t *testing.T) {
	t.Parallel()

	repo, mock := newMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(selectUserByIDSQL)).
		WithArgs(testID).
		WillReturnError(errBroken)

	user, err := repo.ByID(context.Background(), testID)

	require.Error(t, err)
	require.ErrorIs(t, err, errBroken, "причина драйвера обязана сохраняться")
	require.NotErrorIs(t, err, ErrUserNotFound, "сбой чтения нельзя выдавать за отсутствие записи")
	assert.Equal(t, models.User{}, user)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestUsersCancelContext проверяет, что контекст доходит до запроса: отменённый контекст прерывает
// обращение к базе, чего не было бы у вариантов API без контекста.
func TestUsersCancelContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name string
		call func(*Users) error
	}{
		{name: "создание", call: func(repo *Users) error {
			_, err := repo.Create(ctx, testLogin, testHash)

			return err
		}},
		{name: "чтение по логину", call: func(repo *Users) error {
			_, err := repo.ByLogin(ctx, testLogin)

			return err
		}},
		{name: "чтение по идентификатору", call: func(repo *Users) error {
			_, err := repo.ByID(ctx, testID)

			return err
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repo, _ := newMock(t)

			require.ErrorIs(t, tc.call(repo), context.Canceled)
		})
	}
}

func TestIsLoginTaken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "нарушение уникальности", err: &pq.Error{Code: uniqueViolation}, want: true},
		{name: "нарушение уникальности в оборачивании", err: wrappedUniqueError(), want: true},
		{name: "иное нарушение ограничения", err: &pq.Error{Code: "23503"}, want: false},
		{name: "прочая ошибка драйвера", err: &pq.Error{Code: "XX000"}, want: false},
		{name: "текст вместо ошибки драйвера", err: errors.New("duplicate key value"), want: false},
		{name: "отсутствие строки", err: sql.ErrNoRows, want: false},
		{name: "нет ошибки", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, isLoginTaken(tc.err))
		})
	}
}
