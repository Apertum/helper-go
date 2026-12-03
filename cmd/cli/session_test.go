package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Тесты хранилища сеанса: файл должен содержать ровно то, что нужно для следующего запуска, и ничего
// лишнего — ни пароля, ни адреса сервиса.

// isolateSession переводит каталог конфигурации в отдельный каталог теста.
func isolateSession(t *testing.T) string {
	t.Helper()

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)

	return configHome
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestSessionFileKeepsOwnerOnlyPermissions(t *testing.T) {
	isolateSession(t)

	require.NoError(t, sessionFiles.save(validSession()))

	dir, err := sessionFiles.dir()
	require.NoError(t, err)

	path, err := sessionFiles.path()
	require.NoError(t, err)

	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(sessionDirPerm), dirInfo.Mode().Perm(), "каталог сеанса доступен только владельцу")

	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(sessionFilePerm), fileInfo.Mode().Perm(), "файл сеанса доступен только владельцу")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestSessionFileHoldsNoPasswordOrAddress(t *testing.T) {
	isolateSession(t)

	require.NoError(t, sessionFiles.save(validSession()))

	path, err := sessionFiles.path()
	require.NoError(t, err)

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	assert.NotContains(t, string(data), testPassword, "пароль в файл сеанса не пишется")
	assert.NotContains(t, string(data), "127.0.0.1", "адрес сервиса остаётся настройкой запуска")

	var stored map[string]any
	require.NoError(t, json.Unmarshal(data, &stored))
	assert.Equal(t, map[string]any{
		"login":             "tester",
		"access_token":      "access-token-value",
		"refresh_token":     "refresh-token-value",
		"access_expires_at": stored["access_expires_at"],
	}, stored, "в файле только состав сеанса")
}

// Каталог сеанса берётся из каталога конфигурации пользователя — того самого, что задаёт os.UserConfigDir.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestSessionPathFollowsUserConfigDir(t *testing.T) {
	configHome := isolateSession(t)

	path, err := sessionFiles.path()
	require.NoError(t, err)

	assert.Equal(t, filepath.Join(configHome, sessionDirName, sessionFileName), path)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestMissingSessionDiffersFromBrokenOne(t *testing.T) {
	isolateSession(t)

	_, err := sessionFiles.read()
	require.ErrorIs(t, err, errNoSession, "отсутствующий файл — состояние до входа")

	path, err := sessionFiles.path()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), sessionDirPerm))
	require.NoError(t, os.WriteFile(path, []byte("не json"), sessionFilePerm))

	_, err = sessionFiles.read()
	require.ErrorIs(t, err, errSessionUnreadable, "испорченный файл нужно назвать испорченным")
	assert.Contains(t, err.Error(), path)
}

// Пара без обновляющего токена не годится: утилита не сможет продлить доступ и пользователь узнает об
// этом при первой же команде, а не через неделю.
//
//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestSessionWithoutRefreshTokenIsUnreadable(t *testing.T) {
	isolateSession(t)

	broken := validSession()
	broken.RefreshToken = ""

	require.NoError(t, os.MkdirAll(sessionDirOf(t), sessionDirPerm))

	path, err := sessionFiles.path()
	require.NoError(t, err)

	data, err := json.Marshal(broken) //nolint:gosec // G117: файл сеанса хранит токены по смыслу.
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, sessionFilePerm))

	_, err = sessionFiles.read()
	assert.ErrorIs(t, err, errSessionUnreadable)
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestSaveReplacesSessionEntirely(t *testing.T) {
	isolateSession(t)

	first := validSession()
	first.AccessToken = "старый-доступ"

	require.NoError(t, sessionFiles.save(first))

	second := validSession()
	second.AccessToken = "новый-доступ"
	second.RefreshToken = "новый-обновляющий"

	require.NoError(t, sessionFiles.save(second))

	stored, err := sessionFiles.read()
	require.NoError(t, err)
	assert.Equal(t, second.Login, stored.Login)
	assert.Equal(t, "новый-доступ", stored.AccessToken, "побеждает последняя сохранённая пара")
	assert.Equal(t, "новый-обновляющий", stored.RefreshToken)
	assert.True(t, stored.AccessExpiresAt.Equal(second.AccessExpiresAt), "срок токена доступа сохранён")
}

//nolint:paralleltest // тест выставляет переменные окружения: t.Setenv запрещён в параллельном тесте.
func TestRemoveToleratesAbsentSession(t *testing.T) {
	isolateSession(t)

	require.NoError(t, sessionFiles.remove(), "удалять нечего — не ошибка")

	require.NoError(t, sessionFiles.save(validSession()))
	require.NoError(t, sessionFiles.remove())

	_, err := sessionFiles.read()
	assert.ErrorIs(t, err, errNoSession)
}

// Просроченный токен отправлять смысла нет; запас на расхождение часов тот же порядок, что на сервисе.
func TestAccessExpiryIncludesSkew(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

	expiringSoon := session{AccessExpiresAt: now.Add(tokenSkew - time.Second)}
	assert.True(t, expiringSoon.accessExpired(now), "запас на расхождение часов входит в просрочку")

	comfy := session{AccessExpiresAt: now.Add(tokenSkew + time.Minute)}
	assert.False(t, comfy.accessExpired(now))

	unknown := session{}
	assert.False(t, unknown.accessExpired(now), "срок неизвестен — токен пробуем как есть")
}

func sessionDirOf(t *testing.T) string {
	t.Helper()

	configured, err := sessionFiles.dir()
	require.NoError(t, err)

	return configured
}
