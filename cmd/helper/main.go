// Команда helper — сервис «Умный помощник для конспектирования встреч».
//
// Порядок запуска фиксирован: конфигурация → журналирование → база данных → изменения схемы →
// HTTP-сервер. Любое неудачное действие прерывает запуск с кодом 1, не начиная приём запросов.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"

	"helper-go/internal/auth"
	"helper-go/internal/config"
	"helper-go/internal/database"
	"helper-go/internal/handler"
	"helper-go/internal/pipeline"
	"helper-go/internal/repository"
	"helper-go/internal/service"
)

// Таймауты HTTP-сервера и лимит дозавершения зафиксированы кодом и не настраиваются: соединение
// без лимита — неучтённый ресурс. Предельный размер загружаемого файла будет выбран так, чтобы
// укладываться в writeTimeout.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 60 * time.Second
	idleTimeout       = 2 * time.Minute
	shutdownTimeout   = 15 * time.Second
)

func main() {
	os.Exit(run())
}

// run возвращает код процесса: 0 — штатная остановка, 1 — сбой запуска либо оборванная работа.
// Порядок шагов фиксирован: конфигурация → журналирование → база данных → изменения схемы →
// обработчики → конвейер → приём запросов.
func run() int {
	cfg, ready := startLogging()
	if !ready {
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app, ready := prepareApplication(ctx, cfg)
	if !ready {
		return 1
	}

	return serveUntilStop(ctx, cfg, app)
}

// startLogging читает конфигурацию и настраивает журналирование. Ложь означает, что запуск прерван,
// а причина уже в журнале.
func startLogging() (*config.Config, bool) {
	cfg, err := config.LoadFromEnvironment()
	if err != nil {
		// Журналирование ещё не настроено: пишет logrus дефолтным форматом.
		logrus.WithError(err).Error("загрузка конфигурации")

		return nil, false
	}

	if initErr := config.LogsInit(cfg.LogLevel); initErr != nil {
		logrus.WithError(initErr).Error("инициализация журналирования")

		return nil, false
	}

	logo()
	logrus.WithFields(logrus.Fields{
		"address":        cfg.Address,
		"migrationspath": cfg.MigrationsPath,
		"loglevel":       cfg.LogLevel,
	}).Info("сервис запускается")

	return cfg, true
}

// application — ресурсы, собранные до приёма запросов; они же освобождаются фазами остановки.
type application struct {
	db      *sql.DB
	authAPI *handler.Auth
	issuer  *auth.TokenIssuer
	upload  *handler.Meetings
	queries *handler.MeetingQueries
	pool    *pipeline.Pool
}

// prepareApplication поднимает зависимости в фиксированном порядке. При отказе любого шага подключение
// к базе закрывается здесь же: запуск прерван, а висящий пул соединений отдать некому. Ложь означает,
// что причина уже в журнале.
func prepareApplication(ctx context.Context, cfg *config.Config) (*application, bool) {
	db, err := database.Open(ctx, cfg.DatabaseDSN)
	if err != nil {
		logrus.WithError(err).
			WithField("database", database.RedactDSN(cfg.DatabaseDSN)).
			Error("подключение к базе данных")

		return nil, false
	}

	if migrateErr := database.RunMigrations(cfg.DatabaseDSN, cfg.MigrationsPath); migrateErr != nil {
		entry := logrus.WithError(migrateErr).WithField("migrations_path", cfg.MigrationsPath)

		if closeErr := db.Close(); closeErr != nil {
			entry = entry.WithError(closeErr)
		}

		entry.Error("применение изменений схемы не удалось, запуск прерван")

		return nil, false
	}

	// Обработчики собираются до создания сервера: маршрут не должен принять запрос, за которым не
	// стоит готовая зависимость.
	issuer, err := auth.NewTokenIssuer(cfg.JWTSigningKey)
	if err != nil {
		closeDatabase(db)
		logrus.WithError(err).Error("издатель токенов")

		return nil, false
	}

	users := repository.NewUsers(db)
	authAPI := handler.NewAuth(service.NewAuth(users, issuer))

	meetings := repository.NewMeetings(db)
	uploadAPI := handler.NewMeetings(meetings)

	speechClient, llmClient, err := newClients(cfg)
	if err != nil {
		closeDatabase(db)
		logrus.WithError(err).Error("сборка внешних клиентов")

		return nil, false
	}

	tasks := repository.NewTasks(db)

	// Ответы на вопросы идут тем же клиентом текстовой модели, что и обработка: общий интерфейс даёт
	// общий путь до реализации, общий таймаут и общий формат отказа (design D6).
	queriesAPI := handler.NewMeetingQueries(service.NewMeetingQueries(meetings, meetings, tasks, llmClient))

	pool, err := newPipelineWith(cfg, tasks, meetings, speechClient, llmClient)
	if err != nil {
		closeDatabase(db)
		logrus.WithError(err).Error("сборка конвейера обработки")

		return nil, false
	}

	// Осиротевшие задачи разбираются до старта воркеров: задача, оставленная предыдущим процессом в
	// рабочем статусе, не должна висеть в нём, пока новый притворяется работоспособным (design D8).
	if sweepErr := pool.SweepOrphans(); sweepErr != nil {
		closeDatabase(db)
		logrus.WithError(sweepErr).Error("разбор осиротевших задач обработки")

		return nil, false
	}

	return &application{
		db:      db,
		authAPI: authAPI,
		issuer:  issuer,
		upload:  uploadAPI,
		queries: queriesAPI,
		pool:    pool,
	}, true
}

// serveUntilStop принимает запросы и разбирает задачи до сигнала либо сбоя сервера, затем применяет
// фазы остановки и возвращает код процесса.
//
// Фоновая работа живёт в отдельном контексте: сигнал должен останавливать её после того, как сервер
// дозавершит запросы, а не одновременно с сигналом.
func serveUntilStop(ctx context.Context, cfg *config.Config, app *application) int {
	lifecycle, releaseLifecycle := context.WithCancel(context.Background())

	srv := newServer(lifecycle, cfg.Address, setupRoutes(app.db, app.authAPI, app.issuer, app.upload, app.queries))
	phases := stopPhases(srv, app.upload, app.pool, releaseLifecycle, app.db)
	served := make(chan error, 1)

	go func() {
		logrus.WithField("address", cfg.Address).Info("начат приём запросов")

		served <- srv.ListenAndServe()
	}()

	pooled := make(chan error, 1)

	go func() {
		logrus.WithFields(logrus.Fields{
			"speech_provider": cfg.SpeechProvider,
			"llm_provider":    cfg.LLMProvider,
		}).Info("конвейер обработки встреч запущен")

		pooled <- app.pool.Run(lifecycle)
	}()

	select {
	case servedErr := <-served:
		if !errors.Is(servedErr, http.ErrServerClosed) {
			logrus.WithError(servedErr).Error("сервер не смог слушать адрес")

			// Освобождаются те же фазы: воркеры уже запущены и могли успеть забрать задачу, поэтому
			// бросать её в рабочем статусе нельзя.
			stopPlan{steps: phases}.apply(shutdownTimeout)
			<-pooled

			return 1
		}
	case <-ctx.Done():
		logrus.Info("получен сигнал завершения")
	}

	code := stopPlan{steps: phases}.apply(shutdownTimeout)

	if servedErr := <-served; servedErr != nil && !errors.Is(servedErr, http.ErrServerClosed) {
		logrus.WithError(servedErr).Error("сервер завершился непредвиденно")

		return 1
	}

	if pooledErr := <-pooled; pooledErr != nil {
		logrus.WithError(pooledErr).Error("конвейер обработки завершился ошибкой")

		return 1
	}

	return code
}

// stopPhases — порядок фаз остановки. Приём загрузок закрывается первым, чтобы начатые multipart-загрузки
// дособрались, а новые не занимали слоты, который больше никогда не освободятся. Дальше сервер
// дозавершает запросы, конвейер перестаёт выбирать задачи и дожидается начатых разборов, а незавершённые
// переводятся в отказ собственным контекстом — бюджет плана остановки к этому моменту уже расходуется
// (design D8). Закрытие пула соединений идёт последним: до него обязаны закончиться все обращения к базе.
func stopPhases(srv *http.Server, uploadAPI *handler.Meetings, pool *pipeline.Pool,
	releaseLifecycle context.CancelFunc, db *sql.DB,
) []stopStep {
	return []stopStep{
		{name: "закрытие приёма загрузок", run: func(context.Context) error {
			uploadAPI.StopAccepting()

			return nil
		}},
		{name: "завершение HTTP-сервера", run: srv.Shutdown},
		{name: "остановка конвейера", run: pool.Stop},
		{name: "разбор незавершённых задач", run: func(context.Context) error { return pool.Sweep() }},
		{name: "завершение фоновой работы", run: func(context.Context) error {
			releaseLifecycle()

			return nil
		}},
		{name: "закрытие пула соединений", run: func(context.Context) error { return db.Close() }},
	}
}

// closeDatabase закрывает пул соединений: на шагах, где запуск уже прерван, сообщить о неудаче больше
// некуда, поэтому остаётся только журнал.
func closeDatabase(db *sql.DB) {
	if err := db.Close(); err != nil {
		logrus.WithError(err).Error("закрытие пула соединений")
	}
}

// newServer создаёт HTTP-сервер с общими таймаутами. Базовый контекст соединений привязывается к
// контексту жизненного цикла: он отменяется после дозавершения запросов, поэтому активный запрос не
// получает отмену в момент сигнала.
func newServer(lifecycle context.Context, address string, routes http.Handler) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           routes,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return lifecycle },
	}
}

// stopStep — именованная фаза остановки.
type stopStep struct {
	run  func(context.Context) error
	name string
}

// stopPlan применяет фазы по порядку и не прекращает на первой ошибке: неудачная фаза не должна
// мешать освободить остальные ресурсы.
type stopPlan struct {
	steps []stopStep
}

// apply выполняет фазы в пределах общего лимита и возвращает код процесса.
func (p stopPlan) apply(limit time.Duration) int {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	var errs []error

	for _, step := range p.steps {
		if err := step.run(ctx); err != nil {
			logrus.WithError(err).WithField("phase", step.name).Error("фаза остановки завершилась ошибкой")
			errs = append(errs, fmt.Errorf("%s: %w", step.name, err))
		}
	}

	if len(errs) > 0 {
		logrus.WithField("failed_phases", len(errs)).Error("остановка завершена с ошибками")

		return 1
	}

	logrus.Info("остановка завершена")

	return 0
}

func logo() {
	logrus.Info("██╗  ██╗███████╗██╗     ██████╗ ███████╗██████╗        ██████╗  ██████╗ ")
	logrus.Info("██║  ██║██╔════╝██║     ██╔══██╗██╔════╝██╔══██╗      ██╔════╝ ██╔═══██╗")
	logrus.Info("███████║█████╗  ██║     ██████╔╝█████╗  ██████╔╝█████╗██║  ███╗██║   ██║")
	logrus.Info("██╔══██║██╔══╝  ██║     ██╔═══╝ ██╔══╝  ██╔══██╗╚════╝██║   ██║██║   ██║")
	logrus.Info("██║  ██║███████╗███████╗██║     ███████╗██║  ██║      ╚██████╔╝╚██████╔╝")
	logrus.Info("╚═╝  ╚═╝╚══════╝╚══════╝╚═╝     ╚══════╝╚═╝  ╚═╝       ╚═════╝  ╚═════╝  ")
}
