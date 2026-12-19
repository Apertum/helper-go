package pipeline

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

// Записи журнала собираются хуком один раз до начала тестов: менять вывод общего журналира внутри теста
// — гонка при `-race`.
type journalHook struct {
	mu      sync.Mutex
	records []string
}

func (h *journalHook) Fire(entry *logrus.Entry) error {
	text := entry.Message

	if cause, found := entry.Data[logrus.ErrorKey]; found {
		text = fmt.Sprintf("%s %v", text, cause)
	}

	var fields strings.Builder

	for key, value := range entry.Data {
		if key != logrus.ErrorKey {
			fields.WriteString(" " + key + "=" + fmt.Sprint(value))
		}
	}

	text += fields.String()

	h.mu.Lock()
	defer h.mu.Unlock()

	h.records = append(h.records, text)

	return nil
}

func (h *journalHook) Levels() []logrus.Level { return logrus.AllLevels }

// journal — журнал пакета за время прогона.
var journal = &journalHook{}

func TestMain(m *testing.M) {
	logrus.AddHook(journal)

	os.Exit(m.Run())
}

// about возвращает записи, упомянувшие указанный идентификатор, одним текстом.
func (h *journalHook) about(identifier string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	var found []string

	for _, record := range h.records {
		if strings.Contains(record, identifier) {
			found = append(found, record)
		}
	}

	return strings.Join(found, "\n")
}

// all возвращает собранные записи целиком — для проверки отсутствий.
func (h *journalHook) all() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return strings.Join(h.records, "\n")
}

// TestJournalDescribesProcessingByIdentifiers проверяет события §19 этого объёма: обращения к клиентам с
// исходом и смены статусов опознаются по идентификаторам задачи и встречи.
func TestJournalDescribesProcessingByIdentifiers(t *testing.T) {
	t.Parallel()

	store := claimedStore(t)
	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})

	//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
	_ = pool.processTask(context.Background(), models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})

	records := journal.about(testTaskID)
	require.NotEmpty(t, records, "обработка обязана оставлять записи журнала")

	assert.Contains(t, records, eventSpeechCall)
	assert.Contains(t, records, eventLLMCall)
	assert.Contains(t, records, eventStatusChanged)
	assert.Contains(t, records, "meeting_id="+testMeetingID)
	assert.Contains(t, records, "provider="+speechProviderName)
	assert.Contains(t, records, "provider="+llmProviderName)
	assert.Contains(t, records, "to_status="+models.TaskCompleted)
}

// TestJournalHasNoAddressesOrContent проверяет требования к журналу обработки: внешнего адреса сервиса в
// нём нет (mock работает внутри процесса), как и байт принятого файла и текстов результатов.
func TestJournalHasNoAddressesOrContent(t *testing.T) {
	t.Parallel()

	store := claimedStore(t)
	pool := newTestPool(store, readyContent(), &fakeSpeech{traffic: &traffic{}}, &fakeLLM{traffic: &traffic{}})

	//nolint:errdiscarded // Исход проверяют по состоянию пула, а не по возврату этой обработки.
	_ = pool.processTask(context.Background(), models.ProcessingTask{ID: testTaskID, MeetingID: testMeetingID, Status: models.TaskProcessing})

	records := journal.all()
	for _, forbidden := range []string{"://", "audio-bytes", "planerka.mp3", "выжимка по", "расшифровка "} {
		assert.NotContains(t, records, forbidden, "журнал обработки не должен содержать этот текст")
	}
}
