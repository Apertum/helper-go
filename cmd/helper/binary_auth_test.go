package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/database"
	"helper-go/internal/handler"
	"helper-go/internal/middleware"
	"helper-go/internal/testdb"
)

// cmdSchemaPrefix — префикс схемы одного прогона теста. Схема у каждого теста своя: таблица задач —
// она же очередь, и воркер соседнего процесса подобрал бы чужую задачу; параллельные прогоны
// `internal/repository` пересоздают свою схему и не должны задевать чужую.
const cmdSchemaPrefix = "helper_cmd_"

// Полный маршрут авторизации собранным процессом: регистрация, вход, обновление, своя учётная
// запись, выход — теми же кодами, что обещает таблица design D9.
func TestBuiltBinaryServesAuthFlow(t *testing.T) {
	t.Parallel()

	dsn := mustTestDatabaseDSN(t)

	var (
		binary    = mustBuildHelper(t)
		address   = freeAddress(t)
		login     = fmt.Sprintf("it-%d", time.Now().UnixNano())
		password  = "binary-test-password-1"
		requests  = authRequests{login: login, password: password}
		migrateTo = migrationsDir(t)
	)

	result := mustRunHelperWithWork(t, binary, address, dsn, migrateTo, func(url string) {
		requests.run(t, url)
	})

	assert.Equal(t, 0, result.code, "штатная остановка даёт код 0: %s", result.log)

	assert.Equal(t, http.StatusCreated, requests.registerStatus, "регистрация: %s", requests.registerBody)
	assert.Equal(t, http.StatusOK, requests.loginStatus, "вход: %s", requests.loginBody)
	assert.Equal(t, http.StatusOK, requests.refreshStatus, "обновление: %s", requests.refreshBody)
	assert.Equal(t, http.StatusOK, requests.meStatus, "своя учётная запись: %s", requests.meBody)
	assert.Equal(t, http.StatusNoContent, requests.logoutStatus, "выход: %s", requests.logoutBody)
	assert.Empty(t, requests.logoutBody, "у ответа 204 тела быть не должно")
	assert.Equal(t, http.StatusUnauthorized, requests.anonymousMeStatus, "без токена — отказ")

	require.NoError(t, deleteTestUser(dsn, login))

	// Журнал процесса не должен содержать ни пароль, ни выданные токены.
	assert.NotContains(t, result.log, password)

	for _, secret := range requests.tokens() {
		assert.NotContains(t, result.log, secret)
	}
}

// authRequests — последовательность вызовов маршрута авторизации и собранные ответы.
type authRequests struct {
	login    string
	password string

	registerBody   string
	registerStatus int
	loginBody      string
	loginStatus    int
	refreshBody    string
	refreshStatus  int
	meBody         string
	meStatus       int
	logoutBody     string
	logoutStatus   int

	anonymousMeStatus int

	pairs [3]handler.AuthResponse
}

// run выполняет вызовы по очереди, сохраняя тела ответов для сообщений об ошибках.
func (r *authRequests) run(t *testing.T, baseURL string) {
	t.Helper()

	body := fmt.Sprintf(`{"login":%q,"password":%q}`, r.login, r.password)

	r.registerStatus, r.registerBody = callJSON(t, http.MethodPost, baseURL+"/api/v1/auth/register", body, "")
	r.pairs[0] = decodeAuthResponse(t, r.registerBody)

	r.loginStatus, r.loginBody = callJSON(t, http.MethodPost, baseURL+"/api/v1/auth/login", body, "")
	r.pairs[1] = decodeAuthResponse(t, r.loginBody)

	refresh := fmt.Sprintf(`{"refresh_token":%q}`, r.pairs[0].RefreshToken)
	r.refreshStatus, r.refreshBody = callJSON(t, http.MethodPost, baseURL+"/api/v1/auth/refresh", refresh, "")
	r.pairs[2] = decodeAuthResponse(t, r.refreshBody)

	r.meStatus, r.meBody = callJSON(t, http.MethodGet, baseURL+"/api/v1/me", "", r.pairs[2].AccessToken)
	r.logoutStatus, r.logoutBody = callJSON(t, http.MethodPost, baseURL+"/api/v1/auth/logout", "", r.pairs[2].AccessToken)

	r.anonymousMeStatus, _ = callJSON(t, http.MethodGet, baseURL+"/api/v1/me", "", "")

	// Идентификатор один во всех ответах маршрута: тело «своей учётной записи» строится по токену.
	require.NotEmpty(t, r.pairs[0].ID)
	assert.Equal(t, r.pairs[0].ID, r.pairs[1].ID)
	assert.Equal(t, r.pairs[0].ID, r.pairs[2].ID)

	var me handler.MeResponse
	require.NoError(t, json.Unmarshal([]byte(r.meBody), &me), "тело: %s", r.meBody)
	assert.Equal(t, handler.MeResponse{ID: r.pairs[0].ID, Login: r.login}, me)

	for i, pair := range r.pairs {
		assert.NotEmpty(t, pair.AccessToken, "пара %d", i)
		assert.NotEmpty(t, pair.RefreshToken, "пара %d", i)
		assert.Positive(t, pair.AccessExpiresIn, "пара %d", i)
		assert.Positive(t, pair.RefreshExpiresIn, "пара %d", i)
	}

	// Комплект после обновления проверяется делом, а не сравнением строк: набор утверждений у него тот
	// же, поэтому при совпадении меток времени с точностью до секунды значение может совпасть побайтово.
	// Что новый комплект действительно принимается — выше отвечает `/me` со статусом 200.
}

// tokens — секреты, которых не должно быть в журнале.
func (r *authRequests) tokens() []string {
	secrets := make([]string, 0, 2*len(r.pairs))

	for _, pair := range r.pairs {
		secrets = append(secrets, pair.AccessToken, pair.RefreshToken)
	}

	return secrets
}

// callJSON отправляет запрос с телом в JSON и возвращает статус вместе с телом ответа.
func callJSON(t *testing.T, method, url, body, accessToken string) (statusCode int, responseBody string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	require.NoError(t, err)

	if body != "" {
		req.Header.Set("Content-Type", middleware.ContentTypeJSON)
	}

	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, string(payload)
}

func decodeAuthResponse(t *testing.T, body string) handler.AuthResponse {
	t.Helper()

	var got handler.AuthResponse
	require.NoError(t, json.Unmarshal([]byte(body), &got), "тело: %s", body)

	return got
}

// migrationsDir — абсолютный путь к каталогу миграций: дочерний процесс работает в другом каталоге,
// и относительный путь настройки до него не доведёт.
func migrationsDir(t *testing.T) string {
	t.Helper()

	dir, err := testdb.MigrationsDir()
	require.NoError(t, err, "каталог миграций не определён")

	return dir
}

// testDatabaseDSN — строка подключения конкретного теста: та же база, что указывает
// TEST_DATABASE_DSN, но в схеме прогона с применёнными изменениями схемы. Общий механизм
// internal/testdb убирает за прогоном собственные объекты; тест пропускается, когда переменная
// не задана.
func mustTestDatabaseDSN(t *testing.T) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	handle, err := testdb.Prepare(ctx, cmdSchemaPrefix)
	if errors.Is(err, testdb.ErrNoDSN) {
		t.Skipf("переменная %s не задана: тест требует PostgreSQL", testdb.EnvDSN)
	}

	require.NoError(t, err, "подготовка тестовой схемы не удалась")

	t.Logf("тестовая схема: %s", handle.Schema())

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()

		if finishErr := handle.Finish(cctx); finishErr != nil {
			t.Errorf("уборка схемы %s не выполнена: %v", handle.Schema(), finishErr)
		}
	})

	require.NoError(t, handle.Migrate(ctx), "изменения схемы не применены")

	return handle.DSN()
}

// deleteTestUser убирает учётную запись, созданную прогоном: повторный запуск не должен столкнуться
// с занятым логином.
func deleteTestUser(dsn, login string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	db, err := database.Open(ctx, dsn)
	if err != nil {
		return err
	}

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return testdb.DeleteUser(ctx, db, login)
}
