package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"helper-go/internal/models"
)

// Ошибки уровня хранилища для встреч и задач. Различаются через errors.Is слоем сервиса.
var (
	ErrMeetingNotFound  = errors.New("встреча не найдена")
	ErrContentNotFound  = errors.New("содержимое встречи не найдено")
	ErrUnexpectedStatus = errors.New("задача оказалась в непредвиденном статусе")
)

// Запросы приёма встречи. Встреча, её содержимое и задача обработки заводятся одним изменением
// схемы в одной транзакции (§11 intent.md): встречу без задачи сервис оставить не может.
// Первая строка истории статусов пишется здесь же — переход «пусто → created» тоже переход.
const (
	createMeetingQuery = `
		INSERT INTO meetings (user_id, source_name, content_type, size_bytes)
		VALUES ($1, $2, $3, $4)
		RETURNING id`
	createContentQuery = `INSERT INTO meeting_contents (meeting_id, payload) VALUES ($1, $2)`
	createTaskQuery    = `INSERT INTO processing_tasks (meeting_id) VALUES ($1) RETURNING id`
	insertEventQuery   = `INSERT INTO task_status_events (task_id, from_status, to_status, reason) VALUES ($1, $2, $3, $4)`
)

// selectMeetingByUserSQL — единственный способ прочитать встречу: фильтр по владельцу встроен в
// запрос, поэтому варианта «прочитать чужую встречу» в этом пакете нет вовсе, а отказ неотличим от
// отсутствия встречи.
const selectMeetingByUserSQL = `
	SELECT id, user_id, source_name, content_type, size_bytes, created_at
	FROM meetings
	WHERE id = $1 AND user_id = $2`

const selectContentSQL = `
	SELECT c.meeting_id, c.payload, m.source_name, m.content_type
	FROM meeting_contents AS c
	JOIN meetings AS m ON m.id = c.meeting_id
	WHERE c.meeting_id = $1`

// Meetings — доступ к встречам. Пул соединений остаётся внутри пакета.
type Meetings struct {
	db *sql.DB
}

// NewMeetings создаёт доступ к встречам поверх пула соединений.
func NewMeetings(db *sql.DB) *Meetings {
	return &Meetings{db: db}
}

// CreateWithContentAndTask заводит встречу, её содержимое и задачу обработки одной транзакцией и
// возвращает оба назначенных базой идентификатора. Любая неудача откатывает всё изменение целиком:
// ни строки встречи без задачи, ни байтов без встречи не остаётся.
func (r *Meetings) CreateWithContentAndTask(
	ctx context.Context,
	userID, sourceName, contentType string,
	payload []byte,
) (models.Meeting, models.ProcessingTask, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return models.Meeting{}, models.ProcessingTask{}, fmt.Errorf("начало приёма встречи: %w", err)
	}

	defer func() { _ = tx.Rollback() }() //nolint:errdiscarded // Откат после коммита ничего не меняет: транзакция уже завершена.

	var (
		meetingID string
		taskID    string
	)

	if err = tx.QueryRowContext(ctx, createMeetingQuery, userID, sourceName, contentType, len(payload)).Scan(&meetingID); err != nil {
		return models.Meeting{}, models.ProcessingTask{}, fmt.Errorf("добавление встречи: %w", err)
	}

	if _, err = tx.ExecContext(ctx, createContentQuery, meetingID, payload); err != nil {
		return models.Meeting{}, models.ProcessingTask{}, fmt.Errorf("добавление содержимого встречи: %w", err)
	}

	if err = tx.QueryRowContext(ctx, createTaskQuery, meetingID).Scan(&taskID); err != nil {
		return models.Meeting{}, models.ProcessingTask{}, fmt.Errorf("добавление задачи обработки: %w", err)
	}

	if _, err = tx.ExecContext(ctx, insertEventQuery, taskID, nil, models.TaskCreated, ""); err != nil {
		return models.Meeting{}, models.ProcessingTask{}, fmt.Errorf("добавление записи истории статусов: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return models.Meeting{}, models.ProcessingTask{}, fmt.Errorf("запись встречи и задачи: %w", err)
	}

	return models.Meeting{ID: meetingID, UserID: userID, SourceName: sourceName, ContentType: contentType, SizeBytes: int64(len(payload))},
		models.ProcessingTask{ID: taskID, MeetingID: meetingID, Status: models.TaskCreated}, nil
}

// ByIDForUser читает встречу её владельца. Чужая встреча и неизвестная отдаются одной ошибкой, чтобы
// по ответу нельзя было узнать, существует ли встреча у другого пользователя (design D9).
func (r *Meetings) ByIDForUser(ctx context.Context, meetingID, userID string) (models.Meeting, error) {
	var meeting models.Meeting

	err := r.db.QueryRowContext(ctx, selectMeetingByUserSQL, meetingID, userID).
		Scan(&meeting.ID, &meeting.UserID, &meeting.SourceName, &meeting.ContentType, &meeting.SizeBytes, &meeting.CreatedAt)
	switch {
	case err == nil:
		return meeting, nil
	case errors.Is(err, sql.ErrNoRows):
		return models.Meeting{}, fmt.Errorf("чтение встречи: %w", ErrMeetingNotFound)
	default:
		return models.Meeting{}, fmt.Errorf("чтение встречи: %w", err)
	}
}

// ContentForMeeting читает байты встречи для конвейера вместе с именем и объявленным типом: mock-клиент
// подписывает ими результат, поэтому чтение содержимого отдельно от подписи невозможно.
func (r *Meetings) ContentForMeeting(ctx context.Context, meetingID string) (models.MeetingContent, error) {
	var content models.MeetingContent

	err := r.db.QueryRowContext(ctx, selectContentSQL, meetingID).
		Scan(&content.MeetingID, &content.Payload, &content.FileName, &content.ContentType)
	switch {
	case err == nil:
		return content, nil
	case errors.Is(err, sql.ErrNoRows):
		return models.MeetingContent{}, fmt.Errorf("чтение содержимого встречи: %w", ErrContentNotFound)
	default:
		return models.MeetingContent{}, fmt.Errorf("чтение содержимого встречи: %w", err)
	}
}
