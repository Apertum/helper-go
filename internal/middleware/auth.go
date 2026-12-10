package middleware

import (
	"context"
	"net/http"
	"strings"

	"github.com/sirupsen/logrus"

	"helper-go/internal/auth"
)

// Токен принимается единственным способом: заголовок `Authorization: Bearer <токен>`. Cookie не
// читаются и не выставляются — браузерного клиента у сервиса нет (интерфейс — CLI), а второй канал
// приёма токена добавил бы поверхность CSRF без выгоды (design D7).
const (
	authorizationHeader = "Authorization"
	bearerScheme        = "Bearer"
)

// AuthenticationFailureText — единственный текст отказа: по ответу нельзя узнать, отсутствовал
// токен, подпись не совпала или срок истёк. Причина остаётся в журнале. Текст открыт, чтобы
// обработчик, отвечающий отказом по уже проверенной идентичности, повторил ровно его.
const AuthenticationFailureText = "требуется действующий токен доступа"

// TokenVerifier — узкий интерфейс потребителя: проверить токен доступа. Реализация — auth.TokenIssuer;
// о способе подписи этот пакет ничего не знает.
type TokenVerifier interface {
	VerifyAccessToken(raw string) (auth.Principal, error)
}

// principalKey — приватный тип-ключ контекста: строковый ключ перехватывается другим пакетом.
type principalKey struct{}

// Auth отклоняет запрос без действующего токена доступа, а удачный дополняет контекст идентичностью.
// Middleware ставится на защищённую ветку маршрутов, поэтому проверка выполняется раньше поиска
// обработчика: неизвестный путь под префиксом отвечает 401, а не 404.
func Auth(tokens TokenVerifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, ok := bearerToken(r)
			if !ok {
				rejectRequest(w, r, auth.ErrMissingToken)

				return
			}

			principal, err := tokens.VerifyAccessToken(raw)
			if err != nil {
				rejectRequest(w, r, err)

				return
			}

			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, principal)))
		})
	}
}

// Identity возвращает идентичность, которую положил middleware: обе величины — идентификатор и логин
// — отдаются одним вызовом. Без middleware результат false, отличимый от пустого значения.
func Identity(ctx context.Context) (auth.Principal, bool) {
	principal, ok := ctx.Value(principalKey{}).(auth.Principal)

	return principal, ok
}

// rejectRequest пишет причину в журнал и отвечает единый отказ. Причина в журнал попадает потому,
// что оператору нужен различимый сбой; тексты ошибок токена и ключа не содержат (проверяется
// тестами пакета internal/auth).
func rejectRequest(w http.ResponseWriter, r *http.Request, cause error) {
	logrus.WithError(cause).WithField("path", r.URL.Path).Warn("запрос отклонён: токен не принят")

	if err := WriteError(w, http.StatusUnauthorized, AuthenticationErrorCode, AuthenticationFailureText); err != nil {
		logrus.WithError(err).Error("не удалось отправить ответ об отказе в доступе")
	}
}

// bearerToken извлекает значение токена из заголовка. Схема сверяется без регистра, как требует RFC
// 9110; пустое значение после схемы токеном не считается.
func bearerToken(r *http.Request) (string, bool) {
	scheme, raw, found := strings.Cut(r.Header.Get(authorizationHeader), " ")
	if !found || !strings.EqualFold(scheme, bearerScheme) {
		return "", false
	}

	raw = strings.TrimSpace(raw)

	return raw, raw != ""
}
