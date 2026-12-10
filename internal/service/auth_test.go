package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"helper-go/internal/auth"
	"helper-go/internal/models"
	"helper-go/internal/repository"
)

const (
	testKey      = "unit-test-signing-key-1234567890"
	dummyPlain   = "helper-not-a-real-account"
	testLogin    = "ivan.petrov"
	testPassword = "correct horse battery staple"
)

// storageStub — хранилище учётных записей в памяти со счётчиками вызовов: по ним видно, обращался
// ли сервис к базе и делает ли это обновлении токена.
type storageStub struct {
	byLogin map[string]models.User
	byID    map[string]models.User

	createErr error
	readErr   error

	nextID     int
	createCall int
	loginCall  int
	idCall     int
}

func newStorageStub() *storageStub {
	return &storageStub{byLogin: map[string]models.User{}, byID: map[string]models.User{}}
}

func (s *storageStub) Create(_ context.Context, login, hash string) (string, error) {
	s.createCall++

	if s.createErr != nil {
		return "", s.createErr
	}

	if _, busy := s.byLogin[login]; busy {
		return "", fmt.Errorf("запись существует: %w", repository.ErrLoginTaken)
	}

	s.nextID++

	id := fmt.Sprintf("id-%d", s.nextID)
	user := models.User{ID: id, Login: login, PasswordHash: hash, CreatedAt: time.Unix(0, 0).UTC()}

	s.byLogin[login] = user
	s.byID[id] = user

	return id, nil
}

func (s *storageStub) ByLogin(_ context.Context, login string) (models.User, error) {
	s.loginCall++

	if s.readErr != nil {
		return models.User{}, s.readErr
	}

	user, found := s.byLogin[login]
	if !found {
		return models.User{}, fmt.Errorf("логин %q: %w", login, repository.ErrUserNotFound)
	}

	return user, nil
}

func (s *storageStub) ByID(_ context.Context, id string) (models.User, error) {
	s.idCall++

	if s.readErr != nil {
		return models.User{}, s.readErr
	}

	user, found := s.byID[id]
	if !found {
		return models.User{}, fmt.Errorf("идентификатор %q: %w", id, repository.ErrUserNotFound)
	}

	return user, nil
}

func (s *storageStub) calls() int { return s.createCall + s.loginCall + s.idCall }

// tokenStub — настоящий издатель с подменяемыми отказами: иначе ветки ошибок сервиса недостижимы.
type tokenStub struct {
	inner     *auth.TokenIssuer
	issueErr  error
	verifyErr error
}

func newTokenStub(t *testing.T) *tokenStub {
	t.Helper()

	issuer, err := auth.NewTokenIssuer(testKey)
	require.NoError(t, err)

	return &tokenStub{inner: issuer}
}

func (s *tokenStub) Issue(id, login string) (auth.TokenPair, error) {
	if s.issueErr != nil {
		return auth.TokenPair{}, s.issueErr
	}

	return s.inner.Issue(id, login)
}

func (s *tokenStub) Verify(raw string, want auth.Kind) (*auth.Claims, error) {
	if s.verifyErr != nil {
		return nil, s.verifyErr
	}

	return s.inner.Verify(raw, want)
}

func newService(t *testing.T) (*Auth, *storageStub, *tokenStub) {
	t.Helper()

	storage, tokens := newStorageStub(), newTokenStub(t)

	return NewAuth(storage, tokens), storage, tokens
}

// TestDummyHashIsValid проверяет пригодность фиктивного хеша: он обязан проверяться успехом для
// известного значения и иметь стоимость настоящих хешей, иначе замена константы незаметно вернёт
// различимое по времени поведение.
func TestDummyHashIsValid(t *testing.T) {
	t.Parallel()

	require.NoError(t, bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte(dummyPlain)))

	cost, err := bcrypt.Cost([]byte(dummyHash))
	require.NoError(t, err)
	assert.Equal(t, bcryptCost, cost)
}

func TestAuthRegisterSuccess(t *testing.T) {
	t.Parallel()

	svc, storage, _ := newService(t)

	session, err := svc.Register(context.Background(), testLogin, testPassword)

	require.NoError(t, err)
	assert.Equal(t, "id-1", session.User.ID)
	assert.Equal(t, testLogin, session.User.Login)
	assert.Empty(t, session.User.PasswordHash, "хеш пароля не возвращается из сервиса")
	assert.NotEmpty(t, session.Tokens.AccessToken)
	assert.NotEmpty(t, session.Tokens.RefreshToken)
	assert.EqualValues(t, 900, session.Tokens.AccessExpiresIn)
	assert.EqualValues(t, 259200, session.Tokens.RefreshExpiresIn)

	stored := storage.byLogin[testLogin]
	require.NotEmpty(t, stored.PasswordHash)
	assert.NotEqual(t, testPassword, stored.PasswordHash, "в хранилище уходит хеш, а не пароль")
	assert.NotContains(t, stored.PasswordHash, testPassword, "хеш не должен содержать пароль")
	require.NoError(t, bcrypt.CompareHashAndPassword([]byte(stored.PasswordHash), []byte(testPassword)))

	claims, err := svc.tokens.Verify(session.Tokens.AccessToken, auth.KindAccess)
	require.NoError(t, err)
	assert.Equal(t, session.User.ID, claims.Subject)
	assert.Equal(t, testLogin, claims.Login)
}

// TestAuthRegisterRejectsMalformedValues проверяет правила логина и пароля и то, что отказ по форме
// происходит до обращения к хранилищу.
func TestAuthRegisterRejectsMalformedValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		login    string
		password string
		wantErr  error
	}{
		{name: "логин пуст", login: "", password: testPassword, wantErr: ErrInvalidLogin},
		{name: "логин короче границы", login: "ab", password: testPassword, wantErr: ErrInvalidLogin},
		{name: "логин длиннее границы", login: strings.Repeat("a", maxLoginLen+1), password: testPassword, wantErr: ErrInvalidLogin},
		{name: "логин с пробелом", login: "ivan petrov", password: testPassword, wantErr: ErrInvalidLogin},
		{name: "логин с кириллицей", login: "иван", password: testPassword, wantErr: ErrInvalidLogin},
		{name: "логин с недопустимым символом", login: "ivan@petrov", password: testPassword, wantErr: ErrInvalidLogin},
		{name: "логин с переводом строки", login: "ivan\npetrov", password: testPassword, wantErr: ErrInvalidLogin},
		{name: "логин ровно границы допустим", login: strings.Repeat("a", maxLoginLen), password: testPassword},
		{name: "логин ровно нижней границы допустим", login: "ab_", password: testPassword},
		{name: "пароль пуст", login: testLogin, password: "", wantErr: ErrInvalidPassword},
		{name: "пароль короче границы", login: testLogin, password: strings.Repeat("a", minPasswordLen-1), wantErr: ErrInvalidPassword},
		{name: "пароль ровно границы допустим", login: testLogin, password: strings.Repeat("a", minPasswordLen)},
		{name: "пароль длиннее предела bcrypt", login: testLogin, password: strings.Repeat("a", maxPasswordLen+1), wantErr: ErrInvalidPassword},
		{name: "пароль ровно предела допустим", login: testLogin, password: strings.Repeat("a", maxPasswordLen)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc, storage, _ := newService(t)

			_, err := svc.Register(context.Background(), tc.login, tc.password)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Zero(t, storage.calls(), "отказ по форме не должен касаться хранилища")

				return
			}

			require.NoError(t, err)
		})
	}
}

func TestAuthRegisterLoginTaken(t *testing.T) {
	t.Parallel()

	svc, storage, _ := newService(t)
	storage.createErr = fmt.Errorf("вставка %q: %w", testLogin, repository.ErrLoginTaken)

	_, err := svc.Register(context.Background(), testLogin, testPassword)

	require.ErrorIs(t, err, ErrLoginTaken, "на этом отличии слой ответа строит ответ 409")
	assert.NotContains(t, err.Error(), testLogin, "сообщение об ошибке не содержит логина")
}

// TestAuthRegisterKeepsStorageCause проверяет, что сбой хранилища различим как внутренняя ошибка и
// сохраняет причину, а не теряется в тексте.
func TestAuthRegisterKeepsStorageCause(t *testing.T) {
	t.Parallel()

	svc, storage, _ := newService(t)

	cause := errors.New("потеряно соединение с базой")
	storage.createErr = cause

	_, err := svc.Register(context.Background(), testLogin, testPassword)

	require.ErrorIs(t, err, ErrInternal)
	require.ErrorIs(t, err, cause, "причина обязана сохраняться сквозь враппинг")
	assert.NotContains(t, err.Error(), testPassword, "пароль не попадает в текст ошибки")
}

func TestAuthRegisterTokenIssueFailure(t *testing.T) {
	t.Parallel()

	svc, _, tokens := newService(t)
	tokens.issueErr = errors.New("издатель недоступен")

	_, err := svc.Register(context.Background(), testLogin, testPassword)

	require.ErrorIs(t, err, ErrInternal)
	assert.ErrorContains(t, err, "выпуск токенов")
}

func TestAuthLoginSuccess(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, _, _ := newService(t)

	registered, err := svc.Register(ctx, testLogin, testPassword)
	require.NoError(t, err)

	session, err := svc.Login(ctx, testLogin, testPassword)

	require.NoError(t, err)
	assert.Equal(t, registered.User.ID, session.User.ID)
	assert.Equal(t, testLogin, session.User.Login)
	assert.NotEmpty(t, session.Tokens.RefreshToken)

	claims, err := svc.tokens.Verify(session.Tokens.RefreshToken, auth.KindRefresh)
	require.NoError(t, err)
	assert.Equal(t, registered.User.ID, claims.Subject)
}

// TestAuthLoginIndistinguishable проверяет неразличимость «нет пользователя» и «неверный пароль»:
// одно и то же значение ошибки и сопоставимая стоимость проверки.
func TestAuthLoginIndistinguishable(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, storage, _ := newService(t)

	_, err := svc.Register(ctx, testLogin, testPassword)
	require.NoError(t, err)

	wrongStart := time.Now()

	_, unknownErr := svc.Login(ctx, "net-takogo", "неверный пароль целиком")
	unknownElapsed := time.Since(wrongStart)

	_, wrongErr := svc.Login(ctx, testLogin, "неверный пароль целиком")
	wrongElapsed := time.Since(wrongStart)

	require.ErrorIs(t, unknownErr, ErrInvalidCredentials)
	require.ErrorIs(t, wrongErr, ErrInvalidCredentials)
	assert.Equal(t, unknownErr, wrongErr, "ответы обязаны быть неразличимы")

	assert.Equal(t, 2, storage.loginCall, "оба случая читают учётную запись один раз")
	assert.Greater(t, unknownElapsed, 5*time.Millisecond,
		"при неизвестном логине обязана выполняться проверка фиктивного хеша")
	assert.Greater(t, wrongElapsed, 5*time.Millisecond)
}

func TestAuthLoginReadFailureKeepsCause(t *testing.T) {
	t.Parallel()

	svc, storage, _ := newService(t)
	storage.readErr = errors.New("сбой чтения")

	_, err := svc.Login(context.Background(), testLogin, testPassword)

	require.ErrorIs(t, err, ErrInternal)
	assert.NotErrorIs(t, err, ErrInvalidCredentials, "сбой чтения нельзя выдавать за неверные данные")
}

// TestAuthLoginPasswordLongerThanBcryptCeiling проверяет, что длинный пароль отбраковывается формой,
// а не хранится и не сверяется усечённым: bcrypt обрезает ввод молча.
func TestAuthLoginPasswordLongerThanBcryptCeiling(t *testing.T) {
	t.Parallel()

	svc, storage, _ := newService(t)

	_, err := svc.Login(context.Background(), testLogin, strings.Repeat("a", maxPasswordLen+1))

	require.ErrorIs(t, err, ErrInvalidPassword)
	assert.Zero(t, storage.calls())
}

// TestAuthLoginChecksHashFromStorage проверяет вход по записи, созданной вне сервиса: способ
// попадания хеша в хранилище на проверку не влияет.
func TestAuthLoginChecksHashFromStorage(t *testing.T) {
	t.Parallel()

	svc, storage, _ := newService(t)

	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcryptCost)
	require.NoError(t, err)

	user := models.User{ID: "id-77", Login: testLogin, PasswordHash: string(hash)}
	storage.byLogin[testLogin] = user
	storage.byID[user.ID] = user

	session, err := svc.Login(context.Background(), testLogin, testPassword)

	require.NoError(t, err)
	assert.Equal(t, user.ID, session.User.ID)
}

func TestAuthRefreshSuccess(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, storage, _ := newService(t)

	registered, err := svc.Register(ctx, testLogin, testPassword)
	require.NoError(t, err)

	callsBefore := storage.calls()

	session, err := svc.Refresh(ctx, registered.Tokens.RefreshToken)

	require.NoError(t, err)
	assert.Equal(t, registered.User.ID, session.User.ID)
	assert.Equal(t, testLogin, session.User.Login)
	assert.Equal(t, registered.Tokens.AccessExpiresIn, session.Tokens.AccessExpiresIn,
		"новая пара выдаётся с полными сроками")
	assert.NotEmpty(t, session.Tokens.AccessToken)
	assert.Equal(t, callsBefore, storage.calls(), "обновление не читает хранилище")

	claims, err := svc.tokens.Verify(session.Tokens.AccessToken, auth.KindAccess)
	require.NoError(t, err)
	assert.Equal(t, registered.User.ID, claims.Subject)
}

func TestAuthRefreshRejects(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, storage, _ := newService(t)

	registered, err := svc.Register(ctx, testLogin, testPassword)
	require.NoError(t, err)

	callsBefore := storage.calls()

	tests := []struct {
		name      string
		token     string
		wantCause error
	}{
		{name: "токен доступа вместо обновляющего", token: registered.Tokens.AccessToken, wantCause: auth.ErrInvalidToken},
		{name: "произвольная строка", token: "not-a-token", wantCause: auth.ErrInvalidToken},
		{name: "пустой токен", token: "", wantCause: auth.ErrMissingToken},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			session, refreshErr := svc.Refresh(ctx, tc.token)

			require.ErrorIs(t, refreshErr, ErrInvalidToken)
			require.ErrorIs(t, refreshErr, tc.wantCause, "причина разбора обязана сохраняться")
			assert.Equal(t, Session{}, session)
			assert.Equal(t, callsBefore, storage.calls(), "обновление не обращается к хранилищу")
		})
	}
}

func TestAuthAccount(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, storage, _ := newService(t)

	registered, err := svc.Register(ctx, testLogin, testPassword)
	require.NoError(t, err)

	user, err := svc.Account(ctx, registered.User.ID)

	require.NoError(t, err)
	assert.Equal(t, testLogin, user.Login)

	_, err = svc.Account(ctx, "id-net-takogo")
	require.ErrorIs(t, err, ErrInvalidCredentials, "действующий токен без учётной записи отвечает как недействительный")

	storage.readErr = errors.New("сбой чтения")

	_, err = svc.Account(ctx, registered.User.ID)
	require.ErrorIs(t, err, ErrInternal)
}

// TestAuthLogoutHasNoServerAction фиксирует принятое ограничение: выход ничего не отзывает и ни к
// каким множествам отзывов не обращается.
func TestAuthLogoutHasNoServerAction(t *testing.T) {
	t.Parallel()

	svc, storage, _ := newService(t)

	_, err := svc.Register(context.Background(), testLogin, testPassword)
	require.NoError(t, err)

	callsBefore := storage.calls()

	require.NoError(t, svc.Logout())
	assert.Equal(t, callsBefore, storage.calls(), "выход не должен обращаться к хранилищу")
}
