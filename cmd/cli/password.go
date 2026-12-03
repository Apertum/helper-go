package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// secretReader читает секрет, который нельзя ни отобразить, ни передать аргументом (decisions.md §2.3).
type secretReader interface {
	readSecret(prompt string) (string, error)
}

// terminalSecrets читает пароль с терминала без эха.
type terminalSecrets struct {
	in  *os.File
	out io.Writer
}

func newTerminalSecrets(out io.Writer) *terminalSecrets {
	return &terminalSecrets{in: os.Stdin, out: out}
}

var errPasswordNeedsTerminal = errors.New("пароль нужно ввести с терминала: ввод не является терминалом")

// readSecret печатает приглашение в поток диагностики и читает пароль без отображения символов.
// Значение не логируется и не возвращается в составе ошибок; длина не проверяется — правило длины живёт
// на сервисе.
func (t *terminalSecrets) readSecret(prompt string) (string, error) {
	if !term.IsTerminal(int(t.in.Fd())) {
		return "", errPasswordNeedsTerminal
	}

	if _, err := fmt.Fprint(t.out, prompt); err != nil {
		return "", fmt.Errorf("не удалось показать приглашение ввести пароль: %w", err)
	}

	value, err := term.ReadPassword(int(t.in.Fd()))
	fmt.Fprintln(t.out)

	if err != nil {
		return "", fmt.Errorf("ввод пароля прерван: %w", err)
	}

	return strings.TrimRight(string(value), "\r\n"), nil
}
