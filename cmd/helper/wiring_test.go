package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/auth"
	"helper-go/internal/database"
	"helper-go/internal/handler"
	"helper-go/internal/llm"
	"helper-go/internal/repository"
	"helper-go/internal/service"
)

// Сборка зависимостей настоящим способом (хранилище → сервис → обработчик → маршруты) против базы из
// TEST_DATABASE_DSN: регистрация отвечает 201, а follow-up запрос своей учётной записи с выданным
// токеном — 200 тем же идентификатором. Так проверяется, что таблица маршрутов и настоящие обработчики
// сходятся, а не только подставные сервисы тестов.
func TestSetupRoutesWithRealDependencies(t *testing.T) {
	t.Parallel()

	dsn := mustTestDatabaseDSN(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := database.Open(ctx, dsn)
	require.NoError(t, err)

	defer func() { require.NoError(t, db.Close()) }()

	issuer, err := auth.NewTokenIssuer(signingKey)
	require.NoError(t, err)

	users := repository.NewUsers(db)
	authAPI := handler.NewAuth(service.NewAuth(users, issuer))

	meetings := repository.NewMeetings(db)
	queriesAPI := handler.NewMeetingQueries(
		service.NewMeetingQueries(meetings, meetings, repository.NewTasks(db), llm.New()),
	)

	server := httptest.NewServer(setupRoutes(db, authAPI, issuer, handler.NewMeetings(meetings), queriesAPI))
	defer server.Close()

	login := fmt.Sprintf("wired-%d", time.Now().UnixNano())
	password := "wired-test-password"

	t.Cleanup(func() {
		if cleanupErr := deleteTestUser(dsn, login); cleanupErr != nil {
			t.Errorf("учётная запись %s не удалена: %v", login, cleanupErr)
		}
	})

	status, body := callJSON(t, http.MethodPost, server.URL+"/api/v1/auth/register",
		fmt.Sprintf(`{"login":%q,"password":%q}`, login, password), "")
	require.Equal(t, http.StatusCreated, status, "тело: %s", body)

	var registered handler.AuthResponse
	require.NoError(t, json.Unmarshal([]byte(body), &registered), "тело: %s", body)
	assert.Equal(t, login, registered.Login)
	assert.NotEmpty(t, registered.ID)

	status, body = callJSON(t, http.MethodGet, server.URL+"/api/v1/me", "", registered.AccessToken)
	require.Equal(t, http.StatusOK, status, "тело: %s", body)

	var me handler.MeResponse
	require.NoError(t, json.Unmarshal([]byte(body), &me), "тело: %s", body)
	assert.Equal(t, handler.MeResponse{ID: registered.ID, Login: login}, me)

	// Список встреч читается настоящими запросами: у новой учётной записи он пуст, но приходит с
	// признаком усечения — в той же форме, что и непустой.
	status, body = callJSON(t, http.MethodGet, server.URL+"/api/v1/meetings", "", registered.AccessToken)
	require.Equal(t, http.StatusOK, status, "тело: %s", body)
	assert.JSONEq(t, `{"meetings":[],"limit":50}`, body)

	status, body = callJSON(t, http.MethodPost, server.URL+"/api/v1/auth/logout", "", registered.AccessToken)
	assert.Equal(t, http.StatusNoContent, status, "тело: %s", body)

	// Та же учётная запись читается репозиторием: идентификатор из токена действительно её.
	stored, err := users.ByLogin(ctx, login)
	require.NoError(t, err)
	assert.Equal(t, registered.ID, stored.ID)
	assert.NotEmpty(t, stored.PasswordHash, "в хранилище лежит хеш, а не пароль")
}
