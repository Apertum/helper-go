package models

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixedMoment — момент для строк представлений: даты обязаны сериализоваться, а не теряться.
var fixedMoment = time.Date(2026, time.December, 2, 10, 0, 0, 0, time.UTC)

// TestMeetingViewsHoldNoFileBytes проверяет главное ограничение выборок: ни одно представление не
// может унести байты принятого файла, потому что такого поля в них нет вовсе.
func TestMeetingViewsHoldNoFileBytes(t *testing.T) {
	t.Parallel()

	views := []any{MeetingListItem{}, MeetingStatus{}, MeetingMaterials{}, MeetingMatch{}}

	byteSlice := reflect.TypeFor[[]byte]()

	for _, view := range views {
		value := reflect.TypeOf(view)
		for field := range value.Fields() {
			assert.NotEqual(t, byteSlice, field.Type,
				"поле %s.%s не должно переносить содержимое файла", value.Name(), field.Name)
		}
	}
}

// TestMeetingListItemJSONFields проверяет имена полей ответа списка (§7 intent.md): CLI будет читать
// их буквально, поэтому расхождение с договорённостями заметнее в тесте, чем в проде.
func TestMeetingListItemJSONFields(t *testing.T) {
	t.Parallel()

	item := MeetingListItem{
		MeetingID:   "1b2c3d4e-5f60-4a1b-9c2d-3e4f5a6b7c8d",
		SourceName:  "vyplanirovka.txt",
		CreatedAt:   fixedMoment,
		Status:      TaskCompleted,
		SummaryBody: "обсудили сроки",
	}

	raw, err := json.Marshal(item)

	require.NoError(t, err)

	body := string(raw)

	for _, field := range []string{`"meeting_id"`, `"source_name"`, `"created_at"`, `"status"`, `"summary"`} {
		assert.Contains(t, body, field)
	}

	assert.Contains(t, body, TaskCompleted)
	assert.Contains(t, body, "обсудили сроки")
}

// TestMeetingStatusOmitsFailReason проверяет, что текст причины появляется только при отказе: для
// прочих статусов поля в ответе быть не должно (§7 intent.md).
func TestMeetingStatusOmitsFailReason(t *testing.T) {
	t.Parallel()

	running, err := json.Marshal(MeetingStatus{MeetingID: "id", Status: TaskProcessing, CreatedAt: fixedMoment, StatusChangedAt: fixedMoment})

	require.NoError(t, err)
	assert.NotContains(t, string(running), "fail_reason")

	failed, err := json.Marshal(MeetingStatus{MeetingID: "id", Status: TaskFailed, CreatedAt: fixedMoment, StatusChangedAt: fixedMoment, FailReason: "клиент недоступен"})

	require.NoError(t, err)
	assert.Contains(t, string(failed), "fail_reason")
	assert.Contains(t, string(failed), "клиент недоступен")
}

// TestMeetingMaterialsAnswerContext проверяет выбор текста для ответа на вопрос: выжимка важнее,
// транскрипция служит запасным материалом, а их отсутствие различается пустым ответом (design D6).
func TestMeetingMaterialsAnswerContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		materials      MeetingMaterials
		wantContext    string
		wantTranscript bool
		wantSummary    bool
	}{
		{
			name:        "выжимка и транскрипция",
			materials:   MeetingMaterials{TranscriptBody: "полный текст", SummaryBody: "кратко"},
			wantContext: "кратко", wantTranscript: true, wantSummary: true,
		},
		{
			name:        "только транскрипция",
			materials:   MeetingMaterials{TranscriptBody: "полный текст"},
			wantContext: "полный текст", wantTranscript: true, wantSummary: false,
		},
		{
			name:        "только выжимка",
			materials:   MeetingMaterials{SummaryBody: "кратко"},
			wantContext: "кратко", wantTranscript: false, wantSummary: true,
		},
		{
			name:        "материалов нет",
			materials:   MeetingMaterials{Status: TaskProcessing},
			wantContext: "", wantTranscript: false, wantSummary: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.wantContext, test.materials.AnswerContext())
			assert.Equal(t, test.wantTranscript, test.materials.HasTranscript())
			assert.Equal(t, test.wantSummary, test.materials.HasSummary())
		})
	}
}
