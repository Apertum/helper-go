package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Настройки утилиты: адрес сервиса и логин. Порядок тот же, что на сервисе: переменная окружения >
// явно переданный флаг > значение по умолчанию (decisions.md §2.2).
const (
	defaultAPIAddress = "http://127.0.0.1:8080"
	envAPIAddress     = "HELPER_API_ADDRESS"
	envLogin          = "HELPER_LOGIN"

	flagAPIAddress = "-a"
	flagLogin      = "-l"

	// refreshFailureHint — часть текста, которым сервис отказывает в обновлении пары токенов
	// (internal/handler/auth.go:21): по ней подсказка о входе даётся там, где она уместна.
	refreshFailureHint = "обновляющий токен"
)

// Флаги и переменные настроек объявлены один раз: по ним разбираются значения и их печатает справка —
// как корневая, так и команд.
var (
	addressSetting = setting{
		flagName:    flagAPIAddress,
		envName:     envAPIAddress,
		description: "адрес сервиса",
		def:         defaultAPIAddress,
	}
	loginSetting = setting{flagName: flagLogin, envName: envLogin, description: "логин учётной записи"}
)

// setting — описание одной настройки: как её задать и что будет, если не задать.
type setting struct {
	flagName    string
	envName     string
	description string
	def         string
}

// settings — выбранные значения настроек запуска. Логин может остаться пустым: его требуют вход и
// регистрация, остальным командам он не нужен — логин берётся из сохранённого сеанса.
type settings struct {
	apiAddress string
	login      string
}

// resolveSettings выбирает значения и проверяет адрес сервиса до любых обращений к сети и до чтения
// сеанса: разобрать собственные настройки утилита обязана умея и при недоступном сервисе.
func resolveSettings(apiFlag string, apiSet bool, loginFlag string, loginSet bool) (settings, error) {
	address, addressSource := addressSetting.pick(os.Getenv(addressSetting.envName), apiSet, apiFlag)

	normalized, err := normalizeAddress(address)
	if err != nil {
		return settings{}, fmt.Errorf("настройка %s (%s) разобрана ошибочно, значение %q задано %s: %w",
			addressSetting.envName, addressSetting.flagName, address, addressSource, err)
	}

	login, _ := loginSetting.pick(os.Getenv(loginSetting.envName), loginSet, loginFlag)

	return settings{apiAddress: normalized, login: login}, nil
}

// pick возвращает значение по приоритету вместе с именем источника: переменная окружения, затем явно
// переданный флаг, затем значение по умолчанию. Пустая переменная окружения источником не считается, флаг
// без явной передачи — тем более: значение, равное значению по умолчанию, от непереданного не отличается.
func (s setting) pick(envValue string, flagSet bool, flagValue string) (value, source string) {
	switch {
	case envValue != "":
		return envValue, "переменной окружения " + s.envName
	case flagSet:
		return flagValue, "флагом " + s.flagName
	default:
		return s.def, "значением по умолчанию"
	}
}

// flagHelp — подпись флага в разборе аргументов и в справке: что настройка задаёт и где её ещё задать.
func (s setting) flagHelp() string {
	return s.description + " (переменная " + s.envName + ")"
}

// usage описывает настройку строкой справки.
func (s setting) usage() string {
	description := s.description + " (переменная " + s.envName + ")"

	if s.def != "" {
		description = fmt.Sprintf("%s, по умолчанию %s", description, s.def)
	}

	return usageLine(s.flagName+" <значение>", description)
}

// usageLine выравнивает строку справки: колонка подписей флагов одна для всех строк, иначе справка
// разъезжается между корневой и командной.
func usageLine(signature, description string) string {
	return fmt.Sprintf("  %-16s%s", signature, description)
}

// normalizeAddress принимает только абсолютный http(s)-адрес: без схемы запрос к ней не соберёшь, а
// «localhost:8080» парсится как схема «localhost», что выглядит живым адресом до самого сбоя соединения.
func normalizeAddress(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil:
		return "", fmt.Errorf("нужен адрес вида http://хост:порт: %w", err)
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		return "", errors.New("нужна схема http или https")
	case parsed.Host == "":
		return "", errors.New("нужен хост и порт, например http://127.0.0.1:8080")
	default:
		return strings.TrimSuffix(parsed.String(), "/"), nil
	}
}
