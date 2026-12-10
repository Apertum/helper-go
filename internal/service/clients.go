package service

import "context"

// SpeechClient — то, что обработке задачи нужно от распознавания речи. Интерфейс объявлен у
// потребителя: смена реализации или способа обращения ничего в этом пакете не меняет.
//
// Аргументы переданы значениями, а не общим типом запроса, чтобы пакет реализации не зависел от
// этого пакета: соответствие интерфейсу проверяется присваиванием при сборке процесса, а mock-пакет
// остаётся свободным от транзитивных зависимостей сервиса — в том числе от сетевых пакетов.
type SpeechClient interface {
	// Transcribe распознаёт содержимое файла встречи и возвращает текст расшифровки.
	Transcribe(ctx context.Context, meetingID, fileName, contentType string, payload []byte) (string, error)
}

// LLMClient — то, что обработке задачи и будущему `chat` нужно от текстовой модели. Метод ответа на
// вопрос заводится здесь: тот же путь, которым выборки будут отдавать вопросы по встрече.
type LLMClient interface {
	// Summarize возвращает краткую выжимку по расшифровке.
	Summarize(ctx context.Context, transcript string) (string, error)
	// Answer отвечает на вопрос по переданному тексту встречи.
	Answer(ctx context.Context, question, contextText string) (string, error)
}
