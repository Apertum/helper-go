package pipeline

import (
	"github.com/sirupsen/logrus"

	"helper-go/internal/models"
)

// События журнала этого объёма (§19 intent.md): приём файла регистрирует обработчик, создание задачи —
// хранилище, а здесь — обращения к внешним клиентам, смены статусов, отказы и разбор незавершённого.
// Имена событий служат признаком для разбора журнала, поэтому они константы, а не свободный текст.
const (
	eventSpeechCall      = "запрошено распознавание"
	eventLLMCall         = "запрошена выжимка"
	eventStatusChanged   = "статус задачи изменён"
	eventClientFailure   = "внешний клиент недоступен"
	eventStorageFailure  = "запись результата не выполнена"
	eventTaskRefused     = "задача обработки отвергнута"
	eventPoolStopped     = "конвейер остановлен"
	eventTasksSwept      = "незавершённые задачи разобраны"
	eventTaskStateFailed = "задача отвергнута без записи отказа"
)

// Имя поля события: по нему записи разбора группируются по событию, поэтому оно константа.
const fieldEvent = "event"

// Исход обращения к внешнему клиенту: поле позволяет отличить удачный вызов от отказа одной записью.
const (
	outcomeOK     = "ok"
	outcomeFailed = "failed"
)

// taskEntry — запись журнала с идентификаторами задачи и встречи. Ни байтов файла, ни текста результатов
// в полях нет: по журналу задача опознаётся идентификаторами.
func taskEntry(task models.ProcessingTask) *logrus.Entry {
	return logrus.WithFields(logrus.Fields{"task_id": task.ID, "meeting_id": task.MeetingID})
}

// logCall регистрирует обращение к внешнему клиенту вместе с исходом.
func logCall(event, provider, outcome string, task models.ProcessingTask) {
	taskEntry(task).WithFields(logrus.Fields{fieldEvent: event, "provider": provider, "outcome": outcome}).Info(event)
}

// logExternalFailure регистрирует отказ внешнего клиента: поле call отличает распознавание от выжимки,
// сам отказ остаётся общим событием.
func logExternalFailure(event, provider string, task models.ProcessingTask, cause error) {
	entry := taskEntry(task).WithField(fieldEvent, eventClientFailure).WithField("provider", provider)
	entry = entry.WithField("call", event)
	entry.WithError(cause).Error(eventClientFailure)
}

// logStorageFailure регистрирует ошибку хранилища при записи результата: задача останется в рабочем
// статусе, и знать об этом надо из журнала, а не по догадке.
func logStorageFailure(operation string, task models.ProcessingTask, cause error) {
	entry := taskEntry(task).WithField(fieldEvent, eventStorageFailure)
	if operation != "" {
		entry = entry.WithField("operation", operation)
	}

	entry.WithError(cause).Error(eventStorageFailure)
}

// logStatusChange регистрирует переход статуса с настоящим предыдущим значением.
func logStatusChange(task models.ProcessingTask, from, to string) {
	taskEntry(task).WithFields(logrus.Fields{
		fieldEvent:    eventStatusChanged,
		"from_status": from,
		"to_status":   to,
	}).Info(eventStatusChanged)
}

// logQueueFailure регистрирует сбой выбора задачи из очереди: идентификатор здесь неизвестен — задача
// именно не досталась, а воркер продолжит работу после паузы.
func logQueueFailure(cause error) {
	logrus.WithField(fieldEvent, eventStorageFailure).WithField("operation", "выбор задачи из очереди").
		WithError(cause).Error(eventStorageFailure)
}
