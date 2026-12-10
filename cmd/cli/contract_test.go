package main

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

// Сверка формата ответов. Строки выборок клиент раскладывает теми же структурами, что отдаёт сервис
// (`internal/models`), поэтому переименование поля на сервисе обязано стать находкой теста, а не тихо
// опустевшей колонкой у пользователя. Внешние ключи конвертов (`meetings`, `matches`, `limit`) клиент
// объявляет своими структурами: они описаны в слое бизнес-логики, который клиенту недоступен
// (decisions.md §2.2), а их соответствие проверяет сквозной прогон против собранного процесса.

func TestModelTagsMatchWhatClientReads(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		model    any
		expected []string
	}{
		{
			name:     "строка списка встреч",
			model:    models.MeetingListItem{},
			expected: []string{"created_at", "meeting_id", "source_name", "status", "summary"},
		},
		{
			name:     "состояние обработки",
			model:    models.MeetingStatus{},
			expected: []string{"created_at", "fail_reason", "meeting_id", "status", "status_changed_at"},
		},
		{
			name:     "совпадение при поиске",
			model:    models.MeetingMatch{},
			expected: []string{"created_at", "excerpt", "meeting_id", "status"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.expected, jsonTagsOf(tc.model))
		})
	}
}

// Лишние ключи JSON разбираются без ошибки, поэтому проверяется прямо: каждое поле строки списка должно
// дойти до вывода, а не раствориться в неотображённом поле структуры.
func TestClientDecodesEveryTagOfListRow(t *testing.T) {
	t.Parallel()

	var decoded listAnswer

	body := `{"meetings":[{"meeting_id":"m-1","source_name":"файл.txt","created_at":"2026-12-01T10:00:00Z",` +
		`"status":"completed","summary":"выжимка"}],"limit":50}`
	require.NoError(t, json.Unmarshal([]byte(body), &decoded))

	require.Len(t, decoded.Meetings, 1)
	row := decoded.Meetings[0]

	assert.Equal(t, "m-1", row.MeetingID)
	assert.Equal(t, "файл.txt", row.SourceName)
	assert.Equal(t, "completed", row.Status)
	assert.Equal(t, "выжимка", row.SummaryBody)
	require.False(t, row.CreatedAt.IsZero())
	assert.Equal(t, 50, decoded.Limit)
}

// Причина отказа — необязательное поле: при `failed` оно читается, в остальных статусах его отсутствие
// не мешает разбору.
func TestClientDecodesStatusFailReason(t *testing.T) {
	t.Parallel()

	var failed models.MeetingStatus

	body := `{"meeting_id":"m-1","status":"failed","created_at":"2026-12-01T10:00:00Z",` +
		`"status_changed_at":"2026-12-01T10:05:00Z","fail_reason":"реализация отказала"}`
	require.NoError(t, json.Unmarshal([]byte(body), &failed))

	assert.Equal(t, "реализация отказала", failed.FailReason)
	require.False(t, failed.StatusChangedAt.IsZero())

	var running models.MeetingStatus

	body = `{"meeting_id":"m-1","status":"processing","created_at":"2026-12-01T10:00:00Z",` +
		`"status_changed_at":"2026-12-01T10:05:00Z"}`
	require.NoError(t, json.Unmarshal([]byte(body), &running))

	assert.Empty(t, running.FailReason)
}

// Конверты ответов клиент описывает сам — свверяет их с фактической выдачей сквозной прогон; здесь
// проверяется, что имена полей конвертов не разъезжаются с тем, что читают команды.
func TestEnvelopeFieldNamesAreStatedOnce(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"limit", "meetings"}, jsonTagsOf(listAnswer{}))
	assert.Equal(t, []string{"limit", "matches"}, jsonTagsOf(searchAnswer{}))
	assert.Equal(t, []string{"created_at", "meeting_id", "provider", "transcript"}, jsonTagsOf(transcriptAnswer{}))
	assert.Equal(t, []string{"meeting_id", "status", "task_id"}, jsonTagsOf(intakeAnswer{}))
	assert.Equal(t, []string{"answer", "meeting_id"}, jsonTagsOf(answerResponse{}))
	assert.Equal(t, []string{"question"}, jsonTagsOf(questionRequest{}))
	assert.Equal(t, []string{"login", "password"}, jsonTagsOf(credentials{}))
	assert.Equal(t, []string{"refresh_token"}, jsonTagsOf(refreshRequest{}))
	assert.Equal(t, []string{"access_token", "expires_in", "id", "login", "refresh_expires_in", "refresh_token"},
		jsonTagsOf(authResponse{}))
}

// jsonTagsOf — отсортированные имена JSON-полей структуры без модификаторов.
func jsonTagsOf(value any) []string {
	structType := reflect.TypeOf(value)

	tags := make([]string, 0, structType.NumField())

	for field := range structType.Fields() {
		tag, ok := field.Tag.Lookup("json")
		if !ok {
			continue
		}

		name, _, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}

		tags = append(tags, name)
	}

	slices.Sort(tags)

	return tags
}
