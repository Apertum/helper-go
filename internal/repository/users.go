// Package repository содержит доступ к данным. Операторы языка запросов живут только здесь:
// слои сервиса и обработчиков работают с доменной моделью и ошибками этого пакета, а не со
// строками запросов и кодами PostgreSQL.
package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lib/pq"

	"helper-go/internal/models"
)

// uniqueViolation — код PostgreSQL unique_violation: нарушение уникального ограничения логина.
const uniqueViolation = "23505"

// Ошибки уровня хранилища. Слой сервиса различает их через errors.Is и не видит ошибок драйвера.
var (
	ErrUserNotFound = errors.New("учётная запись не найдена")
	ErrLoginTaken   = errors.New("логин занят")
)

// Запросы выбраны константами: один вызов Create обязан остаться одним обращением к базе
// (INSERT … RETURNING), иначе проверка применения схемы в тестах расходилась бы с кодом.
const (
	createUserQuery      = `INSERT INTO users (login, password_hash) VALUES ($1, $2) RETURNING id`
	selectUserByLoginSQL = `SELECT id, login, password_hash, created_at FROM users WHERE login = $1`
	selectUserByIDSQL    = `SELECT id, login, password_hash, created_at FROM users WHERE id = $1`
)

// Users — доступ к учётным записям. Соединение передаётся в конструктор и наружу не отдаётся:
// получить *sql.DB из этого пакета нельзя, поэтому за его пределы не уходит ни один запрос.
type Users struct {
	db *sql.DB
}

// NewUsers создаёт доступ к учётным записям поверх пула соединений.
func NewUsers(db *sql.DB) *Users {
	return &Users{db: db}
}

// Create добавляет учётную запись и возвращает назначенный базой идентификатор. Занятый логин
// отдаётся как ErrLoginTaken: уникальность обеспечивает схема, а не проверка «прочитать и вставить»,
// которая на параллельных запросах превращается в гонку.
func (r *Users) Create(ctx context.Context, login, hash string) (string, error) {
	var id string

	err := r.db.QueryRowContext(ctx, createUserQuery, login, hash).Scan(&id)
	switch {
	case err == nil:
		return id, nil
	case isLoginTaken(err):
		return "", fmt.Errorf("создание учётной записи: %w", ErrLoginTaken)
	default:
		return "", fmt.Errorf("создание учётной записи: %w", err)
	}
}

// ByLogin читает учётную запись по логину — единственному способу входа.
func (r *Users) ByLogin(ctx context.Context, login string) (models.User, error) {
	return r.one(ctx, selectUserByLoginSQL, login)
}

// ByID читает учётную запись по идентификатору из проверенного токена.
func (r *Users) ByID(ctx context.Context, id string) (models.User, error) {
	return r.one(ctx, selectUserByIDSQL, id)
}

// one выполняет одиночный выборку, сводя «нет строк» к различимой ошибке.
func (r *Users) one(ctx context.Context, query, arg string) (models.User, error) {
	var user models.User

	//nolint:queryargs // Текст запроса — пакетная константа, значения идут плейсхолдерами $n.
	err := r.db.QueryRowContext(ctx, query, arg).Scan(&user.ID, &user.Login, &user.PasswordHash, &user.CreatedAt)
	switch {
	case err == nil:
		return user, nil
	case errors.Is(err, sql.ErrNoRows):
		return models.User{}, fmt.Errorf("чтение учётной записи: %w", ErrUserNotFound)
	default:
		return models.User{}, fmt.Errorf("чтение учётной записи: %w", err)
	}
}

// isLoginTaken различает нарушение уникальности и прочие ошибки драйвера. Тип ошибки берётся у
// lib/pq — того же драйвера, на котором открыто соединение: ожидание ошибки другого пакета
// (например, pgx) сделало бы ветку занятого логина недостижимой.
func isLoginTaken(err error) bool {
	var pqErr *pq.Error

	return errors.As(err, &pqErr) && pqErr.Code == uniqueViolation
}
