package main

import (
	"errors"
	"fmt"

	"helper-go/internal/config"
	"helper-go/internal/llm"
	"helper-go/internal/pipeline"
	"helper-go/internal/service"
	"helper-go/internal/speech"
)

// newPipeline собирает конвейер обработки встреч: имена провайдеров из настроек попадают в записи
// результатов, клиенты выбираются теми же значениями.
func newPipeline(cfg *config.Config, store pipeline.TaskStore, content pipeline.ContentReader) (*pipeline.Pool, error) {
	speechClient, llmClient, err := newClients(cfg)
	if err != nil {
		return nil, err
	}

	return newPipelineWith(cfg, store, content, speechClient, llmClient)
}

// newPipelineWith собирает тот же конвейер над готовыми клиентами: процессу нужен один и тот же
// экземпляр модели и для обработки, и для ответов на вопросы о встрече, а два клиента одного имени
// означали бы два пути до реализации.
func newPipelineWith(cfg *config.Config, store pipeline.TaskStore, content pipeline.ContentReader,
	speechClient service.SpeechClient, llmClient service.LLMClient,
) (*pipeline.Pool, error) {
	pool, err := pipeline.New(pipeline.Dependencies{
		Tasks:          store,
		Content:        content,
		Speech:         speechClient,
		LLM:            llmClient,
		SpeechProvider: cfg.SpeechProvider,
		LLMProvider:    cfg.LLMProvider,
	})
	if err != nil {
		return nil, fmt.Errorf("сборка конвейера: %w", err)
	}

	return pool, nil
}

// newClients собирает клиентов внешних сервисов по именам из настроек. Значение проверяется здесь
// повторно — вторая линия после config.Load: процесс не должен собираться с клиентом, имени которого
// не знает, даже если настройки пришли мимо разбора.
//
// При отказе возвращаются нулевые интерфейсы, а не обёртка над нулевым указателем: вызывающий код
// обязан отличить отсутствие клиента присваиванием nil.
func newClients(cfg *config.Config) (service.SpeechClient, service.LLMClient, error) {
	speechClient, err := newSpeechClient(cfg.SpeechProvider)
	if err != nil {
		return nil, nil, err
	}

	llmClient, err := newLLMClient(cfg.LLMProvider)
	if err != nil {
		return nil, nil, err
	}

	return speechClient, llmClient, nil
}

// errProviderUnknown — имя клиента не совпало с доступной реализацией: настройка содержит
// опечатку либо значение из будущей версии.
var errProviderUnknown = errors.New("выбран неизвестный клиент")

// newSpeechClient выбирает распознавание речи по имени реализации.
func newSpeechClient(provider string) (service.SpeechClient, error) {
	if provider != speech.Provider {
		return nil, fmt.Errorf("%w: %s=%q, доступна только %q", errProviderUnknown, config.EnvSpeechProvider, provider, speech.Provider)
	}

	return speech.New(), nil
}

// newLLMClient выбирает текстовую модель по имени реализации.
func newLLMClient(provider string) (service.LLMClient, error) {
	if provider != llm.Provider {
		return nil, fmt.Errorf("%w: %s=%q, доступна только %q", errProviderUnknown, config.EnvLLMProvider, provider, llm.Provider)
	}

	return llm.New(), nil
}
