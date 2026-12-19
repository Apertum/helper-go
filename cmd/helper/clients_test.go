package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/config"
	"helper-go/internal/llm"
	"helper-go/internal/models"
	"helper-go/internal/pipeline"
	"helper-go/internal/service"
	"helper-go/internal/speech"
)

// Имена провайдеров из настроек выбирают реализации и одновременно попадают в столбец provider
// записей результатов, поэтому имя клиента обязано совпадать со значением настройки.
func TestNewClientsSelectsConfiguredProviders(t *testing.T) {
	t.Parallel()

	speechClient, llmClient, err := newClients(&config.Config{SpeechProvider: speech.Provider, LLMProvider: llm.Provider})

	require.NoError(t, err)
	require.NotNil(t, speechClient)
	require.NotNil(t, llmClient)

	_, isSpeechMock := speechClient.(*speech.Mock)
	assert.True(t, isSpeechMock, "выбрана не mock-реализация распознавания: %T", speechClient)

	_, isLLMMock := llmClient.(*llm.Mock)
	assert.True(t, isLLMMock, "выбрана не mock-реализация модели: %T", llmClient)
}

// Неизвестное имя отвергается на сборке процесса с указанием настройки и значения: молчаливый возврат
// к заглушке выдал бы пользователю результат неизвестного происхождения.
func TestNewClientsRejectsUnknownProviders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		cfg         config.Config
		wantErrPart []string
	}{
		{
			name:        "неизвестное распознавание",
			cfg:         config.Config{SpeechProvider: "whisper", LLMProvider: llm.Provider},
			wantErrPart: []string{config.EnvSpeechProvider, "whisper", speech.Provider},
		},
		{
			name:        "неизвестная модель",
			cfg:         config.Config{SpeechProvider: speech.Provider, LLMProvider: "gpt"},
			wantErrPart: []string{config.EnvLLMProvider, "gpt", llm.Provider},
		},
		{
			name:        "пустое значение распознавания",
			cfg:         config.Config{LLMProvider: llm.Provider},
			wantErrPart: []string{config.EnvSpeechProvider, speech.Provider},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := tc.cfg

			speechClient, llmClient, err := newClients(&cfg)

			require.Error(t, err)

			for _, part := range tc.wantErrPart {
				assert.Contains(t, err.Error(), part)
			}

			assert.Nil(t, speechClient, "при отказе клиент не возвращается")
			assert.Nil(t, llmClient, "при отказе клиент не возвращается")
		})
	}
}

// Конвейер собирается теми же значениями настроек; отказ выбора клиентов не даёт собрать пул.
func TestNewPipelineRejectsUnknownProvider(t *testing.T) {
	t.Parallel()

	pool, err := newPipeline(&config.Config{SpeechProvider: speech.Provider, LLMProvider: "gpt"}, nil, nil)

	require.Error(t, err)
	assert.Nil(t, pool)
	assert.Contains(t, err.Error(), config.EnvLLMProvider)
}

func TestNewPipelineBuildsFromSettings(t *testing.T) {
	t.Parallel()

	pool, err := newPipeline(
		&config.Config{SpeechProvider: speech.Provider, LLMProvider: llm.Provider},
		stubTaskStore{},
		stubContentReader{},
	)

	require.NoError(t, err)
	require.NotNil(t, pool)
}

// stubTaskStore — заглушка хранилища задач: сборка конвейера проверяется без базы.
type stubTaskStore struct{}

func (stubTaskStore) ClaimNext(context.Context) (models.ProcessingTask, bool, error) {
	return models.ProcessingTask{}, false, nil
}

func (stubTaskStore) SaveTranscript(context.Context, string, string, string, string) error {
	return nil
}

func (stubTaskStore) SaveSummary(context.Context, string, string, string, string) error { return nil }

func (stubTaskStore) Complete(context.Context, string) error { return nil }

func (stubTaskStore) MarkFailed(context.Context, string, string) error { return nil }

func (stubTaskStore) MarkInterrupted(context.Context, []string, string) (int, error) { return 0, nil }

func (stubTaskStore) InterruptStale(context.Context, time.Time, string) (int, error) { return 0, nil }

// stubContentReader — заглушка чтения содержимого встреч.
type stubContentReader struct{}

func (stubContentReader) ContentForMeeting(context.Context, string) (models.MeetingContent, error) {
	return models.MeetingContent{}, nil
}

var (
	_ pipeline.TaskStore     = stubTaskStore{}
	_ pipeline.ContentReader = stubContentReader{}
	_ service.SpeechClient   = (*speech.Mock)(nil)
	_ service.LLMClient      = (*llm.Mock)(nil)
)
