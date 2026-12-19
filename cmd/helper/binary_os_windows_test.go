//go:build windows

package main

import "os"

// exeName даёт имя исполняемого файла: `go build` с явным `-o` расширения не добавляет (GOROOT
// src/cmd/go/internal/work/build.go), а запуск по абсолютному пути резолвится через PATHEXT и файл без
// расширения не находит.
func exeName(name string) string {
	return name + ".exe"
}

// stopLikeOperator сообщает вызывающему тесту о недоставимом плановом сигнале (errGracefulStopUnsupported):
// os.Process.Signal на Windows умеет только принудительный Kill, SIGTERM и os.Interrupt возвращают EWINDOWS
// (GOROOT src/os/exec_windows.go). Вызывающий тест по этому признаку убирает процесс Kill'ом и помечает
// проверку плановой остановки пропуском.
func stopLikeOperator(*os.Process) error {
	return errGracefulStopUnsupported
}
