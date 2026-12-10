// Пакет main — консольная утилита helper: учётная запись и команды над встречами. Разговор с
// сервисом идёт по тем же маршрутам, что у человека; доступ к базе у утилиты нет.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// Коды возврата утилиты различимы: ошибку разбора чинят правкой команды, невыполненную операцию —
// повтором или входом.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, newTerminalSecrets(os.Stderr)))
}

// run выполняет одну команду и возвращает код её завершения. Потоки и источник секретов передаются
// параметрами: разбор, клиент и вывод проверяются без запуска процесса и без терминала.
func run(args []string, stdout, stderr io.Writer, secrets secretReader) int {
	if len(args) == 0 || wantsHelp(args[0]) {
		writeRootUsage(stdout)

		return exitOK
	}

	def, known := findCommand(args[0])
	if !known {
		reportUnknownCommand(stderr, args[0])

		return exitUsage
	}

	flags, rest, err := parseFlags(def, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usageOf(def))

		return exitOK
	}

	if err != nil {
		fmt.Fprintf(stderr, "флаги команды %q разобраны ошибочно: %v\n%s", def.name, err, usageOf(def))

		return exitUsage
	}

	positional, err := collectArgs(def, rest)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n%s", err, usageOf(def))

		return exitUsage
	}

	selected, err := resolveSettings(flags.apiAddress, flags.apiSet, flags.login, flags.loginSet)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)

		return exitUsage
	}

	executor := &app{stdout: stdout, stderr: stderr, secrets: secrets, settings: selected}

	if runErr := executor.execute(def, positional); runErr != nil {
		reportFailure(stderr, runErr)

		return exitFailure
	}

	return exitOK
}

// app выполняет разобранную команду над выбранными настройками.
type app struct {
	stdout   io.Writer
	stderr   io.Writer
	secrets  secretReader
	settings settings
}

// commandFlags — значения флагов, общих для всех команд. Явность фиксируется самим фактом вызова
// колбэка: флаг со значением по умолчанию явным не считается.
type commandFlags struct {
	apiAddress string
	login      string
	apiSet     bool
	loginSet   bool
}

func parseFlags(def commandDef, args []string) (commandFlags, []string, error) {
	var flags commandFlags

	fs := flag.NewFlagSet(def.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Func(addressSetting.flagName[1:], addressSetting.flagHelp(), func(value string) error {
		flags.apiAddress, flags.apiSet = value, true

		return nil
	})
	fs.Func(loginSetting.flagName[1:], loginSetting.flagHelp(), func(value string) error {
		flags.login, flags.loginSet = value, true

		return nil
	})

	err := fs.Parse(args)

	return flags, fs.Args(), err
}

// collectArgs проверяет число позиционных аргументов. Флаги разбираются до них, и обратный порядок
// даёт лишний аргумент с дефисом — об этом говорится прямо.
func collectArgs(def commandDef, rest []string) ([]string, error) {
	switch {
	case len(rest) < def.minArgs:
		return nil, fmt.Errorf("команде %q нужен аргумент %s", def.name, def.argHint)
	case len(rest) > def.minArgs && strings.HasPrefix(rest[def.minArgs], "-"):
		return nil, fmt.Errorf("лишний аргумент %q: флаги нужно указывать до позиционных аргументов", rest[def.minArgs])
	case len(rest) > def.minArgs:
		return nil, fmt.Errorf("у команды %q лишний аргумент: %s", def.name, strings.Join(rest[def.minArgs:], ", "))
	default:
		return rest, nil
	}
}

func wantsHelp(arg string) bool {
	switch arg {
	case "-h", "--help", "help":
		return true
	default:
		return false
	}
}

// reportUnknownCommand объясняет отказ выбрать команду: аргументы с дефиса разбирать ещё нечем — флаги
// принадлежат команде и стоят после её имени, поэтому «-a http://…» первым аргументом означает именно
// перепутанный порядок, а не отсутствующую команду.
func reportUnknownCommand(stderr io.Writer, arg string) {
	switch {
	case strings.HasPrefix(arg, "-"):
		fmt.Fprintf(stderr, "команда должна идти первым аргументом: %q похоже на флаг, "+
			"флаги указываются сразу за именем команды\n\n", arg)
	default:
		fmt.Fprintf(stderr, "неизвестная команда %q\n\n", arg)
	}

	writeRootUsage(stderr)
}

// reportFailure описывает причину отказа: ответ сервиса — его же текстом, сетевой сбой — с адресом
// запроса, отсутствие сеанса — подсказкой войти.
func reportFailure(stderr io.Writer, err error) {
	var refusal *serviceRefusalError

	switch {
	case errors.As(err, &refusal):
		fmt.Fprint(stderr, refusal.description())

		hintLoginOnExpiredToken(stderr, refusal)
	case errors.Is(err, errNoSession):
		fmt.Fprintf(stderr, "действующего токена нет: выполните вход командой %q\n", commandLogin)
	case errors.Is(err, errSessionUnreadable):
		fmt.Fprintf(stderr, "%v\n", err)
	default:
		fmt.Fprintf(stderr, "%v\n", err)
	}
}

// hintLoginOnExpiredToken напоминает о входе там, где отказ касается токена: обновить его нечем либо
// сервис не принял уже обновлённый. Подсказка ничего не меняет в ответе сервиса — он напечатан выше.
func hintLoginOnExpiredToken(stderr io.Writer, refusal *serviceRefusalError) {
	if refusal.status == statusUnauthorized {
		fmt.Fprintf(stderr, "выполните вход командой %q\n", commandLogin)

		return
	}

	if strings.Contains(refusal.Description, refreshFailureHint) {
		fmt.Fprintf(stderr, "обновить сеанс не удалось: выполните вход командой %q\n", commandLogin)
	}
}
