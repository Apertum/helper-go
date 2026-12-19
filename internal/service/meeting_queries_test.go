package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
	"helper-go/internal/repository"
)

const (
	queryUser     = "user-1"
	queryMeeting  = "meeting-1"
	queryTask     = "task-1"
	queryKeyword  = "бюджет"
	queryAnswer   = "на встрече обсудили бюджет отдела"
	queryQuestion = "что обсуждали по бюджету?"
)

// queryMoment — момент материалов встречи: дата сохранения обязана доехать до ответа.
var queryMoment = time.Date(2026, time.December, 2, 12, 0, 0, 0, time.UTC)

// errQueryStorage — отказ хранилища, не связанный с принадлежностью строки.
var errQueryStorage = errors.New("хранилище недоступно")

// meetingsStub — выборки встреч в памяти с журналом вызовов: по нему видно, обращался ли сервис к
// хранилищу при отклонённом валидацией запросе и в каком порядке читал состояния.
type meetingsStub struct {
	items     []models.MeetingListItem
	status    models.MeetingStatus
	materials models.MeetingMaterials
	matches   []models.MeetingMatch

	// missingMeeting — встреча «не найдена» во всех выборках: так проверяется неотличимость чужой.
	missingMeeting bool
	// statusAfterRetry — состояние, которое отдаётся после несостоявшегося повтора.
	statusAfterRetry models.MeetingStatus

	fail       error
	deleteFail error

	calls      []string
	seenUser   string
	seenLimits []int
	seenWord   string
}

func newMeetingsStub() *meetingsStub {
	return &meetingsStub{status: models.MeetingStatus{MeetingID: queryMeeting, Status: models.TaskCompleted}}
}

func (s *meetingsStub) ListForUser(_ context.Context, userID string, limit int) ([]models.MeetingListItem, error) {
	s.calls = append(s.calls, "list")
	s.seenUser = userID
	s.seenLimits = append(s.seenLimits, limit)

	if s.fail != nil {
		return nil, s.fail
	}

	return s.items, nil
}

func (s *meetingsStub) StatusForUser(_ context.Context, meetingID, userID string) (models.MeetingStatus, error) {
	s.calls = append(s.calls, "status")
	s.seenUser = userID

	if s.fail != nil {
		return models.MeetingStatus{}, s.fail
	}

	if s.missingMeeting {
		return models.MeetingStatus{}, fmt.Errorf("чтение: %w", repository.ErrMeetingNotFound)
	}

	if meetingID != queryMeeting {
		return models.MeetingStatus{}, fmt.Errorf("чтение: %w", repository.ErrMeetingNotFound)
	}

	if s.statusAfterRetry.Status != "" {
		return s.statusAfterRetry, nil
	}

	return s.status, nil
}

func (s *meetingsStub) MaterialsForUser(_ context.Context, meetingID, userID string) (models.MeetingMaterials, error) {
	s.calls = append(s.calls, "materials")
	s.seenUser = userID

	if s.fail != nil {
		return models.MeetingMaterials{}, s.fail
	}

	if s.missingMeeting || meetingID != queryMeeting {
		return models.MeetingMaterials{}, fmt.Errorf("чтение: %w", repository.ErrMeetingNotFound)
	}

	return s.materials, nil
}

func (s *meetingsStub) SearchForUser(_ context.Context, userID, keyword string, limit int) ([]models.MeetingMatch, error) {
	s.calls = append(s.calls, "search")
	s.seenUser = userID
	s.seenWord = keyword
	s.seenLimits = append(s.seenLimits, limit)

	if s.fail != nil {
		return nil, s.fail
	}

	return s.matches, nil
}

func (s *meetingsStub) DeleteForUser(_ context.Context, meetingID, userID string) error {
	s.calls = append(s.calls, "delete")
	s.seenUser = userID

	switch {
	case s.deleteFail != nil:
		return s.deleteFail
	case s.missingMeeting, meetingID != queryMeeting:
		return fmt.Errorf("удаление: %w", repository.ErrMeetingNotFound)
	default:
		return nil
	}
}

func (s *meetingsStub) count() int { return len(s.calls) }

// retryStub — очередь задач: отдаёт подменный исход перехода и помнит, сколько раз её звали.
type retryStub struct {
	task    models.ProcessingTask
	retried bool
	err     error

	calls    int
	seenUser string
}

func (s *retryStub) RetryForMeeting(_ context.Context, meetingID, userID string) (models.ProcessingTask, bool, error) {
	s.calls++
	s.seenUser = userID

	if s.err != nil {
		return models.ProcessingTask{}, false, s.err
	}

	if !s.retried {
		return models.ProcessingTask{}, false, nil
	}

	task := s.task
	task.MeetingID = meetingID

	return task, true, nil
}

// llmStub — текстовая модель: запоминает переданные текст и контекст, а когда задан режим ожидания —
// возвращается только отменой контекста, что и позволяет проверить его ограничение во времени.
type llmStub struct {
	answer string
	err    error

	waitForCancel bool

	calls        int
	summarize    int
	question     string
	contextText  string
	deadlineSeen time.Duration
	hasDeadline  bool
}

func (s *llmStub) Summarize(context.Context, string) (string, error) {
	s.summarize++

	return "", nil
}

func (s *llmStub) Answer(ctx context.Context, question, contextText string) (string, error) {
	s.calls++
	s.question = question
	s.contextText = contextText

	if deadline, ok := ctx.Deadline(); ok {
		s.hasDeadline = true
		s.deadlineSeen = time.Until(deadline).Truncate(time.Millisecond)
	}

	if s.waitForCancel {
		<-ctx.Done()

		return "", ctx.Err()
	}

	if s.err != nil {
		return "", s.err
	}

	return s.answer, nil
}

// newQueries собирает сервис над подменами; возвращаются все три, чтобы тест смотрел и на исход, и
// на порядок обращений.
func newQueries(stub *meetingsStub, tasks *retryStub, llm *llmStub) *MeetingQueries {
	return NewMeetingQueries(stub, stub, tasks, llm)
}

// TestMeetingQueriesListBoundsAndShape проверяет потолок выдачи и то, что пустой список остаётся
// перечислением: клиенту не нужно различать «нет встреч» и «сервис вернул null».
func TestMeetingQueriesListBoundsAndShape(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.items = []models.MeetingListItem{{MeetingID: queryMeeting, Status: models.TaskCompleted}}

	result, err := newQueries(stub, &retryStub{}, &llmStub{}).List(context.Background(), queryUser)

	require.NoError(t, err)
	assert.Equal(t, listLimit, result.Limit)
	assert.Equal(t, []string{"list"}, stub.calls)
	assert.Equal(t, queryUser, stub.seenUser, "владелец берётся из токена, а не из параметров запроса")
	assert.Equal(t, []int{listLimit}, stub.seenLimits)

	raw, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"meetings":[{`)

	empty := newMeetingsStub()

	result, err = newQueries(empty, &retryStub{}, &llmStub{}).List(context.Background(), queryUser)

	require.NoError(t, err)

	raw, err = json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"meetings":[]`, "пустой список обязан быть перечислением, а не null")
}

// TestMeetingQueriesListPropagatesStorageFailure проверяет, что отказ хранилища не выглядит пустым
// списком: иначе сбой базы выглядел бы как «встреч нет».
func TestMeetingQueriesListPropagatesStorageFailure(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.fail = errQueryStorage

	_, err := newQueries(stub, &retryStub{}, &llmStub{}).List(context.Background(), queryUser)

	require.ErrorIs(t, err, ErrInternal)
	require.ErrorIs(t, err, errQueryStorage)
}

// TestMeetingQueriesStatusSeparatesMissingMeeting проверяет одинаковый отказ для чужой и неизвестной
// встречи на уровне сервиса.
func TestMeetingQueriesStatusSeparatesMissingMeeting(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.missingMeeting = true

	_, err := newQueries(stub, &retryStub{}, &llmStub{}).Status(context.Background(), queryMeeting, queryUser)

	require.ErrorIs(t, err, ErrMeetingNotFound)
}

// TestMeetingQueriesStatusReportsStorageFailure отделяет сбой хранилища от отсутствия встречи.
func TestMeetingQueriesStatusReportsStorageFailure(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.fail = errQueryStorage

	_, err := newQueries(stub, &retryStub{}, &llmStub{}).Status(context.Background(), queryMeeting, queryUser)

	require.ErrorIs(t, err, ErrInternal)
	assert.NotErrorIs(t, err, ErrMeetingNotFound)
}

// TestMeetingQueriesTranscriptNeedsTranscript проверяет выдачу расшифровки и отказ до её появления:
// текст отказа называет текущий статус, иначе ответ нечего делать с ним.
func TestMeetingQueriesTranscriptNeedsTranscript(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		materials models.MeetingMaterials
		wantErr   error
		wantText  string
	}{
		{
			name:      "расшифровка есть",
			materials: models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskTranscribed, TranscriptBody: "полный текст", TranscriptProvider: "mock", TranscribedAt: queryMoment},
		},
		{
			name:      "обработка идёт",
			materials: models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskProcessing},
			wantErr:   ErrMaterialsNotReady, wantText: models.TaskProcessing,
		},
		{
			name:      "отказ до расшифровки",
			materials: models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskFailed},
			wantErr:   ErrMaterialsNotReady, wantText: models.TaskFailed,
		},
		{
			// Выжимка без транскрипции невозможна в конвейере, но выдавать её как транскрипцию нельзя.
			name:      "только выжимка",
			materials: models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskCompleted, SummaryBody: "кратко"},
			wantErr:   ErrMaterialsNotReady, wantText: models.TaskCompleted,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stub := newMeetingsStub()
			stub.materials = test.materials

			transcript, err := newQueries(stub, &retryStub{}, &llmStub{}).Transcript(context.Background(), queryMeeting, queryUser)

			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				assert.Contains(t, err.Error(), test.wantText)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, "полный текст", transcript.Transcript)
			assert.Equal(t, "mock", transcript.Provider)
			assert.Equal(t, queryMoment, transcript.CreatedAt)
			assert.Equal(t, []string{"materials"}, stub.calls)
		})
	}
}

// TestMeetingQueriesTranscriptSeparatesMissingMeeting: чужая встреча — «не найдено», а не «материалов
// нет»: второй ответ раскрыл бы существование встречи.
func TestMeetingQueriesTranscriptSeparatesMissingMeeting(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.missingMeeting = true

	_, err := newQueries(stub, &retryStub{}, &llmStub{}).Transcript(context.Background(), queryMeeting, queryUser)

	require.ErrorIs(t, err, ErrMeetingNotFound)
	assert.NotErrorIs(t, err, ErrMaterialsNotReady)
}

// TestMeetingQueriesFindRejectsMalformedKeyword проверяет границы ключевого слова до обращения к
// хранилищу: пробельное значение дало бы сопоставление со всеми материалами подряд.
func TestMeetingQueriesFindRejectsMalformedKeyword(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		keyword string
	}{
		{name: "пустое", keyword: ""},
		{name: "пробелы", keyword: "   \t\n "},
		{name: "длиннее предела", keyword: strings.Repeat("а", keywordMaxLen+1)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stub := newMeetingsStub()

			_, err := newQueries(stub, &retryStub{}, &llmStub{}).Find(context.Background(), queryUser, test.keyword)

			require.ErrorIs(t, err, ErrInvalidKeyword)
			assert.Zero(t, stub.count(), "с некорректным ключевым словом к хранилищу обращаться нельзя")
		})
	}
}

// TestMeetingQueriesFindPassesTrimmedKeywordWithinLimit проверяет, что значение уходит обрезанным, а
// потолок выдачи — константой сервиса.
func TestMeetingQueriesFindPassesTrimmedKeywordWithinLimit(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.matches = []models.MeetingMatch{{MeetingID: queryMeeting, Status: models.TaskCompleted, Excerpt: "…обсудили бюджет…"}}

	result, err := newQueries(stub, &retryStub{}, &llmStub{}).Find(context.Background(), queryUser, "  "+queryKeyword+"  ")

	require.NoError(t, err)
	assert.Equal(t, queryKeyword, stub.seenWord)
	assert.Equal(t, []int{searchLimit}, stub.seenLimits)
	assert.Equal(t, searchLimit, result.Limit)
	require.Len(t, result.Matches, 1)

	raw, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"matches":[{`)
}

// TestMeetingQueriesFindEmptyResultIsValid проверяет, что отсутствие совпадений — успешный ответ с
// пустым перечнем.
func TestMeetingQueriesFindEmptyResultIsValid(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()

	result, err := newQueries(stub, &retryStub{}, &llmStub{}).Find(context.Background(), queryUser, queryKeyword)

	require.NoError(t, err)

	raw, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"matches":[]`)
}

// TestMeetingQueriesDelete проверяет успех и различимое «не найдено»: отдельных удалений связанных
// таблиц ниже уровня сервиса нет, поэтому здесь важна неотличимость чужой встречи от отсутствующей.
func TestMeetingQueriesDelete(t *testing.T) {
	t.Parallel()

	owner := newMeetingsStub()

	require.NoError(t, newQueries(owner, &retryStub{}, &llmStub{}).Delete(context.Background(), queryMeeting, queryUser))
	assert.Equal(t, []string{"delete"}, owner.calls)

	foreign := newMeetingsStub()
	foreign.missingMeeting = true

	err := newQueries(foreign, &retryStub{}, &llmStub{}).Delete(context.Background(), queryMeeting, queryUser)
	require.ErrorIs(t, err, ErrMeetingNotFound)

	broken := newMeetingsStub()
	broken.deleteFail = errQueryStorage

	err = newQueries(broken, &retryStub{}, &llmStub{}).Delete(context.Background(), queryMeeting, queryUser)
	require.ErrorIs(t, err, ErrInternal)
	assert.NotErrorIs(t, err, ErrMeetingNotFound)
}

// TestMeetingQueriesRetryFromFailed проверяет успех: статус ответа — «created», состояние встречи при
// этом не перечитывается, повтор уже состоялся.
func TestMeetingQueriesRetryFromFailed(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	tasks := &retryStub{retried: true, task: models.ProcessingTask{ID: queryTask, Status: models.TaskCreated}}

	result, err := newQueries(stub, tasks, &llmStub{}).Retry(context.Background(), queryMeeting, queryUser)

	require.NoError(t, err)
	assert.Equal(t, MeetingRetry{MeetingID: queryMeeting, TaskID: queryTask, Status: models.TaskCreated}, result)
	assert.Equal(t, 1, tasks.calls)
	assert.Equal(t, queryUser, tasks.seenUser, "повтор разрешён только от имени автора токена")
	assert.Empty(t, stub.calls, "при удачном повторе состояние перечитывать не нужно")
}

// TestMeetingQueriesRetryRefusesOtherStates проверяет отказ с текущим статусом и порядок обращений:
// сначала попытка перехода, только потом чтение состояния — сама попытка условия по статусу не меняет.
func TestMeetingQueriesRetryRefusesOtherStates(t *testing.T) {
	t.Parallel()

	for _, status := range []string{models.TaskCompleted, models.TaskProcessing, models.TaskCreated} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()

			stub := newMeetingsStub()
			stub.statusAfterRetry = models.MeetingStatus{MeetingID: queryMeeting, Status: status}
			tasks := &retryStub{}

			result, err := newQueries(stub, tasks, &llmStub{}).Retry(context.Background(), queryMeeting, queryUser)

			require.ErrorIs(t, err, ErrRetryNotNeeded)
			assert.Contains(t, err.Error(), status)
			assert.Empty(t, result.TaskID)
			assert.Equal(t, []string{"status"}, stub.calls, "отказ не меняет статус: чтение следует за неудавшимся переходом")
		})
	}
}

// TestMeetingQueriesRetrySeparatesMissingMeeting: удаление встречи между запросами даёт «не найдено»,
// а не «повтор не требуется».
func TestMeetingQueriesRetrySeparatesMissingMeeting(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.missingMeeting = true

	_, err := newQueries(stub, &retryStub{}, &llmStub{}).Retry(context.Background(), queryMeeting, queryUser)

	require.ErrorIs(t, err, ErrMeetingNotFound)
	assert.NotErrorIs(t, err, ErrRetryNotNeeded)
}

// TestMeetingQueriesRetryPropagatesStorageFailure проверяет, что отказ очереди не маскируется под
// «повтор не требуется»: иначе клиент не понял бы, что повтор стоит попробовать снова.
func TestMeetingQueriesRetryPropagatesStorageFailure(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	tasks := &retryStub{err: errQueryStorage}

	_, err := newQueries(stub, tasks, &llmStub{}).Retry(context.Background(), queryMeeting, queryUser)

	require.ErrorIs(t, err, ErrInternal)
	require.ErrorIs(t, err, errQueryStorage)
	assert.Empty(t, stub.calls)
}

// TestMeetingQueriesQuestionChoosesContext проверяет материал ответа: выжимка важнее, при её
// отсутствии спрашивается транскрипция, а без обоих материалов обращения к модели не происходит.
func TestMeetingQueriesQuestionChoosesContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		materials   models.MeetingMaterials
		wantContext string
		wantErr     error
		wantStatus  string
	}{
		{
			name: "выжимка и транскрипция",
			materials: models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskCompleted,
				TranscriptBody: "полный текст", SummaryBody: "кратко"},
			wantContext: "кратко",
		},
		{
			name:        "только транскрипция",
			materials:   models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskTranscribed, TranscriptBody: "полный текст"},
			wantContext: "полный текст",
		},
		{
			name:       "материалов нет",
			materials:  models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskProcessing},
			wantErr:    ErrMaterialsNotReady,
			wantStatus: models.TaskProcessing,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stub := newMeetingsStub()
			stub.materials = test.materials
			llm := &llmStub{answer: queryAnswer}

			answer, err := newQueries(stub, &retryStub{}, llm).Question(context.Background(), queryMeeting, queryUser, queryQuestion)

			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				assert.Contains(t, err.Error(), test.wantStatus)
				assert.Zero(t, llm.calls, "без материала модель спрашивать нельзя")

				return
			}

			require.NoError(t, err)
			assert.Equal(t, MeetingAnswer{MeetingID: queryMeeting, Answer: queryAnswer}, answer)
			assert.Equal(t, test.wantContext, llm.contextText)
			assert.Equal(t, queryQuestion, llm.question)
			assert.Zero(t, llm.summarize, "выжимка берётся из сохранённой, а не пересчитывается")
		})
	}
}

// TestMeetingQueriesQuestionRejectsMalformedQuestion проверяет форму вопроса до хранилища и модели.
func TestMeetingQueriesQuestionRejectsMalformedQuestion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		question string
	}{
		{name: "пустой", question: ""},
		{name: "пробелы", question: " \t "},
		{name: "длиннее предела", question: strings.Repeat("ы", questionMaxLen+1)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stub := newMeetingsStub()
			llm := &llmStub{}

			_, err := newQueries(stub, &retryStub{}, llm).Question(context.Background(), queryMeeting, queryUser, test.question)

			require.ErrorIs(t, err, ErrInvalidQuestion)
			assert.Empty(t, stub.calls)
			assert.Zero(t, llm.calls)
		})
	}
}

// TestMeetingQueriesQuestionSeparatesMissingMeeting проверяет вопрос к чужой встрече: «не найдено» и
// ни одного обращения к модели.
func TestMeetingQueriesQuestionSeparatesMissingMeeting(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.missingMeeting = true
	llm := &llmStub{}

	_, err := newQueries(stub, &retryStub{}, llm).Question(context.Background(), queryMeeting, queryUser, queryQuestion)

	require.ErrorIs(t, err, ErrMeetingNotFound)
	assert.Zero(t, llm.calls)
}

// TestMeetingQueriesQuestionLimitsCallTime проверяет, что обращение к модели уходит ограниченным по
// времени значением questionTimeout, а отказ модели становится различимой внутренней ошибкой.
func TestMeetingQueriesQuestionLimitsCallTime(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.materials = models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskCompleted, SummaryBody: "кратко"}
	llm := &llmStub{err: errors.New("модель недоступна")}

	_, err := newQueries(stub, &retryStub{}, llm).Question(context.Background(), queryMeeting, queryUser, queryQuestion)

	require.ErrorIs(t, err, ErrInternal)
	require.True(t, llm.hasDeadline, "обращение к модели обязано быть ограничено временем")
	assert.Positive(t, llm.deadlineSeen.Milliseconds())
	assert.LessOrEqual(t, llm.deadlineSeen.Milliseconds(), questionTimeout.Milliseconds())
}

// TestMeetingQueriesQuestionAbandonsSlowAnswer проверяет превышение времени: обращение прекращается
// вместе с контекстом, а клиент получает внутреннюю ошибку, а не зависший ответ.
func TestMeetingQueriesQuestionAbandonsSlowAnswer(t *testing.T) {
	t.Parallel()

	stub := newMeetingsStub()
	stub.materials = models.MeetingMaterials{MeetingID: queryMeeting, Status: models.TaskCompleted, SummaryBody: "кратко"}
	llm := &llmStub{waitForCancel: true}

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	t.Cleanup(cancel)

	_, err := newQueries(stub, &retryStub{}, llm).Question(ctx, queryMeeting, queryUser, queryQuestion)

	require.ErrorIs(t, err, ErrInternal)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
