//go:build !windows

package main

import "os"

// exeName даёт имя собираемого исполняемого файла: за пределами Windows расширений исполняемых файлов нет.
func exeName(name string) string {
	return name
}

// stopLikeOperator останавливает сервис Ctrl+C — тем же способом, каким его останавливает оператор в
// терминале (signal.NotifyContext в main слушает os.Interrupt наравне с SIGTERM). Ошибка не разбирается:
// процесс, который сигнала не принял, уберёт принудительная остановка по таймауту ожидания.
func stopLikeOperator(process *os.Process) {
	_ = process.Signal(os.Interrupt) //nolint:errdiscarded // Отсутствие сигнала обработает ожидание с Kill'ом по таймауту.
}
