package handler

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"
)

// Записи журнала собираются хуком, который ставится один раз до начала тестов. Менять вывод общего
// журналира внутри теста — гонка при `-race` и параллельных тестах; хук к моменту первого запроса уже
// установлен и только читает запись.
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

// journal — журнал всего пакета за время прогона.
var journal = &journalHook{}

func TestMain(m *testing.M) {
	logrus.AddHook(journal)

	os.Exit(m.Run())
}

// entries возвращает записи, помеченные указанной операцией, одним текстом. Пустой результат сам по
// себе ошибка теста: проверка «в журнале нет секрета» не должна проходить молча.
func (h *journalHook) entries(operation string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	var found []string

	for _, record := range h.records {
		if strings.Contains(record, "operation="+operation) {
			found = append(found, record)
		}
	}

	return strings.Join(found, "\n")
}
