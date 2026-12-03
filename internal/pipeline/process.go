package pipeline

import (
	"context"
	"fmt"

	"helper-go/internal/models"
)

// processSteps выполняет шаги обработки. Каждый долгий вызов ограничен собственным временем и делается
// при закрытой транзакции: хранилище не держит соединение, пока отвечает внешний сервис (design D6).
func (p *Pool) processSteps(ctx context.Context, task models.ProcessingTask) error {
	content, err := p.deps.Content.ContentForMeeting(ctx, task.MeetingID)
	if err != nil {
		logStorageFailure("чтение содержимого встречи", task, err)

		return fmt.Errorf("чтение содержимого встречи: %w", err)
	}

	transcript, err := p.transcribe(ctx, task, content)
	if err != nil {
		return err
	}

	if transcriptErr := p.deps.Tasks.SaveTranscript(ctx, task.ID, task.MeetingID, transcript, p.deps.SpeechProvider); transcriptErr != nil {
		logStorageFailure("запись расшифровки", task, transcriptErr)

		return fmt.Errorf("запись расшифровки: %w", transcriptErr)
	}

	logStatusChange(task, models.TaskProcessing, models.TaskTranscribed)

	summary, err := p.summarize(ctx, task, transcript)
	if err != nil {
		return err
	}

	if summaryErr := p.deps.Tasks.SaveSummary(ctx, task.ID, task.MeetingID, summary, p.deps.LLMProvider); summaryErr != nil {
		logStorageFailure("запись выжимки", task, summaryErr)

		return fmt.Errorf("запись выжимки: %w", summaryErr)
	}

	logStatusChange(task, models.TaskTranscribed, models.TaskSummarized)

	if completeErr := p.deps.Tasks.Complete(ctx, task.ID); completeErr != nil {
		logStorageFailure("завершение задачи", task, completeErr)

		return fmt.Errorf("завершение задачи: %w", completeErr)
	}

	logStatusChange(task, models.TaskSummarized, models.TaskCompleted)

	return nil
}

// transcribe распознаёт содержимое встречи, ограничивая обращение отдельным временем.
func (p *Pool) transcribe(ctx context.Context, task models.ProcessingTask, content models.MeetingContent) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, p.deps.Limits.SpeechCall)
	defer cancel()

	transcript, err := p.deps.Speech.Transcribe(callCtx, task.MeetingID, content.FileName, content.ContentType, content.Payload)
	if err != nil {
		logCall(eventSpeechCall, p.deps.SpeechProvider, outcomeFailed, task)
		logExternalFailure(eventSpeechCall, p.deps.SpeechProvider, task, err)

		return "", fmt.Errorf("распознавание речи не удалось: %w", err)
	}

	logCall(eventSpeechCall, p.deps.SpeechProvider, outcomeOK, task)

	return transcript, nil
}

// summarize получает выжимку по расшифровке, ограничивая обращение отдельным временем.
func (p *Pool) summarize(ctx context.Context, task models.ProcessingTask, transcript string) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, p.deps.Limits.LLMCall)
	defer cancel()

	summary, err := p.deps.LLM.Summarize(callCtx, transcript)
	if err != nil {
		logCall(eventLLMCall, p.deps.LLMProvider, outcomeFailed, task)
		logExternalFailure(eventLLMCall, p.deps.LLMProvider, task, err)

		return "", fmt.Errorf("выжимка не получена: %w", err)
	}

	logCall(eventLLMCall, p.deps.LLMProvider, outcomeOK, task)

	return summary, nil
}

// failTask записывает отказ. Запись идёт контекстом, независимым от отменённого контекста задачи: иначе
// отменённая при остановке задача осталась бы в рабочем статусе именно потому, что процесс останавливается.
func (p *Pool) failTask(ctx context.Context, task models.ProcessingTask, cause error) {
	taskEntry(task).WithField("event", eventTaskRefused).WithError(cause).Warn(eventTaskRefused)

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.deps.Limits.FailureWrite)
	defer cancel()

	err := p.deps.Tasks.MarkFailed(writeCtx, task.ID, cause.Error())
	if err != nil {
		taskEntry(task).WithField("event", eventTaskStateFailed).WithError(err).Error(eventTaskStateFailed)

		return
	}

	logStatusChange(task, "", models.TaskFailed)
}
