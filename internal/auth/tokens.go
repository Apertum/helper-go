// Package auth выпускает и проверяет самодостаточные токены доступа и обновления.
//
// Токен подписывается HMAC-SHA256 ключом процесса, поэтому проверка не обращается к хранилищу.
// Назначение токена входит в утверждения: токен доступа не принимается вместо обновляющего и
// наоборот. Алгоритм фиксирован на стороне сервера — заявленному в заголовке алгоритму не верим.
package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Kind — назначение токена. Значение попадает в утверждения и проверяется при разборе.
type Kind string

// Назначения токена: доступ к ресурсам и обновление пары.
const (
	KindAccess  Kind = "access"
	KindRefresh Kind = "refresh"
)

// Сроки жизни и допуск расхождения часов зафиксированы кодом: это параметры стойкости, а не режим
// работы процесса. accessTTL держится коротким осознанно — досрочного отзыва выданного токена нет,
// и именно он ограничивает полезное время украденного токена.
const (
	accessTTL  = 15 * time.Minute
	refreshTTL = 72 * time.Hour
	clockSkew  = 30 * time.Second
)

// issuerName значение утверждения iss: отличает токены этого сервиса от токенов другого сервиса,
// подписанных тем же ключом.
const issuerName = "helper-go"

// minKeyLen — нижняя граница длины ключа HMAC-SHA256 в байтах; совпадает с проверкой настройки
// JWT_SIGNING_KEY в internal/config.
const minKeyLen = 32

// Ошибки разбора различаются внутри процесса: отказ наружу у них общий (401), но журнал должен
// говорить, токена не было вовсе или он не прошёл проверку.
var (
	// ErrShortKey — ключ подписи короче minKeyLen: подпись на таком перебирается.
	ErrShortKey     = errors.New("ключ подписи токенов слишком короткий")
	ErrMissingToken = errors.New("токен не передан")
	ErrInvalidToken = errors.New("токен недействителен")
)

// Claims — утверждения токена. Subject хранит идентификатор учётной записи, Login — его представление
// для журнала и ответа; оба поля заверены подписью, поэтому запрашивать их у клиента не нужно.
type Claims struct {
	jwt.RegisteredClaims

	Login string `json:"login"`
	Kind  Kind   `json:"kind"`
}

// TokenPair — выпущенная пара токенов. Сроки отдаются секундами, чтобы слой ответа не зависел от
// единиц измерения этого пакета.
type TokenPair struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	AccessExpiresIn  int64  `json:"expires_in"`
	RefreshExpiresIn int64  `json:"refresh_expires_in"`
}

// TokenIssuer подписывает и разбирает токены одним ключом. Значение неизменяемо после создания,
// поэтому параллельные вызовы и тесты с разными ключами не влияют друг на друга.
type TokenIssuer struct {
	parser *jwt.Parser
	key    []byte
}

// NewTokenIssuer создаёт издателя ключа key. Короткий ключ отвергается: подпись на нём подбирается,
// а молча принять такую настройку означало бы выпустить подделываемые токены.
func NewTokenIssuer(key string) (*TokenIssuer, error) {
	if len(key) < minKeyLen {
		return nil, fmt.Errorf("%w: нужно не менее %d байт, получено %d", ErrShortKey, minKeyLen, len(key))
	}

	return &TokenIssuer{
		key: []byte(key),
		parser: jwt.NewParser(
			jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
			jwt.WithIssuer(issuerName),
			jwt.WithExpirationRequired(),
			jwt.WithLeeway(clockSkew),
		),
	}, nil
}

// Issue выпускает пару токенов для учётной записи id с логином login: короткий доступный и долгий
// обновляющий. Пары выдаются целиком — маршрут входа не различает виды токенов по вызовам.
func (i *TokenIssuer) Issue(id, login string) (TokenPair, error) {
	now := time.Now()

	access, err := i.sign(Claims{Login: login, Kind: KindAccess}, id, now, accessTTL)
	if err != nil {
		return TokenPair{}, fmt.Errorf("выпуск токена доступа: %w", err)
	}

	refresh, err := i.sign(Claims{Login: login, Kind: KindRefresh}, id, now, refreshTTL)
	if err != nil {
		return TokenPair{}, fmt.Errorf("выпуск обновляющего токена: %w", err)
	}

	return TokenPair{
		AccessToken:      access,
		RefreshToken:     refresh,
		AccessExpiresIn:  int64(accessTTL / time.Second),
		RefreshExpiresIn: int64(refreshTTL / time.Second),
	}, nil
}

// Verify разбирает токен и требует его назначения want. Возвращаются утверждения целиком:
// вызывающему коду нужны и идентификатор, и логин. Тексты ошибок не содержат ни ключа, ни токена.
func (i *TokenIssuer) Verify(raw string, want Kind) (*Claims, error) {
	if raw == "" {
		return nil, ErrMissingToken
	}

	claims := &Claims{}

	token, err := i.parser.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return i.key, nil })
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}

	if !token.Valid {
		return nil, fmt.Errorf("%w: токен отклонён разборщиком", ErrInvalidToken)
	}

	if claims.Kind != want {
		return nil, fmt.Errorf("%w: ожидался токен вида %q, передан вид %q", ErrInvalidToken, want, claims.Kind)
	}

	return claims, nil
}

// Principal — идентичность из проверенного токена: то, что слои выше читают о вызывающей стороне.
// Отдельный тип нужен, чтобы middleware и обработчики работали со значением, а не со всеми
// утверждениями токена.
type Principal struct {
	ID    string `json:"id"`
	Login string `json:"login"`
}

// VerifyAccessToken проверяет токен доступа и возвращает субъекта запроса. Отдельный метод нужен
// затем, чтобы слой транспорта не оперировал видами токенов: обновление проверяется Verify с явным
// назначением.
func (i *TokenIssuer) VerifyAccessToken(raw string) (Principal, error) {
	claims, err := i.Verify(raw, KindAccess)
	if err != nil {
		return Principal{}, err
	}

	return Principal{ID: claims.Subject, Login: claims.Login}, nil
}

// sign подписывает утверждения с указанным моментом выпуска и сроком: момент передаётся явно, чтобы
// тесты могли построить просроченный токен и токен на расхождении часов, не дожидаясь реального
// истечения срока.
func (i *TokenIssuer) sign(claims Claims, id string, now time.Time, ttl time.Duration) (string, error) {
	claims.Subject = id
	claims.Issuer = issuerName
	claims.IssuedAt = jwt.NewNumericDate(now)
	claims.ExpiresAt = jwt.NewNumericDate(now.Add(ttl))

	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &claims).SignedString(i.key)
	if err != nil {
		return "", fmt.Errorf("подпись токена вида %q: %w", claims.Kind, err)
	}

	return signed, nil
}
