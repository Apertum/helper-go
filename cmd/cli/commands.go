package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Имена команд §7.1 intent.md плюс команды учётной записи, которыми утилита получает токен
// (decisions.md §2.3).
const (
	commandStart   = "start"
	commandLogin   = "login"
	commandLogout  = "logout"
	commandLoad    = "load"
	commandList    = "list"
	commandStatus  = "status"
	commandGet     = "get"
	commandFind    = "find"
	commandChat    = "chat"
	commandRetry   = "retry"
	commandDelete  = "delete"
	binaryName     = "helper-cli"
	meetingIDParam = "{id}"

	// meetingIDHint — чем подсказка в описании команды отличается от параметра пути:
	// в справке человек видит назначение места, а не имя переменной маршрута.
	meetingIDHint = "<идентификатор встречи>"
)

// commandDef описывает команду: как её вызвать, что она делает и какому маршруту сервиса соответствует.
// Маршрут объявлен здесь же, чтобы соответствие «команда → запрос» было видно в одном месте и справка, и
// запрос шли из одного описания.
type commandDef struct {
	name    string
	argHint string
	summary string
	method  string
	path    string
	minArgs int
}

// heavy отмечает команды, которым нужно бо́льшее ожидание ответа: загрузка содержимого и вопрос, где
// сервис ждёт ответа текстовой модели.
func (d commandDef) heavy() bool { return d.name == commandLoad || d.name == commandChat }

// allCommands — полный набор команд утилиты: этот же порядок задаёт справку.
var allCommands = []commandDef{
	{name: commandStart, summary: "зарегистрировать учётную запись и сохранить сеанс",
		method: http.MethodPost, path: "/auth/register"},
	{name: commandLogin, summary: "войти и сохранить пару токенов",
		method: http.MethodPost, path: "/auth/login"},
	{name: commandLogout, summary: "завершить сеанс утилиты",
		method: http.MethodPost, path: "/auth/logout"},
	{name: commandLoad, argHint: "<путь к файлу>", summary: "загрузить файл встречи",
		minArgs: 1, method: http.MethodPost, path: "/meetings"},
	{name: commandList, summary: "список своих встреч",
		method: http.MethodGet, path: "/meetings"},
	{name: commandStatus, argHint: meetingIDHint, summary: "состояние обработки встречи",
		minArgs: 1, method: http.MethodGet, path: "/meetings/" + meetingIDParam + "/status"},
	{name: commandGet, argHint: meetingIDHint, summary: "транскрипция встречи",
		minArgs: 1, method: http.MethodGet, path: "/meetings/" + meetingIDParam + "/transcript"},
	{name: commandFind, argHint: "<ключевое слово>", summary: "поиск по своим встречам",
		minArgs: 1, method: http.MethodGet, path: "/meetings/search"},
	{name: commandChat, argHint: "<идентификатор встречи> <\"текст вопроса\">",
		summary: "вопрос по сохранённым материалам встречи",
		minArgs: 2, method: http.MethodPost, path: "/meetings/" + meetingIDParam + "/question"},
	{name: commandRetry, argHint: meetingIDHint, summary: "повторить обработку после отказа",
		minArgs: 1, method: http.MethodPost, path: "/meetings/" + meetingIDParam + "/retry"},
	{name: commandDelete, argHint: meetingIDHint, summary: "удалить встречу со связанными данными",
		minArgs: 1, method: "DELETE", path: "/meetings/" + meetingIDParam},
}

func findCommand(name string) (commandDef, bool) {
	for _, def := range allCommands {
		if def.name == name {
			return def, true
		}
	}

	return commandDef{}, false
}

// route собирает путь запроса. Идентификатор встречи экранируется: он приходит из аргумента пользователя,
// и без экранирования «a/../../b» в нём превратился бы в другой маршрут.
func (d commandDef) route(meetingID string) string {
	return apiPrefix + strings.ReplaceAll(d.path, meetingIDParam, url.PathEscape(meetingID))
}

// example — тот же маршрут для справки: вместо идентификатора — подсказка, читаемая человеком.
func (d commandDef) example() string {
	return apiPrefix + strings.ReplaceAll(d.path, meetingIDParam, meetingIDHint)
}

// writeRootUsage пишет справку по командам в переданный поток.
func writeRootUsage(w io.Writer) {
	fmt.Fprintf(w, `Использование: %s <команда> [флаги] [аргументы]

Команды:
`, binaryName)

	for _, def := range allCommands {
		fmt.Fprintf(w, "  %-7s %s\n", def.name, def.summary)
	}

	fmt.Fprintf(w, `
Флаги любой команды указываются сразу после её имени:
%s
%s
Пароль флагам и переменным не передаётся: он запрашивается вводом с терминала без отображения символов.

Коды возврата: 0 — выполнено, 1 — не выполнено, 2 — разобрано ошибочно.
Справка команды: %s <команда> -h
`, addressSetting.usage(), loginSetting.usage(), binaryName)
}

// usageOf — справка команды: форма вызова, назначение и запрос, которому команда соответствует.
func usageOf(def commandDef) string {
	var builder strings.Builder

	fmt.Fprintf(&builder, "Использование: %s %s [флаги]", binaryName, def.name)

	if def.argHint != "" {
		fmt.Fprintf(&builder, " %s", def.argHint)
	}

	fmt.Fprintf(&builder, "\nНазначение: %s\n", def.summary)
	fmt.Fprintf(&builder, "Запрос: %s %s\n", def.method, def.example())

	fmt.Fprint(&builder, "Флаги:\n")
	fmt.Fprintln(&builder, addressSetting.usage())
	fmt.Fprintln(&builder, loginSetting.usage())
	fmt.Fprintln(&builder, usageLine("-h", "эта справка"))

	return builder.String()
}

// execute распределяет команду по обработчикам.
func (a *app) execute(def commandDef, args []string) error {
	switch def.name {
	case commandStart:
		return a.start()
	case commandLogin:
		return a.logIn()
	case commandLogout:
		return a.logOut()
	case commandLoad:
		return a.load(args[0])
	case commandList:
		return a.list()
	case commandStatus:
		return a.status(args[0])
	case commandGet:
		return a.transcript(args[0])
	case commandFind:
		return a.find(args[0])
	case commandChat:
		return a.ask(args[0], args[1])
	case commandRetry:
		return a.retry(args[0])
	case commandDelete:
		return a.remove(args[0])
	default:
		return fmt.Errorf("команда %q разобрана, но не поддерживается", def.name)
	}
}
