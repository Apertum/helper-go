package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testKey  = "unit-test-signing-key-1234567890"
	otherKey = "other-signing-key-for-tests-012345"

	testID   = "3f2b1c9a-8d4e-4a6b-9c1d-2e5f7a8b9c0d"
	testUser = "ivan.petrov"
)

func newIssuer(t *testing.T, key string) *TokenIssuer {
	t.Helper()

	iss, err := NewTokenIssuer(key)
	require.NoError(t, err)

	return iss
}

// signWithNotBefore подписывает токен, помеченный активным с указанного момента, иначе срок его
// жизни отсчитывается от текущего времени.
func signWithNotBefore(t *testing.T, iss *TokenIssuer, claims Claims, notBefore time.Time) string {
	t.Helper()

	claims.NotBefore = jwt.NewNumericDate(notBefore)

	raw, err := iss.sign(claims, testID, time.Now(), accessTTL)
	require.NoError(t, err)

	return raw
}

func TestNewTokenIssuerKeyLength(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{name: "пустой ключ", key: "", wantErr: true},
		{name: "на байт меньше границы", key: strings.Repeat("k", minKeyLen-1), wantErr: true},
		{name: "ровно граница", key: strings.Repeat("k", minKeyLen)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			iss, err := NewTokenIssuer(tc.key)

			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, iss)

				if tc.key != "" {
					assert.NotContains(t, err.Error(), tc.key, "сообщение не должно содержать значение ключа")
				}

				return
			}

			require.NoError(t, err)
			require.NotNil(t, iss)
		})
	}
}

// TestIssuePairKinds проверяет выпуск обоих видов: токены различаются, каждый проходит проверку по
// своему назначению, а утверждения возвращаются целиком.
func TestIssuePairKinds(t *testing.T) {
	t.Parallel()

	iss := newIssuer(t, testKey)

	pair, err := iss.Issue(testID, testUser)
	require.NoError(t, err)

	assert.NotEmpty(t, pair.AccessToken)
	assert.NotEmpty(t, pair.RefreshToken)
	assert.NotEqual(t, pair.AccessToken, pair.RefreshToken)
	assert.EqualValues(t, accessTTL/time.Second, pair.AccessExpiresIn)
	assert.EqualValues(t, refreshTTL/time.Second, pair.RefreshExpiresIn)

	access, err := iss.Verify(pair.AccessToken, KindAccess)
	require.NoError(t, err)
	assert.Equal(t, testID, access.Subject)
	assert.Equal(t, testUser, access.Login)
	assert.Equal(t, KindAccess, access.Kind)
	assert.Equal(t, issuerName, access.Issuer)
	assert.NotNil(t, access.ExpiresAt)

	refresh, err := iss.Verify(pair.RefreshToken, KindRefresh)
	require.NoError(t, err)
	assert.Equal(t, testID, refresh.Subject)
	assert.Equal(t, testUser, refresh.Login)
	assert.Equal(t, KindRefresh, refresh.Kind)
}

// TestVerifyRejectsKinds проверяет, что назначение токена нельзя подменить использованием:
// доступный токен не принимается вместо обновляющего и наоборот.
func TestVerifyRejectsKinds(t *testing.T) {
	t.Parallel()

	iss := newIssuer(t, testKey)

	pair, err := iss.Issue(testID, testUser)
	require.NoError(t, err)

	_, err = iss.Verify(pair.AccessToken, KindRefresh)
	require.ErrorIs(t, err, ErrInvalidToken)

	_, err = iss.Verify(pair.RefreshToken, KindAccess)
	require.ErrorIs(t, err, ErrInvalidToken)
}

func TestVerifyMissingToken(t *testing.T) {
	t.Parallel()

	iss := newIssuer(t, testKey)

	claims, err := iss.Verify("", KindAccess)

	require.ErrorIs(t, err, ErrMissingToken)
	assert.Nil(t, claims)
}

// TestVerifyAccessToken проверяет способ проверки, которым пользуется транспорт: идентичность
// берётся из утверждений токена доступа, обновляющий токен и пустое значение отклоняются теми же
// ошибками, что и Verify.
func TestVerifyAccessToken(t *testing.T) {
	t.Parallel()

	iss := newIssuer(t, testKey)

	pair, err := iss.Issue(testID, testUser)
	require.NoError(t, err)

	principal, err := iss.VerifyAccessToken(pair.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, Principal{ID: testID, Login: testUser}, principal)

	principal, err = iss.VerifyAccessToken(pair.RefreshToken)
	require.ErrorIs(t, err, ErrInvalidToken)
	assert.Equal(t, Principal{}, principal)

	principal, err = iss.VerifyAccessToken("не токен")
	require.ErrorIs(t, err, ErrInvalidToken)
	assert.Equal(t, Principal{}, principal)
}

// TestVerifyRejectedTokens проверяет отклонение просроченного токена, токена на чужом ключе,
// заявленного алгоритма none, иного алгоритма на том же ключе, токена без назначения и мусора.
func TestVerifyRejectedTokens(t *testing.T) {
	t.Parallel()

	iss := newIssuer(t, testKey)
	foreign := newIssuer(t, otherKey)

	expired, err := iss.sign(Claims{Login: testUser, Kind: KindAccess}, testID, time.Now().Add(-2*accessTTL), accessTTL)
	require.NoError(t, err)

	foreignPair, err := foreign.Issue(testID, testUser)
	require.NoError(t, err)

	tests := []struct {
		name  string
		token string
		kind  Kind
	}{
		{name: "просроченный", token: expired, kind: KindAccess},
		{name: "подписан чужим ключом", token: foreignPair.AccessToken, kind: KindAccess},
		{name: "заявлен алгоритм none", token: noneToken(t), kind: KindAccess},
		{name: "заявлен иной алгоритм", token: hs512Token(t), kind: KindAccess},
		{name: "вместо токена произвольная строка", token: "not-a-token", kind: KindAccess},
		{name: "нет назначения токена", token: kindlessToken(t, iss), kind: KindAccess},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			claims, verifyErr := iss.Verify(tc.token, tc.kind)

			require.ErrorIs(t, verifyErr, ErrInvalidToken)
			assert.Nil(t, claims)
			assert.NotContains(t, verifyErr.Error(), tc.token, "текст ошибки не должен содержать токен")
			assert.NotContains(t, verifyErr.Error(), testKey, "текст ошибки не должен содержать ключ")
		})
	}
}

// TestVerifyClockSkewAccepted проверяет допуск расхождения часов: токен, помеченный активным чуть
// позже текущего момента, принимается, а за пределами допуска — отклоняется.
func TestVerifyClockSkewAccepted(t *testing.T) {
	t.Parallel()

	iss := newIssuer(t, testKey)

	accepted := signWithNotBefore(t, iss, Claims{Login: testUser, Kind: KindAccess}, time.Now().Add(20*time.Second))

	claims, err := iss.Verify(accepted, KindAccess)
	require.NoError(t, err)
	assert.Equal(t, testUser, claims.Login)

	rejected := signWithNotBefore(t, iss, Claims{Login: testUser, Kind: KindAccess}, time.Now().Add(clockSkew+time.Minute))

	_, err = iss.Verify(rejected, KindAccess)
	require.ErrorIs(t, err, ErrInvalidToken)
}

// TestIssuersAreIndependent проверяет отсутствие общего состояния: издатели с разными ключами не
// влияют друг на друга, состояние пакета тестами не мутируется.
func TestIssuersAreIndependent(t *testing.T) {
	t.Parallel()

	first := newIssuer(t, testKey)

	pair, err := first.Issue(testID, testUser)
	require.NoError(t, err)

	second := newIssuer(t, otherKey)

	_, err = second.Verify(pair.AccessToken, KindAccess)
	require.ErrorIs(t, err, ErrInvalidToken)

	again, err := first.Verify(pair.AccessToken, KindAccess)
	require.NoError(t, err)
	assert.Equal(t, testUser, again.Login)
}

// noneToken строит токен с алгоритмом none — ровно ту подмену, которую обязан отклонить разбор с
// фиксированным списком алгоритмов.
func noneToken(t *testing.T) string {
	t.Helper()

	return signedWith(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType)
}

// hs512Token строит корректно подписанный тем же секретом токен другого алгоритма: проверка обязана
// смотреть на алгоритм, а не только на совпадение подписи.
func hs512Token(t *testing.T) string {
	t.Helper()

	return signedWith(t, jwt.SigningMethodHS512, []byte(testKey))
}

func signedWith(t *testing.T, method jwt.SigningMethod, key any) string {
	t.Helper()

	raw, err := jwt.NewWithClaims(method, &Claims{
		Login: testUser,
		Kind:  KindAccess,
		//nolint:modernize // имя встроенного поля отличает claims jwt.io от полей Claims: без него литерал читается как один список.
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   testID,
			Issuer:    issuerName,
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(accessTTL)),
		},
	}).SignedString(key)
	require.NoError(t, err)

	return raw
}

// kindlessToken подписывает токен без назначения: подпись корректна, но проверка вида обязана его
// отклонить.
func kindlessToken(t *testing.T, iss *TokenIssuer) string {
	t.Helper()

	raw, err := iss.sign(Claims{Login: testUser}, testID, time.Now(), accessTTL)
	require.NoError(t, err)

	return raw
}
