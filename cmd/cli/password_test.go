package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Чтение пароля с терминала проверяется здесь: подделать терминал тестом нельзя, поэтому проверяется
// ветка отказа — утилита обязана сказать о причине прямо и не показать приглашение, раз ответ негде принять.

func TestTerminalSecretsRefuseInputWithoutTerminal(t *testing.T) {
	t.Parallel()

	notATerminal, err := os.OpenFile(filepath.Join(t.TempDir(), "stdin"), os.O_RDWR|os.O_CREATE, 0o600)
	require.NoError(t, err)

	defer notATerminal.Close() //nolint:errcheck // файл теста закрывается для проверки вывода.

	var prompts bytes.Buffer

	value, err := (&terminalSecrets{in: notATerminal, out: &prompts}).readSecret("Пароль учётной записи tester: ")

	assert.Empty(t, value)
	require.ErrorIs(t, err, errPasswordNeedsTerminal)
	assert.Empty(t, prompts.String(), "приглашение печатается только когда его видно")
}

// Проверка на терминал идёт по стандартному входу процесса — так же, как её видит пользователь.
func TestTerminalSecretsAreBoundToStandardInput(t *testing.T) {
	t.Parallel()

	secrets := newTerminalSecrets(&bytes.Buffer{})

	require.NotNil(t, secrets.in)
	assert.Equal(t, os.Stdin, secrets.in)
}
