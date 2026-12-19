// Package llm содержит текстовую модель. Настоящих поставщиков в MVP нет: mock работает внутри
// процесса, возвращает детерминированный результат и не открывает сетевых соединений
// (decisions.md §2.1).
package llm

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

	// callDelay имитирует долгое поколение текста и, как и задержка распознавания, меньше taskTimeout.
	callDelay = 200 * time.Millisecond

	// minInputRunes — наименьший текст, который есть что сокращать: из одного символа выжимка короче
	// входа не получается, а выдавать несокращённый вход означало бы нарушать обещание «короче».
	minInputRunes = 2

	// answerLimit — сколько символов вопроса и контекста попадает в ответ: эхо произвольной длины
	// не нужно ни клиенту, ни журналу.
	answerLimit = 80
)

// ErrEmptyInput — вход непригоден: пустой текст или вопрос либо текст, который нечего сокращать.
var ErrEmptyInput = errors.New("вход недостаточен")

// Mock — текстовая модель внутри процесса. Состояния нет, экземпляры безопасны для нескольких
// воркеров сразу.
type Mock struct{}

// New создаёт mock-текстовую модель.
func New() *Mock { return &Mock{} }

// Summarize возвращает первую половину расшифровки. Никакого префикса не добавляется: длина результата
// обязана оставаться меньше длины входа при любом непустом тексте, а добавленная надпись её увеличила бы.
//
//nolint:methodtofunc // методы требуют интерфейс текстовой модели.
func (*Mock) Summarize(ctx context.Context, transcript string) (string, error) {
	// Пробельные символы в счёт не идут: текст из одних пробелов содержательным не является, а ждал бы
	// имитацию работы зря.
	runes := []rune(strings.TrimSpace(transcript))
	if len(runes) < minInputRunes {
		return "", fmt.Errorf("выжимка: %w: нужно не менее %d символов", ErrEmptyInput, minInputRunes)
	}

	if err := pause(ctx); err != nil {
		return "", fmt.Errorf("выжимка: %w", err)
	}

	return string(runes[:len(runes)/2]), nil
}

// Answer отвечает на вопрос по переданному тексту встречи: в ответе остаются ограниченные фрагменты
// вопроса и контекста, поэтому результат определён входом и не зависит от времени.
//
//nolint:methodtofunc // методы требуют интерфейс текстовой модели.
func (*Mock) Answer(ctx context.Context, question, contextText string) (string, error) {
	if strings.TrimSpace(question) == "" || strings.TrimSpace(contextText) == "" {
		return "", fmt.Errorf("ответ на вопрос: %w: нужны непустые вопрос и текст встречи", ErrEmptyInput)
	}

	if err := pause(ctx); err != nil {
		return "", fmt.Errorf("ответ на вопрос: %w", err)
	}

	return fmt.Sprintf("по тексту встречи: %s — %s", excerpt(question), excerpt(contextText)), nil
}

// pause имитирует длительность поколения текста и прекращается вместе с контекстом.
func pause(ctx context.Context) error {
	timer := time.NewTimer(callDelay)
	//nolint:deferusage // Stop отдаёт, не сработал ли таймер раньше: для очистки это не значение.
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("пауза поколения текста прервана: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// excerpt оставляет первые answerLimit символов значения; более длинное сокращается многоточием.
func excerpt(value string) string {
	runes := []rune(value)
	if len(runes) <= answerLimit {
		return value
	}

	return string(runes[:answerLimit]) + "…"
}
