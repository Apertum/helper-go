package speech

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMeetingID = "6f1c2a34-5b6d-4e7f-8a90-bc1d2e3f4a5b"

// TestTranscribeIsDeterministic проверяет воспроизводимость прогонов: одинаковые аргументы обязаны
// давать побайтово одинаковый текст, иначе сравнение результата в тестах обработки было бы случайным.
func TestTranscribeIsDeterministic(t *testing.T) {
	t.Parallel()

	client := New()
	payload := []byte("audio-bytes")

	first, err := client.Transcribe(context.Background(), testMeetingID, "planerka.mp3", "audio/mpeg", payload)
	require.NoError(t, err)

	second, err := client.Transcribe(context.Background(), testMeetingID, "planerka.mp3", "audio/mpeg", payload)
	require.NoError(t, err)

	assert.Equal(t, first, second)
	assert.Contains(t, first, testMeetingID)
	assert.Contains(t, first, "planerka.mp3")
	assert.Greater(t, len([]rune(first)), len([]rune("фрагмент расшифровки")), "текст должен быть длиннее одного фрагмента")
}

// TestTranscribeDiffersPerMeeting проверяет, что результат привязан к встрече: две разные встречи не
// дают одинаковый текст, иначе проверка «сохранена выжимка именно этой встречи» была бы ложной.
func TestTranscribeDiffersPerMeeting(t *testing.T) {
	t.Parallel()

	client := New()
	payload := []byte("audio-bytes")

	mine, err := client.Transcribe(context.Background(), testMeetingID, "a.mp3", "audio/mpeg", payload)
	require.NoError(t, err)

	foreign, err := client.Transcribe(context.Background(), strings.Repeat("f", len(testMeetingID)), "a.mp3", "audio/mpeg", payload)
	require.NoError(t, err)

	assert.NotEqual(t, mine, foreign)
}

// TestTranscribeRejectsEmptyContent проверяет отказ на пустом содержимом: он выдаётся до имитации
// работы, поэтому пустая задача не занимает воркера на время задержки.
func TestTranscribeRejectsEmptyContent(t *testing.T) {
	t.Parallel()

	started := time.Now()

	text, err := New().Transcribe(context.Background(), testMeetingID, "a.mp3", "audio/mpeg", nil)

	assert.Empty(t, text)
	require.ErrorIs(t, err, ErrEmptyContent)
	assert.Less(t, time.Since(started), callDelay, "отказ не должен ждать имитацию распознавания")
}

// TestTranscribeStopsOnContextCancel проверяет уважение к отмене: отменённый контекст возвращается
// различимой ошибкой отмены, а не текстом расшифровки.
func TestTranscribeStopsOnContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	text, err := New().Transcribe(ctx, testMeetingID, "a.mp3", "audio/mpeg", []byte("x"))

	assert.Empty(t, text)
	require.ErrorIs(t, err, context.Canceled)
}

// TestTranscribeStopsOnDeadline проверяет ту же ветку через превышение времени: таймаут задачи
// ограничивает и обращение к клиенту.
func TestTranscribeStopsOnDeadline(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()

	_, err := New().Transcribe(ctx, testMeetingID, "a.mp3", "audio/mpeg", []byte("x"))

	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestTranscribeToleratesEmptyMetadata проверяет читаемость текста при пустых имени и типе: значения
// приходят из формы и могут оказаться пустыми.
func TestTranscribeToleratesEmptyMetadata(t *testing.T) {
	t.Parallel()

	text, err := New().Transcribe(context.Background(), testMeetingID, "", "", []byte("x"))

	require.NoError(t, err)
	assert.NotContains(t, text, "файл  типа ")
	assert.Contains(t, text, "неизвестно")
}

// TestImplementsConsumerContract фиксирует соответствие контракту потребителя одним присваиванием:
// пакет реализации не импортирует пакет сервиса, поэтому проверка нужна здесь.
func TestImplementsConsumerContract(t *testing.T) {
	t.Parallel()

	var client interface {
		Transcribe(ctx context.Context, meetingID, fileName, contentType string, payload []byte) (string, error)
	} = New()

	require.NotNil(t, client)
	assert.Equal(t, "mock", Provider)
}
