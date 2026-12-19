package database

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/golang-migrate/migrate/v4"
	// Драйвер базы и источник файлов изменений регистрируются самим фактом импорта:
	// migrate открывает их по именам схем («postgres://…», «file://…»).
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/sirupsen/logrus"
)

// migrationsTable — таблица журнала версий, которую ведёт golang-migrate в схеме подключения.
const migrationsTable = "schema_migrations"

// RunMigrations применяет отсутствующие изменения схемы из каталога path к базе dsn.
//
// Вызывается процессом при старте до приёма запросов, поэтому применение обязано быть идемпотентным:
// повторный запуск ничего не меняет и не считает это ошибкой. Откат сервис не выполняет ни при каком
// исходе — обратные файлы предназначены для ручного прогона инструментом.
//
// dsn принимается в URL-форме (postgres://user:password@host:port/db): её разбирает драйвер
// golang-migrate. Ошибка возвращается с причиной и без строки подключения целиком.
func RunMigrations(dsn, path string) error {
	if err := checkMigrationsDir(path); err != nil {
		return err
	}

	// Пустой каталог — легальное состояние (файлы появляются по мере разработки схемы). Прогонять
	// инструмент в нём нельзя: сверяя версию базы с отсутствующими файлами, он требует down-файл для
	// уже применённой версии и возвращал бы ошибку запуска вместо «менять нечего».
	found, err := countVersionFiles(path)
	if err != nil {
		return err
	}

	if found == 0 {
		logrus.WithField("migrations_path", path).Info("файлов изменений схемы нет, применение пропущено")

		return nil
	}

	tool, err := migrate.New(migrationSourceURL(path), dsn)
	if err != nil {
		return fmt.Errorf("подготовка применения миграций из каталога %s: %w", path, err)
	}

	defer func() {
		sourceErr, databaseErr := tool.Close()
		if joinErr := errors.Join(sourceErr, databaseErr); joinErr != nil {
			logrus.WithError(joinErr).WithField("migrations_path", path).Warn("миграционный инструмент не закрыт штатно")
		}
	}()

	before := currentVersion(tool)

	if upErr := tool.Up(); upErr != nil && !errors.Is(upErr, migrate.ErrNoChange) {
		return fmt.Errorf("применение миграций из каталога %s: %w", path, upErr)
	}

	applied := currentVersion(tool) - before
	if applied == 0 {
		logrus.WithField("migrations_path", path).Info("новых изменений схемы нет")

		return nil
	}

	logrus.WithFields(logrus.Fields{
		"migrations_path": path,
		"applied":         applied,
	}).Info("изменения схемы применены")

	return nil
}

// errNotDirectory — путь указан под каталог миграций, но по нему не каталог.
var errNotDirectory = errors.New("это не каталог")

// migrationSourceURL собирает адрес каталога файлов изменений схемы для миграционного инструмента.
//
// Разделители переводятся в «/»: инструмент разбирает адрес как URL, а обратный слеш абсолютного
// пути Windows («E:\proj\migrations») читает в нём как начало номера порта и отвергает адрес ещё
// до обращения к базе. На Unix-платформах перевод ничего не меняет.
func migrationSourceURL(path string) string {
	return "file://" + filepath.ToSlash(path)
}

// checkMigrationsDir различает отсутствующий каталог (ошибка запуска: применять нечего, и это похоже
// на неверный путь) и существующий пустой (легальное состояние: каталог заполняется по мере
// разработки схемы сервиса).
func checkMigrationsDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("каталог миграций %s недоступен: %w", path, err)
	}

	if !info.IsDir() {
		return fmt.Errorf("каталог миграций %s: %w", path, errNotDirectory)
	}

	return nil
}

// countVersionFiles считает прямые изменения в каталоге — файлы вида «<версия>_<имя>.up.sql».
func countVersionFiles(path string) (int, error) {
	matches, err := filepath.Glob(filepath.Join(path, "*.up.sql"))
	if err != nil {
		return 0, fmt.Errorf("поиск файлов миграций в каталоге %s: %w", path, err)
	}

	return len(matches), nil
}

// currentVersion возвращает применённую версию схемы. Пустая база ещё не имеет журнала версий —
// это не ошибка, а нулевая версия.
func currentVersion(m *migrate.Migrate) uint {
	version, _, err := m.Version()
	if err != nil {
		if !errors.Is(err, migrate.ErrNilVersion) {
			logrus.WithError(err).Warn("не удалось прочитать текущую версию схемы")
		}

		return 0
	}

	return version
}
