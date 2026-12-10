package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Хранение сеанса: файл в каталоге конфигурации пользователя, доступный только владельцу. Пароль туда
// не пишется никогда, адрес сервиса — тоже: он остаётся настройкой запуска (cli-session спека).
const (
	sessionDirName  = "helper-go"
	sessionFileName = "session.json"
	sessionDirPerm  = 0o700
	sessionFilePerm = 0o600

	// envConfigDir задаёт каталог сеанса. Собственная переменная нужна потому, что os.UserConfigDir
	// на Windows читает %AppData% и не знает про XDG_CONFIG_HOME: только так способ задать каталог
	// работает одинаково во всех ОС — им же изолируют свой сеанс тесты.
	envConfigDir = "HELPER_CONFIG_DIR"

	// tokenSkew — запас на расхождение часов клиента и сервиса: тот же порядок, что clockSkew на сервисе
	// (internal/auth/tokens.go:30), чтобы не отправить заведомо просроченный токен.
	tokenSkew = 30 * time.Second
)

var (
	errNoSession         = errors.New("сохранённого сеанса нет")
	errSessionUnreadable = errors.New("файл сеанса не читается")
)

// session — то, что утилита помнит между запусками. Порядок полей задан раскладкой (fieldalignment):
// time.Time стоит сразу за первым полем-указателем, иначе сборщик мусора сканирует лишние слова.
type session struct {
	Login           string    `json:"login"`
	AccessExpiresAt time.Time `json:"access_expires_at"`
	AccessToken     string    `json:"access_token"`
	RefreshToken    string    `json:"refresh_token"`
}

// accessExpired отвечает, пора ли обновлять пару до первого запроса.
func (s session) accessExpired(now time.Time) bool {
	return !s.AccessExpiresAt.IsZero() && now.Add(tokenSkew).After(s.AccessExpiresAt)
}

// sessionStore читает, пишет и удаляет файл сеанса. Каталог задаётся переменной окружения каталога
// сеанса либо каталогом конфигурации пользователя — тем же способом его изолируют тесты.
type sessionStore struct{}

// configRoot возвращает корень каталога конфигурации: переменная задаёт его явно в любой ОС, иначе
// берётся каталог конфигурации пользователя по правилам системы. Относительный путь отвергается: иначе
// сеанс зависел бы от текущего каталога запуска, а найти его нужно из любого.
func configRoot() (string, error) {
	if value := strings.TrimSpace(os.Getenv(envConfigDir)); value != "" {
		if !filepath.IsAbs(value) {
			return "", fmt.Errorf("каталог сеанса из %s обязан быть абсолютным путём, получено %q", envConfigDir, value)
		}

		return value, nil
	}

	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("не удалось определить каталог конфигурации пользователя: %w", err)
	}

	return base, nil
}

// dir — каталог сеанса. Операции хранилища держатся методами одного типа: у вызова есть явный
// владелец sessionFiles, а каталог для пустого типа выбирает только переменная окружения.
func (sessionStore) dir() (string, error) { //nolint:methodtofunc // хранилище намеренно единое.
	base, err := configRoot()
	if err != nil {
		return "", err
	}

	return filepath.Join(base, sessionDirName), nil
}

func (s sessionStore) path() (string, error) {
	dir, err := s.dir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, sessionFileName), nil
}

// read возвращает сохранённый сеанс. Отсутствующий файл и мусор в нём различаются: первый — штатное
// состояние до входа, второй — испорченное, о котором нужно сказать прямо.
func (s sessionStore) read() (session, error) {
	path, err := s.path()
	if err != nil {
		return session{}, err
	}

	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return session{}, errNoSession
	case err != nil:
		return session{}, fmt.Errorf("не удалось прочитать сеанс из %s: %w", path, err)
	}

	var stored session
	if err = json.Unmarshal(data, &stored); err != nil {
		return session{}, fmt.Errorf("%w: %s: %w", errSessionUnreadable, path, err)
	}

	if stored.RefreshToken == "" {
		return session{}, fmt.Errorf("%w: %s", errSessionUnreadable, path)
	}

	return stored, nil
}

// ensureWritable проверяет, что сеанс вообще куда положить: вызывается до регистрации и входа, чтобы не
// создать учётную запись, ключи от которой некуда сохранить.
func (s sessionStore) ensureWritable() error {
	dir, err := s.dir()
	if err != nil {
		return err
	}

	if err = os.MkdirAll(dir, sessionDirPerm); err != nil {
		return fmt.Errorf("каталог сеанса %s недоступен: %w", dir, err)
	}

	probe, err := os.CreateTemp(dir, ".probe-*.json")
	if err != nil {
		return fmt.Errorf("в каталог сеанса %s нельзя записать файл: %w", dir, err)
	}

	name := probe.Name()

	_ = probe.Close()   //nolint:errdiscarded // Пробный файл пустой: выгружать при закрытии нечего.
	_ = os.Remove(name) //nolint:errdiscarded // Уборка пробника, её отказ не делает каталог недоступным.

	return nil
}

// save пишет сеанс целиком: временный файл с правами владельца и замена переименованием, чтобы
// параллельный читающий не увидел смесь старой и новой пары токенов.
func (s sessionStore) save(value session) error {
	dir, err := s.dir()
	if err != nil {
		return err
	}

	if err = os.MkdirAll(dir, sessionDirPerm); err != nil {
		return fmt.Errorf("каталог сеанса %s недоступен: %w", dir, err)
	}

	data, err := json.MarshalIndent(value, "", "  ") //nolint:gosec // G117: сеанс и есть пара токенов.
	if err != nil {
		return fmt.Errorf("не удалось подготовить сеанс: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+sessionFileName+"-*.tmp")
	if err != nil {
		return fmt.Errorf("в каталог сеанса %s нельзя записать файл: %w", dir, err)
	}

	path, err := s.path()
	if err != nil {
		_ = tmp.Close()           //nolint:errdiscarded // Временный файл ещё пуст: выгружать при закрытии нечего.
		_ = os.Remove(tmp.Name()) //nolint:errdiscarded // Уборка пустого временного файла, исход решает ошибка пути.

		return err
	}

	if writeErr := writeAndClose(tmp, data); writeErr != nil {
		_ = os.Remove(tmp.Name()) //nolint:errdiscarded // Уборка неудавшейся записи: важнее отказ записи сеанса.

		return fmt.Errorf("не удалось записать сеанс в %s: %w", path, writeErr)
	}

	if renameErr := os.Rename(tmp.Name(), path); renameErr != nil {
		_ = os.Remove(tmp.Name()) //nolint:errdiscarded // Уборка не переименованного файла, важнее отказ замены сеанса.

		return fmt.Errorf("не удалось сохранить сеанс в %s: %w", path, renameErr)
	}

	return nil
}

func writeAndClose(file *os.File, data []byte) error {
	if err := file.Chmod(sessionFilePerm); err != nil {
		_ = file.Close() //nolint:errdiscarded // Отказ Chmod уже возвращён, ошибка закрытия его только затенит.

		return fmt.Errorf("права %s не заданы: %w", file.Name(), err)
	}

	if _, err := file.Write(data); err != nil {
		_ = file.Close() //nolint:errdiscarded // Отказ записи уже возвращён, ошибка закрытия его только затенит.

		return fmt.Errorf("содержимое %s не записано: %w", file.Name(), err)
	}

	if closeErr := file.Close(); closeErr != nil {
		return fmt.Errorf("%s не закрыт после записи: %w", file.Name(), closeErr)
	}

	return nil
}

// remove удаляет сеанс; отсутствующего файла это не ошибка.
func (s sessionStore) remove() error {
	path, err := s.path()
	if err != nil {
		return err
	}

	if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("не удалось удалить сеанс %s: %w", path, removeErr)
	}

	return nil
}
