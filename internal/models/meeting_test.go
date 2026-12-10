package models

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	meetingID = "6f1c2a34-5b6d-4e7f-8a90-bc1d2e3f4a5b"
	taskID    = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
)

// TestMeetingMarshalShape проверяет форму ответа о встрече: идентификаторы и даты сериализуются так
// же, как у учётной записи, — имена полей не должны меняться от ответа к ответу.
func TestMeetingMarshalShape(t *testing.T) {
	t.Parallel()

	meeting := Meeting{
		ID:          meetingID,
		UserID:      taskID,
		SourceName:  "planerka.mp3",
		ContentType: "audio/mpeg",
		SizeBytes:   4096,
		CreatedAt:   time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC),
	}

	body, err := json.Marshal(meeting)
	require.NoError(t, err)

	assert.JSONEq(t, `{"id":"`+meetingID+`","user_id":"`+taskID+`","source_name":"planerka.mp3",`+
		`"content_type":"audio/mpeg","size_bytes":4096,"created_at":"2026-12-01T12:00:00Z"}`, string(body))
}

// TestMeetingContentOmitsPayload проверяет, что байты принятого файла не покидают сервис через модель:
// тег json:"-" исключает поле, поэтому список встреч или выжимка не унесут содержимое целиком.
func TestMeetingContentOmitsPayload(t *testing.T) {
	t.Parallel()

	content := MeetingContent{
		MeetingID:   meetingID,
		Payload:     []byte("sekret-soderzhimoe-fayla"),
		FileName:    "planerka.mp3",
		ContentType: "audio/mpeg",
	}

	body, err := json.Marshal(content)
	require.NoError(t, err)

	assert.NotContains(t, string(body), "sekret-soderzhimoe-fayla")
	assert.JSONEq(t, `{"meeting_id":"`+meetingID+`","file_name":"planerka.mp3","content_type":"audio/mpeg"}`, string(body))
}

// TestProcessingTaskMarshalShape проверяет ответ задачи: текст отказа появляется только у отказа,
// рабочее состояние не отдаёт пустое поле.
func TestProcessingTaskMarshalShape(t *testing.T) {
	t.Parallel()

	moment := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

	body, err := json.Marshal(ProcessingTask{ID: taskID, MeetingID: meetingID, Status: TaskCreated, CreatedAt: moment, UpdatedAt: moment})
	require.NoError(t, err)
	assert.NotContains(t, string(body), "fail_reason")

	rejected, err := json.Marshal(ProcessingTask{ID: taskID, MeetingID: meetingID, Status: TaskFailed, FailReason: "база недоступна", CreatedAt: moment, UpdatedAt: moment})
	require.NoError(t, err)
	assert.Contains(t, string(rejected), `"fail_reason":"база недоступна"`)
}

// TestStatusEventMarshalShape проверяет запись истории: у первого перехода предыдущего статуса нет.
func TestStatusEventMarshalShape(t *testing.T) {
	t.Parallel()

	body, err := json.Marshal(StatusEvent{ID: 7, TaskID: taskID, ToStatus: TaskCreated, OccurredAt: time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)})
	require.NoError(t, err)

	assert.NotContains(t, string(body), "from_status")
	assert.Contains(t, string(body), `"to_status":"created"`)
}
