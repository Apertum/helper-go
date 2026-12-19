// Package speech содержит распознавание речи. Настоящих поставщиков в MVP нет: mock возвращает
// детерминированный текст, работает внутри процесса и не открывает сетевых соединений
// (decisions.md §2.1).
package speech

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// Provider — имя реализации: попадает в поле provider записи и в значение настройки выбора.
	Provider = "mock"

	// callDelay имитирует долгое распознавание. Он заметно меньше taskTimeout конвейера, но достаточен,
	// чтобы тесты отмены и лимита параллелизма успели заметить выполнение.
	callDelay = 300 * time.Millisecond

	// fragments — число повторяемых фрагментов: транскрипция заведомо длиннее выжимки, иначе проверка
	// сокращения текста ничего не проверяет.
	fragments = 3
)

// ErrEmptyContent — распознавать нечего: пустое содержимое отвергается до имитации работы.
var ErrEmptyContent = errors.New("нечего распознавать")

// Mock — распознавание речи внутри процесса. Состояния нет, поэтому экземпляры безопасны для
// одновременной работы нескольких воркеров.
type Mock struct{}

// New создаёт mock-распознавание.
func New() *Mock { return &Mock{} }

// Transcribe возвращает текст, собранный только из аргументов: одинаковый вход даёт одинаковый
// результат, а разные встречи различаются между собой. Обращения по сети нет ни при каком входе.
//
//nolint:methodtofunc // метод требует интерфейс распознавания.
func (*Mock) Transcribe(ctx context.Context, meetingID, fileName, contentType string, payload []byte) (string, error) {
	if len(payload) == 0 {
		return "", fmt.Errorf("распознавание встречи %s: %w", meetingID, ErrEmptyContent)
	}

	if err := pause(ctx); err != nil {
		return "", fmt.Errorf("распознавание встречи %s: %w", meetingID, err)
	}

	fragment := fmt.Sprintf("фрагмент расшифровки встречи %s: файл %s типа %s размером %d байт",
		meetingID, orUnknown(fileName), orUnknown(contentType), len(payload))

	return strings.TrimSuffix(strings.Repeat(fragment+". ", fragments), ". "), nil
}

// pause имитирует длительность распознавания и прекращается вместе с контекстом: отменённая задача
// не должна дожидаться окончания задержки.
func pause(ctx context.Context) error {
	timer := time.NewTimer(callDelay)
	//nolint:deferusage // Stop отдаёт, не сработал ли таймер раньше: для очистки это не значение.
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("пауза распознавания прервана: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// orUnknown подставляет заметную метку вместо пустого имени или типа: текст остаётся читаемым,
// а отсутствие значения не превращает фразу в «файл  типа ».
func orUnknown(value string) string {
	if value == "" {
		return "неизвестно"
	}

	return value
}
