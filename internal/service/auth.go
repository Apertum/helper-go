// Package service содержит прикладные правила сервиса. Зависимости слой описывает узкими
// интерфейсами у себя и получает их в конструкторе: ни SQL, ни способа подписи токенов он не видит.
package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"golang.org/x/crypto/bcrypt"

	"helper-go/internal/auth"
	"helper-go/internal/models"
	"helper-go/internal/repository"
)

// Границы правил учётной записи. Логин — 3..64 символа открытого набора; пароль не короче 8 байт,
// а верхняя граница равна пределу bcrypt: более длинное значение он обрезает молча, поэтому такой
// пароль отбраковывается на входе, а не хранится усечённым. Требований к составу (заглавная, цифра,
// спецсимвол) сознательно нет — они снижают энтропию.
const (
	minLoginLen    = 3
	maxLoginLen    = 64
	minPasswordLen = 8
	maxPasswordLen = 72
)

// bcryptCost — параметр стойкости хранения паролей, а не режим работы процесса: настройкой не
// становится и берётся константой библиотеки.
const bcryptCost = bcrypt.DefaultCost

// dummyHash — хеш фиктивного значения той же стоимости, что и настоящие. Он проверяется, когда
// учётной записи нет, чтобы стоимость отказа не отличалась от стоимости неверного пароля: без этой
// проверки по времени ответа перечисляются существующие логины. Учётными данными не является —
// учётной записи с таким хешем в базе нет и быть не может.
const dummyHash = "$2a$10$uCh4ObhoGdDKUG6S2SPzCuC0UNiCh2h1IjdCestH2rMJYxye/i3iq"

// loginPattern — разрешённый набор символов логина; якоря обязательны, иначе суффикс «; DROP …»
// проходил бы проверку как допустимый логин.
var loginPattern = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)

// Ошибки уровня сервиса. Отличаются через errors.Is; сравнение «==» с ними не работает уже на
// первом оборачивании.
var (
	// ErrInvalidCredentials — единый ответ на неизвестный логин и на неверный пароль.
	ErrInvalidCredentials = errors.New("неверный логин или пароль")
	ErrLoginTaken         = errors.New("логин занят")
	ErrInvalidLogin       = errors.New("логин не соответствует правилам")
	ErrInvalidPassword    = errors.New("пароль не соответствует правилам")
	ErrInvalidToken       = errors.New("токен недействителен")
	ErrInternal           = errors.New("внутренняя ошибка сервиса")
)

// UserStorage — то, что сервису нужно от хранилища учётных записей. Реализация — repository.Users;
// интерфейс объявлен здесь, чтобы смена хранилища не меняла этот пакет.
type UserStorage interface {
	Create(ctx context.Context, login, hash string) (string, error)
	ByLogin(ctx context.Context, login string) (models.User, error)
	ByID(ctx context.Context, id string) (models.User, error)
}

// Tokens — то, что сервису нужно от издателя токенов.
type Tokens interface {
	Issue(id, login string) (auth.TokenPair, error)
	Verify(raw string, want auth.Kind) (*auth.Claims, error)
}

// Session — результат успешного входа, регистрации или обновления: учётная запись и пара токенов.
type Session struct {
	User   models.User
	Tokens auth.TokenPair
}

// Auth — сервис правил аутентификации.
type Auth struct {
	users  UserStorage
	tokens Tokens
}

// NewAuth собирает сервис над хранилищем и издателем токенов.
func NewAuth(users UserStorage, tokens Tokens) *Auth {
	return &Auth{users: users, tokens: tokens}
}

// Register создаёт учётную запись и выдаёт пару токенов. Пароль не покидает сервис: в хранилище
// уходит только хеш, в ответ — идентификатор, логин и токены.
func (a *Auth) Register(ctx context.Context, login, password string) (Session, error) {
	if err := checkCredentials(login, password); err != nil {
		return Session{}, err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return Session{}, fmt.Errorf("%w: вычисление хеша пароля: %w", ErrInternal, err)
	}

	id, err := a.users.Create(ctx, login, string(hash))
	switch {
	case err == nil:
	case errors.Is(err, repository.ErrLoginTaken):
		return Session{}, fmt.Errorf("регистрация: %w", ErrLoginTaken)
	default:
		return Session{}, fmt.Errorf("%w: регистрация: %w", ErrInternal, err)
	}

	pair, err := a.tokens.Issue(id, login)
	if err != nil {
		return Session{}, fmt.Errorf("%w: выпуск токенов: %w", ErrInternal, err)
	}

	return Session{User: models.User{ID: id, Login: login}, Tokens: pair}, nil
}

// Login проверяет пароль и выдаёт пару токенов. Отказ одинаков для неизвестного логина и неверного
// пароля — одним значением ошибки и одной стоимостью проверки.
func (a *Auth) Login(ctx context.Context, login, password string) (Session, error) {
	if err := checkCredentials(login, password); err != nil {
		return Session{}, err
	}

	user, err := a.users.ByLogin(ctx, login)
	switch {
	case errors.Is(err, repository.ErrUserNotFound):
		// Результат отбрасывается: важна сама затрата времени, сопоставимая с проверкой пароля.
		//nolint:errdiscarded // Задержка нужна, результат не используется: исход одинаков для всех логинов.
		_ = bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte(password))

		return Session{}, ErrInvalidCredentials
	case err != nil:
		return Session{}, fmt.Errorf("%w: чтение учётной записи: %w", ErrInternal, err)
	}

	//nolint:errorreturn // Различать «неверный пароль» и «испорченный хеш» наружу нельзя — это оракул подбора.
	if err = bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		return Session{}, ErrInvalidCredentials
	}

	pair, err := a.tokens.Issue(user.ID, user.Login)
	if err != nil {
		return Session{}, fmt.Errorf("%w: выпуск токенов: %w", ErrInternal, err)
	}

	return Session{User: user, Tokens: pair}, nil
}

// Refresh меняет пару токенов по обновляющему токену. Хранилище не читается: назначение и срок
// заверены подписью, поэтому обновление не отличает удалённую позже учётную запись — окно равно
// сроку обновляющего токена (design D10). Прежняя пара остаётся принимаемой до истечения своего
// срока: множеств отзыва нет (design D11).
func (a *Auth) Refresh(_ context.Context, refreshToken string) (Session, error) {
	claims, err := a.tokens.Verify(refreshToken, auth.KindRefresh)
	if err != nil {
		return Session{}, fmt.Errorf("%w: разбор обновляющего токена: %w", ErrInvalidToken, err)
	}

	pair, err := a.tokens.Issue(claims.Subject, claims.Login)
	if err != nil {
		return Session{}, fmt.Errorf("%w: выпуск токенов: %w", ErrInternal, err)
	}

	return Session{User: models.User{ID: claims.Subject, Login: claims.Login}, Tokens: pair}, nil
}

// Account читает учётную запись по идентификатору из проверенного токена. Идентификатор, присланный
// клиентом в теле или строке запроса, сюда не попадает: источником идентичности служит токен.
func (a *Auth) Account(ctx context.Context, id string) (models.User, error) {
	user, err := a.users.ByID(ctx, id)
	switch {
	case err == nil:
		return user, nil
	case errors.Is(err, repository.ErrUserNotFound):
		return models.User{}, fmt.Errorf("чтение учётной записи: %w", ErrInvalidCredentials)
	default:
		return models.User{}, fmt.Errorf("%w: чтение учётной записи: %w", ErrInternal, err)
	}
}

// Logout существует ради маршрута и честного описания поведения: серверных действий у выхода нет.
// Выданный токен доступа остаётся действительным до конца accessTTL — отзыв потребовал бы состояния
// и оформляется отдельным изменением (design D11).
//
//nolint:methodtofunc // метод входит в набор операций сервиса.
func (*Auth) Logout() error { return nil }

// checkCredentials проверяет формы значений до обращения к хранилищу: пустой логин не должен
// уходить в выборку.
func checkCredentials(login, password string) error {
	switch {
	case login == "":
		return fmt.Errorf("%w: логин пуст", ErrInvalidLogin)
	case len(login) < minLoginLen || len(login) > maxLoginLen:
		return fmt.Errorf("%w: нужно от %d до %d символов, передано %d", ErrInvalidLogin, minLoginLen, maxLoginLen, len(login))
	case !loginPattern.MatchString(login):
		return fmt.Errorf("%w: допустимы буквы латинского алфавита, цифры и символы «_», «.», «-»", ErrInvalidLogin)
	case password == "":
		return fmt.Errorf("%w: пароль пуст", ErrInvalidPassword)
	case len(password) < minPasswordLen:
		return fmt.Errorf("%w: нужно не менее %d байт, передано %d", ErrInvalidPassword, minPasswordLen, len(password))
	case len(password) > maxPasswordLen:
		return fmt.Errorf("%w: нужно не более %d байт, передано %d", ErrInvalidPassword, maxPasswordLen, len(password))
	default:
		return nil
	}
}
