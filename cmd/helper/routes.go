package main

import (
	"database/sql"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/sirupsen/logrus"

	"helper-go/internal/handler"
	"helper-go/internal/middleware"
)

// apiPrefix — единственное место, где версия API появляется в коде путей; она же граница, внутри
// которой спека требует проверять подлинность раньше поиска маршрута.
const apiPrefix = "/api/v1"

// publicAuthRoutes — пути, доступные без токена: без них вход был бы невозможен. Сличается пара
// «метод + путь», поэтому одноимённый путь, запрошенный другим методом, публичным не считается.
var publicAuthRoutes = map[string]bool{
	routeKey(http.MethodPost, apiPrefix+"/auth/register"): true,
	routeKey(http.MethodPost, apiPrefix+"/auth/login"):    true,
	routeKey(http.MethodPost, apiPrefix+"/auth/refresh"):  true,
}

// routeKey — ключ множества публичных маршрутов: метод и путь вместе, чтобы не перепутать методы.
func routeKey(method, path string) string { return method + " " + path }

// routeDeps — обработчики и сборка маршрутов, передаваемые в newRouter одним аргументом: их число
// выросло с появлением приёма встреч, а позиция в списке аргументов не должна значить.
type routeDeps struct {
	health http.HandlerFunc
	auth   *handler.Auth
	tokens middleware.TokenVerifier
	// meetings — приём файлов встреч; объявляет POST /api/v1/meetings внутри префикса.
	meetings *handler.Meetings
	// queries — выборки и действия над сохранёнными встречами; объявляет остальные семь маршрутов.
	queries *handler.MeetingQueries
}

// setupRoutes собирает маршруты сервиса поверх подключения к базе и готовых обработчиков.
func setupRoutes(db *sql.DB, authAPI *handler.Auth, tokens middleware.TokenVerifier,
	meetings *handler.Meetings, queries *handler.MeetingQueries,
) http.Handler {
	return newRouter(routeDeps{
		health:   handler.Health(db),
		auth:     authAPI,
		tokens:   tokens,
		meetings: meetings,
		queries:  queries,
	})
}

// newRouter — маршрутизация без зависимости от способа проверки готовности и от настоящих обработчиков:
// и то, и другое передаётся, чтобы тесты задавали любой исход.
func newRouter(deps routeDeps) http.Handler {
	router := chi.NewRouter()
	router.Use(middleware.Recover)
	router.Use(authorize(deps.tokens))

	// Проверка готовности живёт вне префикса и не требует токена: балансировщику неизвестно об
	// учётных записях.
	router.Get("/healthz", deps.health)

	router.Route(apiPrefix, func(api chi.Router) {
		api.Post("/auth/register", deps.auth.Register)
		api.Post("/auth/login", deps.auth.Login)
		api.Post("/auth/refresh", deps.auth.Refresh)
		api.Post("/auth/logout", deps.auth.Logout)
		api.Get("/me", deps.auth.Me)

		if deps.meetings != nil {
			api.Post("/meetings", deps.meetings.Upload)
		}

		if deps.queries != nil {
			// Выборки и действия над сохранённой встречей (§7 intent.md). Статический путь поиска
			// объявлен рядом с параметрическим: chi сопоставляет статический первым, а тест
			// маршрутизации это фиксирует.
			api.Get("/meetings", deps.queries.List)
			api.Get("/meetings/search", deps.queries.Search)
			api.Get("/meetings/{meetingID}/status", deps.queries.Status)
			api.Get("/meetings/{meetingID}/transcript", deps.queries.Transcript)
			api.Post("/meetings/{meetingID}/retry", deps.queries.Retry)
			api.Post("/meetings/{meetingID}/question", deps.queries.Question)
			api.Delete("/meetings/{meetingID}", deps.queries.Delete)
		}
	})

	router.NotFound(routeNotFound)

	return router
}

// authorize требует действующий токен доступа от всего под apiPrefix, кроме публичных маршрутов
// авторизации, и не трогает пути вне префикса.
//
// Middleware ставится на корневой роутер, а не на защищённую ветку: chi применяет middleware ветки
// только к найденным маршрутам, поэтому неизвестный путь под префиксом получил бы 404 раньше отказа
// в доступе, а спека требует 401.
func authorize(tokens middleware.TokenVerifier) func(http.Handler) http.Handler {
	requireToken := middleware.Auth(tokens)

	return func(next http.Handler) http.Handler {
		protected := requireToken(next)

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if needsToken(r) {
				protected.ServeHTTP(w, r)

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// needsToken — ответ на вопрос «без токена этого запроса быть не должно».
func needsToken(r *http.Request) bool {
	path := r.URL.Path
	if path != apiPrefix && !strings.HasPrefix(path, apiPrefix+"/") {
		return false
	}

	return !publicAuthRoutes[routeKey(r.Method, path)]
}

// routeNotFound отдаёт 404 в общем конверте: без него chi отвечает пустым текстом.
func routeNotFound(w http.ResponseWriter, _ *http.Request) {
	if err := middleware.WriteError(w, http.StatusNotFound, middleware.NotFoundCode, "маршрут не найден"); err != nil {
		logrus.WithError(err).Error("не удалось отправить ответ о неизвестном маршруте")
	}
}
