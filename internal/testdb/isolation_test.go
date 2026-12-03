package testdb

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modulePath — имя модуля, которым вывод go list помечает пакет: искать нужно именно его.
const modulePath = "helper-go"

// Тестовый механизм остаётся тестовым: собранные процессы не должны тянуть ни пакет, ни его
// переменные окружения — иначе правила прогонов просочатся в продукт.
func TestProductBinariesDoNotDependOnTestdb(t *testing.T) {
	t.Parallel()

	out := goListDeps(t, filepath.Join("..", "..", "cmd", "helper"), filepath.Join("..", "..", "cmd", "cli"))
	assert.NotContains(t, out, modulePath+"/internal/testdb", "бинарники импортируют тестовый пакет")
}

// productPackages — продуктовые наборы, которым запрещена зависимость от тестового механизма.
var productPackages = []string{"database", "repository", "service", "handler", "pipeline", "config"}

func TestProductPackagesDoNotImportTestdb(t *testing.T) {
	t.Parallel()

	for _, pkg := range productPackages {
		out := goListDeps(t, filepath.Join("..", "..", "internal", pkg))
		assert.NotContains(t, out, modulePath+"/internal/testdb", "пакет %s импортирует тестовый механизм", pkg)
	}
}

// Переменные прогона не становятся настройками сервиса: продуктовый код их не читает и не называет.
func TestProductCodeDoesNotReadTestVariables(t *testing.T) {
	t.Parallel()

	for _, dir := range []string{filepath.Join("..", "..", "internal", "config"), filepath.Join("..", "..", "cmd", "helper")} {
		for _, file := range productGoFiles(t, dir) {
			body := readFile(t, file)
			for _, variable := range []string{EnvDSN, EnvSchema} {
				assert.NotContains(t, body, variable, "продуктовый файл %s упоминает переменную прогона %s", file, variable)
			}
		}
	}
}

// wantServiceEnv — набор читаемых сервисом переменных окружения. Имена объявлены константами
// пакета internal/config; новое имя возможно только как осознанное решение владельца, а не как
// побочный эффект тестовой инфраструктуры.
var wantServiceEnv = []string{
	"DATABASE_DSN",
	"JWT_SIGNING_KEY",
	"LLM_PROVIDER",
	"LOG_LEVEL",
	"MIGRATIONS_PATH",
	"RUN_ADDRESS",
	"SPEECH_PROVIDER",
}

func TestServiceEnvironmentNamesUnchanged(t *testing.T) {
	t.Parallel()

	names := envConstantsIn(t, filepath.Join("..", "..", "internal", "config"))
	slices.Sort(names)

	want := slices.Clone(wantServiceEnv)
	slices.Sort(want)

	assert.Equal(t, want, names)
}

// envConstantsIn собирает значения строковых констант с именами вида Env… из непустых файлов
// каталога.
func envConstantsIn(t *testing.T, dir string) []string {
	t.Helper()

	var names []string

	for _, file := range productGoFiles(t, dir) {
		parsed := parseGo(t, file)

		for _, decl := range parsed.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}

			for _, spec := range gen.Specs {
				value, isValue := spec.(*ast.ValueSpec)
				if !isValue {
					continue
				}

				for i, name := range value.Names {
					if !strings.HasPrefix(name.Name, "Env") || i >= len(value.Values) {
						continue
					}

					lit, isLit := value.Values[i].(*ast.BasicLit)
					if isLit && lit.Kind == token.STRING {
						names = append(names, strings.Trim(lit.Value, `"`))
					}
				}
			}
		}
	}

	return names
}

// goListDeps возвращает транспозитивное замыкание зависимостей указанных пакетов.
func goListDeps(t *testing.T, dirs ...string) string {
	t.Helper()

	args := append([]string{"list", "-deps"}, dirs...)

	out, err := exec.CommandContext(t.Context(), "go", args...).CombinedOutput()
	require.NoErrorf(t, err, "go list -deps не выполнен: %s", out)

	return string(out)
}

// productGoFiles перечисляет .go-файлы каталога без суффикса _test.go.
func productGoFiles(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoErrorf(t, err, "каталог %s не прочитан", dir)

	var files []string

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}

		files = append(files, filepath.Join(dir, entry.Name()))
	}

	return files
}

func parseGo(t *testing.T, path string) *ast.File {
	t.Helper()

	fset := token.NewFileSet()

	parsed, err := parser.ParseFile(fset, path, nil, 0)
	require.NoErrorf(t, err, "файл %s не разобран", path)

	return parsed
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	body, err := os.ReadFile(path)
	require.NoErrorf(t, err, "файл %s не прочитан", path)

	return string(body)
}
