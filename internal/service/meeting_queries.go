package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"helper-go/internal/models"
	"helper-go/internal/repository"
)

// Границы выборок и действий над встречей (design D7). Настройками они не меняются: потолок выдачи
// защищает память процесса, а ответы списка и поиска содержат поле `limit` с этим же значением, чтобы
// потребитель отличил «встреч ровно столько» от «показаны первые».
const (
	listLimit       = 50
	searchLimit     = 50
	keywordMaxLen   = 128
	questionMaxLen  = 2000
	questionTimeout = 30 * time.Second
)

// Ошибки выборок и действий над встречей. Отличаются через errors.Is; обработка в HTTP-слое опирается
// именно на них, а не на тексты причин хранилища.
var (
	// ErrMeetingNotFound — чужая встреча и никогда не создававшаяся: одним значением, чтобы по ответу
	// нельзя было узнать о чужих данных.
	ErrMeetingNotFound   = errors.New("встреча не найдена")
	ErrMaterialsNotReady = errors.New("материалы встречи ещё не готовы")
	ErrRetryNotNeeded    = errors.New("повтор обработки не требуется")
	ErrInvalidKeyword    = errors.New("ключевое слово не соответствует правилам")
	ErrInvalidQuestion   = errors.New("вопрос не соответствует правилам")
)

// MeetingReader — то, что выборкам нужно от хранилища встреч. Реализация — repository.Meetings;
// фильтра по владельцу в этих методах нет только потому, что он встроен в сами запросы: отдельного
// чтения «по идентификатору вообще» пакет репозиториев не предоставляет.
type MeetingReader interface {
	ListForUser(ctx context.Context, userID string, limit int) ([]models.MeetingListItem, error)
	StatusForUser(ctx context.Context, meetingID, userID string) (models.MeetingStatus, error)
	MaterialsForUser(ctx context.Context, meetingID, userID string) (models.MeetingMaterials, error)
	SearchForUser(ctx context.Context, userID, keyword string, limit int) ([]models.MeetingMatch, error)
}

// MeetingDeleter — то, что удалению встречи нужно от хранилища.
type MeetingDeleter interface {
	DeleteForUser(ctx context.Context, meetingID, userID string) error
}

// TaskRetryer — то, что повтору обработки нужно от очереди задач. Второй возврат различает «повтор
// выполнен» и «переход не состоялся»: отсутствие перехода — штатный исход, а не отказ хранилища.
type TaskRetryer interface {
	RetryForMeeting(ctx context.Context, meetingID, userID string) (models.ProcessingTask, bool, error)
}

// Ответы выборок собираются здесь: строка списка — срез трёх таблиц, а признак усечения обязан ехать
// рядом со строками, иначе клиент будет додумывать его сам.

// MeetingList — ответ списка встреч: строки и применённый предел выдачи.
type MeetingList struct {
	Meetings []models.MeetingListItem `json:"meetings"`
	Limit    int                      `json:"limit"`
}

// MeetingMatches — ответ поиска: найденные встречи и применённый предел выдачи.
type MeetingMatches struct {
	Matches []models.MeetingMatch `json:"matches"`
	Limit   int                   `json:"limit"`
}

// MeetingTranscript — ответ выдачи транскрипции: текст, реализация клиента, получившая его, и момент
// сохранения (§7 intent.md). Порядок полей задан раскладкой (fieldalignment), а не логикой ответа.
type MeetingTranscript struct {
	MeetingID  string    `json:"meeting_id"`
	CreatedAt  time.Time `json:"created_at"`
	Transcript string    `json:"transcript"`
	Provider   string    `json:"provider"`
}

// MeetingRetry — ответ повтора обработки: идентификаторы и статус задачи после сброса.
type MeetingRetry struct {
	MeetingID string `json:"meeting_id"`
	TaskID    string `json:"task_id"`
	Status    string `json:"status"`
}

// MeetingAnswer — ответ на вопрос о встрече. Ни вопрос, ни ответ не сохраняются (design D6).
type MeetingAnswer struct {
	MeetingID string `json:"meeting_id"`
	Answer    string `json:"answer"`
}

// MeetingQueries — выборки и действия над уже сохранёнными встречами (§7 intent.md).
type MeetingQueries struct {
	meetings MeetingReader
	deleter  MeetingDeleter
	tasks    TaskRetryer
	llm      LLMClient
}

// NewMeetingQueries собирает сервис над хранилищем встреч, очередью задач и текстовой моделью.
// Чтение и удаление встреч — один и тот же слой репозиториев, но описаны двумя интерфейсами: правила
// выбора строк у них разные, и меняться они могут независимо.
func NewMeetingQueries(meetings MeetingReader, deleter MeetingDeleter, tasks TaskRetryer, llm LLMClient) *MeetingQueries {
	return &MeetingQueries{meetings: meetings, deleter: deleter, tasks: tasks, llm: llm}
}

// List читает встречи автора токена от новой к старой, не больше listLimit штук. Отсутствие встреч —
// обычное состояние нового пользователя, поэтому перечисление в ответе есть всегда.
func (q *MeetingQueries) List(ctx context.Context, userID string) (MeetingList, error) {
	items, err := q.meetings.ListForUser(ctx, userID, listLimit)
	if err != nil {
		return MeetingList{}, meetingStorageError("чтение списка встреч", err)
	}

	if items == nil {
		items = []models.MeetingListItem{}
	}

	return MeetingList{Meetings: items, Limit: listLimit}, nil
}

// Status читает состояние обработки встречи: статус, обе даты и причину отказа, если он был.
func (q *MeetingQueries) Status(ctx context.Context, meetingID, userID string) (models.MeetingStatus, error) {
	status, err := q.meetings.StatusForUser(ctx, meetingID, userID)
	if err != nil {
		return models.MeetingStatus{}, meetingStorageError("чтение состояния встречи", err)
	}

	return status, nil
}

// Transcript выдаёт сохранённую расшифровку. Пока её нет — обработка не началась, идёт или оборвалась
// раньше этого шага — отказ называет текущий статус: «материалов нет» без него бесполезен клиенту,
// который ждёт готовности.
func (q *MeetingQueries) Transcript(ctx context.Context, meetingID, userID string) (MeetingTranscript, error) {
	materials, err := q.meetings.MaterialsForUser(ctx, meetingID, userID)
	if err != nil {
		return MeetingTranscript{}, meetingStorageError("чтение материалов встречи", err)
	}

	if !materials.HasTranscript() {
		return MeetingTranscript{}, fmt.Errorf("%w: статус обработки — %s", ErrMaterialsNotReady, materials.Status)
	}

	return MeetingTranscript{
		MeetingID:  materials.MeetingID,
		Transcript: materials.TranscriptBody,
		Provider:   materials.TranscriptProvider,
		CreatedAt:  materials.TranscribedAt,
	}, nil
}

// Find ищет слово в материалах встреч автора токена. Границы проверяются до обращения к хранилищу:
// пустое или пробельное ключевое слово означало бы сопоставление со всем подряд.
func (q *MeetingQueries) Find(ctx context.Context, userID, keyword string) (MeetingMatches, error) {
	word := strings.TrimSpace(keyword)

	switch {
	case word == "":
		return MeetingMatches{}, fmt.Errorf("%w: ключевое слово пусто", ErrInvalidKeyword)
	case utf8.RuneCountInString(word) > keywordMaxLen:
		return MeetingMatches{}, fmt.Errorf("%w: нужно не более %d символов, передано %d",
			ErrInvalidKeyword, keywordMaxLen, utf8.RuneCountInString(word))
	}

	matches, err := q.meetings.SearchForUser(ctx, userID, word, searchLimit)
	if err != nil {
		return MeetingMatches{}, meetingStorageError("поиск встреч", err)
	}

	if matches == nil {
		matches = []models.MeetingMatch{}
	}

	return MeetingMatches{Matches: matches, Limit: searchLimit}, nil
}

// Delete удаляет встречу вместе со всеми её связанными записями — каскад обеспечивает схема (§11).
func (q *MeetingQueries) Delete(ctx context.Context, meetingID, userID string) error {
	if err := q.deleter.DeleteForUser(ctx, meetingID, userID); err != nil {
		return meetingStorageError("удаление встречи", err)
	}

	return nil
}

// Retry возвращает завершённую ошибкой обработку в очередь. Сам переход выполняет слой репозиториев
// условием по статусу; здесь разбирается причина отказа: ни строки задачи, ни текущего состояния нет →
// «не найдено», состояние другое → «перезапуск не требуется» с этим состоянием.
func (q *MeetingQueries) Retry(ctx context.Context, meetingID, userID string) (MeetingRetry, error) {
	task, retried, err := q.tasks.RetryForMeeting(ctx, meetingID, userID)
	if err != nil {
		return MeetingRetry{}, fmt.Errorf("%w: повтор задачи встречи: %w", ErrInternal, err)
	}

	if retried {
		return MeetingRetry{MeetingID: meetingID, TaskID: task.ID, Status: models.TaskCreated}, nil
	}

	status, err := q.meetings.StatusForUser(ctx, meetingID, userID)
	if err != nil {
		return MeetingRetry{}, meetingStorageError("чтение состояния встречи", err)
	}

	return MeetingRetry{}, fmt.Errorf("%w: текущий статус — %s", ErrRetryNotNeeded, status.Status)
}

// Question отвечает на вопрос по сохранённым материалам встречи: сначала выжимка, при её отсутствии —
// транскрипция. Форма вопроса проверяется до обращения и к хранилищу, и к модели; обращения к модели
// ограничены временем меньшим, чем срок записи ответа сервером, чтобы отказ был сформулирован
// приложением, а не оборванным соединением (design D6).
func (q *MeetingQueries) Question(ctx context.Context, meetingID, userID, question string) (MeetingAnswer, error) {
	text := strings.TrimSpace(question)

	switch {
	case text == "":
		return MeetingAnswer{}, fmt.Errorf("%w: вопрос пуст", ErrInvalidQuestion)
	case utf8.RuneCountInString(text) > questionMaxLen:
		return MeetingAnswer{}, fmt.Errorf("%w: нужно не более %d символов, передано %d",
			ErrInvalidQuestion, questionMaxLen, utf8.RuneCountInString(text))
	}

	materials, err := q.meetings.MaterialsForUser(ctx, meetingID, userID)
	if err != nil {
		return MeetingAnswer{}, meetingStorageError("чтение материалов встречи", err)
	}

	contextText := materials.AnswerContext()
	if contextText == "" {
		return MeetingAnswer{}, fmt.Errorf("%w: статус обработки — %s", ErrMaterialsNotReady, materials.Status)
	}

	callCtx, cancel := context.WithTimeout(ctx, questionTimeout)
	defer cancel()

	answer, err := q.llm.Answer(callCtx, text, contextText)
	if err != nil {
		return MeetingAnswer{}, fmt.Errorf("%w: ответ модели по встрече: %w", ErrInternal, err)
	}

	return MeetingAnswer{MeetingID: meetingID, Answer: answer}, nil
}

// meetingStorageError сворачивает отказ хранилища: отсутствие строки остаётся «не найдено», всё
// остальное становится внутренней ошибкой, а причина хранилива теряется в её тексте намеренно —
// наружу она уходит в журнале, а не в ответе.
func meetingStorageError(operation string, err error) error {
	if errors.Is(err, repository.ErrMeetingNotFound) {
		return fmt.Errorf("%s: %w", operation, ErrMeetingNotFound)
	}

	return fmt.Errorf("%w: %s: %w", ErrInternal, operation, err)
}
