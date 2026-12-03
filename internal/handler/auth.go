package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/sirupsen/logrus"

	"helper-go/internal/middleware"
	"helper-go/internal/models"
	"helper-go/internal/service"
)

// maxAuthBodyBytes — предел тела запроса авторизации: значения здесь короткие, а неучтённое тело
// означает бесплатный способ выжать память процесса.
const maxAuthBodyBytes = 16 << 10

// refreshFailureText — один текст отказа обновления: по нему нельзя узнать, токена не было, подпись
// не совпала или срок истёк (design D8).
const refreshFailureText = "нужен действующий обновляющий токен"

// AuthService — то, что обработчику нужно от сервиса авторизации.
type AuthService interface {
	Register(ctx context.Context, login, password string) (service.Session, error)
	Login(ctx context.Context, login, password string) (service.Session, error)
	Refresh(ctx context.Context, refreshToken string) (service.Session, error)
	Account(ctx context.Context, id string) (models.User, error)
	Logout() error
}

// Тела запросов. Поля описаны явно: принимать map[string]any означало бы отдавать клиенту ответ
// раньше, чем разобрались его собственные утверждения.
type (
	// RegisterRequest — учётная запись, которую создаёт регистрация.
	RegisterRequest struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}

	// LoginRequest — состав входа: те же поля, что у регистрации.
	LoginRequest struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}

	// RefreshRequest — обновляющий токен принимается в теле: маршрут публичный, поэтому заголовок
	// Authorization для него означал бы «нужен токен, чтобы получить токен».
	RefreshRequest struct {
		RefreshToken string `json:"refresh_token"`
	}
)

// Тела ответов.
type (
	// AuthResponse — результат регистрации, входа и обновления пары токенов.
	AuthResponse struct {
		ID               string `json:"id"`
		Login            string `json:"login"`
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		AccessExpiresIn  int64  `json:"expires_in"`
		RefreshExpiresIn int64  `json:"refresh_expires_in"`
	}

	// MeResponse — учётная запись из проверенного токена.
	MeResponse struct {
		ID    string `json:"id"`
		Login string `json:"login"`
	}
)

// Auth — HTTP-обработчики маршрутов авторизации.
type Auth struct {
	svc AuthService
}

// NewAuth собирает обработчики над сервисом.
func NewAuth(svc AuthService) *Auth {
	return &Auth{svc: svc}
}

// Register создаёт учётную запись: 201 с парой токенов, 400 на неверную форму, 409 на занятый логин.
func (a *Auth) Register(w http.ResponseWriter, r *http.Request) {
	var req RegisterRequest

	if !decodeAuthBody(w, r, &req) {
		return
	}

	if req.Login == "" || req.Password == "" {
		middleware.WriteFailure(w, http.StatusBadRequest, middleware.ValidationErrorCode, "нужны непустые логин и пароль")

		return
	}

	session, err := a.svc.Register(r.Context(), req.Login, req.Password)
	switch {
	case err == nil:
		respondAuth(w, http.StatusCreated, session)
	case errors.Is(err, service.ErrInvalidLogin), errors.Is(err, service.ErrInvalidPassword):
		rejectValidation(w, err)
	case errors.Is(err, service.ErrLoginTaken):
		middleware.WriteFailure(w, http.StatusConflict, middleware.ConflictCode, "логин уже занят")
	default:
		internalFailure(w, r, "регистрация", err)
	}
}

// Login выдаёт пару токенов. Неверные данные и неизвестная учётная запись отвечают одинаково;
// непустые поля проверяются до обращения к сервису, чтобы пустой запрос не уходил в выборку.
func (a *Auth) Login(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest

	if !decodeAuthBody(w, r, &req) {
		return
	}

	if req.Login == "" || req.Password == "" {
		middleware.WriteFailure(w, http.StatusBadRequest, middleware.ValidationErrorCode, "нужны непустые логин и пароль")

		return
	}

	session, err := a.svc.Login(r.Context(), req.Login, req.Password)
	switch {
	case err == nil:
		respondAuth(w, http.StatusOK, session)
	case errors.Is(err, service.ErrInvalidCredentials):
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode, "неверный логин или пароль")
	case errors.Is(err, service.ErrInvalidLogin), errors.Is(err, service.ErrInvalidPassword):
		rejectValidation(w, err)
	default:
		internalFailure(w, r, "вход", err)
	}
}

// Refresh меняет пару токенов по обновляющему токену из тела.
func (a *Auth) Refresh(w http.ResponseWriter, r *http.Request) {
	var req RefreshRequest

	if !decodeAuthBody(w, r, &req) {
		return
	}

	if req.RefreshToken == "" {
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode, refreshFailureText)

		return
	}

	session, err := a.svc.Refresh(r.Context(), req.RefreshToken)
	switch {
	case err == nil:
		respondAuth(w, http.StatusOK, session)
	case errors.Is(err, service.ErrInvalidToken):
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode, refreshFailureText)
	default:
		internalFailure(w, r, "обновление токена", err)
	}
}

// Logout отвечает 204 без тела. Серверных действий у выхода нет: выданный токен остаётся
// действительным до конца своего короткого срока (design D11).
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	if _, found := middleware.Identity(r.Context()); !found {
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode, middleware.AuthenticationFailureText)

		return
	}

	if err := a.svc.Logout(); err != nil {
		internalFailure(w, r, "завершение сеанса", err)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// Me отдаёт учётную запись из проверенного токена. Идентификатор не читается ни из тела, ни из строки
// запроса: телом этого ответа распоряжается только подпись токена.
func (a *Auth) Me(w http.ResponseWriter, r *http.Request) {
	principal, found := middleware.Identity(r.Context())
	if !found {
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode, middleware.AuthenticationFailureText)

		return
	}

	user, err := a.svc.Account(r.Context(), principal.ID)
	switch {
	case err == nil:
		if writeErr := middleware.WriteJSON(w, http.StatusOK, MeResponse{ID: user.ID, Login: user.Login}); writeErr != nil {
			logrus.WithError(writeErr).Error("не удалось отправить ответ об учётной записи")
		}
	case errors.Is(err, service.ErrInvalidCredentials):
		// Токен действителен, но учётной записи уже нет: требование спеки — 401 тем же конвертом.
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode, middleware.AuthenticationFailureText)
	default:
		internalFailure(w, r, "чтение учётной записи", err)
	}
}

// respondAuth отдаёт пару токенов с указанным статусом успеха. Ошибку сериализации скрыть нельзя, но
// за её пределы обработчик выходит текстом журнала: тело ответа уже начато.
func respondAuth(w http.ResponseWriter, status int, session service.Session) {
	body := AuthResponse{
		ID:               session.User.ID,
		Login:            session.User.Login,
		AccessToken:      session.Tokens.AccessToken,
		RefreshToken:     session.Tokens.RefreshToken,
		AccessExpiresIn:  session.Tokens.AccessExpiresIn,
		RefreshExpiresIn: session.Tokens.RefreshExpiresIn,
	}

	if err := middleware.WriteJSON(w, status, body); err != nil {
		logrus.WithError(err).Error("не удалось отправить ответ с токенами")
	}
}

// decodeAuthBody разбирает тело запроса; при неудаче отвечает 400 и возвращает false, чтобы
// обработчик не продолжал работу с нулевыми значениями. Пароль из тела дальше не печатается.
func decodeAuthBody(w http.ResponseWriter, r *http.Request, target any) bool {
	//nolint:errorreturn // Обработчик уже ответил 400 и вернул признак; текст разбора тела клиенту не отдаём.
	if err := json.NewDecoder(io.LimitReader(r.Body, maxAuthBodyBytes)).Decode(target); err != nil {
		middleware.WriteFailure(w, http.StatusBadRequest, middleware.ValidationErrorCode, "тело запроса должно быть корректным JSON")

		return false
	}

	return true
}

// rejectValidation отдаёт причину отказа по форме как есть: тексты правил не содержат значений
// пароля и логина.
func rejectValidation(w http.ResponseWriter, cause error) {
	middleware.WriteFailure(w, http.StatusBadRequest, middleware.ValidationErrorCode, cause.Error())
}

// internalFailure прячет причину от клиента и оставляет её в журнале.
func internalFailure(w http.ResponseWriter, r *http.Request, operation string, cause error) {
	logrus.WithError(cause).WithField("operation", operation).WithField("path", r.URL.Path).
		Error("операция завершилась ошибкой")

	middleware.WriteFailure(w, http.StatusInternalServerError, middleware.ServerErrorCode, "не удалось выполнить операцию")
}
