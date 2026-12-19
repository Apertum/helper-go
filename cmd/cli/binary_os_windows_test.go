//go:build windows

package main

import "os"

// exeName даёт имя исполняемого файла: `go build` с явным `-o` расширения не добавляет (GOROOT
// src/cmd/go/internal/work/build.go), а запуск по абсолютному пути резолвится через PATHEXT и файл без
// расширения не находит.
func exeName(name string) string {
	return name + ".exe"
}

// stopLikeOperator убирает сервис принудительно: os.Process.Signal на Windows умеет только Kill, плановые
// SIGTERM и Ctrl+C недоставимы (GOROOT src/os/exec_windows.go), поэтому проверять плановую остановку на
// этой ОС нечем — она проверяется в POSIX-варианте этого файла.
func stopLikeOperator(process *os.Process) {
	_ = process.Kill() //nolint:errdiscarded // Процесс мог завершиться раньше; уборка повторяемой не бывает.
}
