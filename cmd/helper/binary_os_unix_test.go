//go:build !windows

package main

import (
	"os"
	"syscall"
)

// exeName даёт имя собираемого исполняемого файла: за пределами Windows расширений исполняемых файлов нет.
func exeName(name string) string {
	return name
}

// stopLikeOperator останавливает процесс тем же сигналом, каким его останавливает оператор: SIGTERM.
func stopLikeOperator(process *os.Process) error {
	return process.Signal(syscall.SIGTERM)
}
