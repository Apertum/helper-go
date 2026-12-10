//go:build !windows

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertSessionOwnerOnlyPerms проверяет, что каталог и файл сеанса доступны только владельцу: сеанс
// держит пару токенов, а чтение посторонним равнозначно краже доступа.
func assertSessionOwnerOnlyPerms(t *testing.T, dir, path string) {
	t.Helper()

	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)

	assert.Equal(t, os.FileMode(sessionDirPerm), dirInfo.Mode().Perm(), "в каталоге сеанса лежат токены")

	fileInfo, err := os.Stat(path)
	require.NoError(t, err)

	assert.Equal(t, os.FileMode(sessionFilePerm), fileInfo.Mode().Perm(), "файл сеанса содержит пару токенов")
}
