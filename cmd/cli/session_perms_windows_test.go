//go:build windows

package main

import "testing"

// assertSessionOwnerOnlyPerms помечает проверку прав пропуском: 0700 и 0600 — POSIX-биты, которых в
// Windows нет, ОС отдаёт права файлов по учётной записи, а не по маске создателя. Защита сеанса на этой
// ОС строится на правах профиля — см. README.md.
func assertSessionOwnerOnlyPerms(t *testing.T, dir, path string) {
	t.Helper()

	t.Skipf("POSIX-биты прав в Windows отсутствуют: проверять доступность %s и %s владельцу нечем", dir, path)
}
