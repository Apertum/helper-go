package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

// Интеграционные проверки выборок и действий над встречей: принадлежность, пределы выдачи, поиск по
// реальным текстам, каскад удаления, гонка удаления с обработкой и повтор задачи. Моки этих вещей не
// доказывают — драйвер отдаёт им ровно то, что в них подложили, а каскад, `ILIKE` и внешние ссылки
// живут в базе. Прогоны не вызывают t.Parallel: общая база одна, а схемы делятся через search_path.

// searchWord — искомое слово проверок поиска; failText — текст причины отказа, читаемый из ответов.
const (
	searchWord = "бюджет"
	failText   = "речевой клиент недоступен"
)

// relatedTables — таблицы, которые удаление встречи должно очистить вместе с ней (§11 intent.md).
var relatedTables = []string{"meetings", "meeting_contents", "processing_tasks", "task_status_events", "transcripts", "summaries"}

// TestQueriesListAndStatusOnRealDatabase проверяет на PostgreSQL, что список и состояние отдают строки
// только автора токена, порядок от новой встречи к старой, предел выдачи и выжимку там, где она уже
// получена (§7 intent.md).
func TestQueriesListAndStatusOnRealDatabase(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	owner := createUser(t, db, "helper_queries_owner")
	stranger := createUser(t, db, "helper_queries_stranger")
	meetings := NewMeetings(db)

	foreign, _ := mustIntake(t, ctx, meetings, stranger)

	type loaded struct {
		meeting models.Meeting
		task    models.ProcessingTask
	}

	mine := make([]loaded, 0, 3)

	for range 3 {
		meeting, task := mustIntake(t, ctx, meetings, owner)
		mine = append(mine, loaded{meeting, task})
	}

	newest, second := mine[2], mine[0]

	// Выжимка появляется только у последней встречи: список обязан показать её у одной строки и пустоту
	// у прочих.
	insertResult(t, db, "summaries", newest.meeting.ID, "обсудили сроки и бюджет")

	items, err := meetings.ListForUser(ctx, owner, 50)
	require.NoError(t, err)
	require.Len(t, items, 3, "список содержит только встречи автора")

	for _, item := range items {
		assert.NotEqual(t, foreign.ID, item.MeetingID, "чужая встреча не обязана появляться в списке")
		assert.NotEmpty(t, item.SourceName)
	}

	assert.Equal(t, newest.meeting.ID, items[0].MeetingID, "первой идёт ближайшая по дате создания встреча")
	assert.Equal(t, "обсудили сроки и бюджет", items[0].SummaryBody)
	assert.Equal(t, models.TaskCreated, items[0].Status)
	assert.Empty(t, items[1].SummaryBody, "пока выжимки нет, поле остаётся пустым")

	for i := 1; i < len(items); i++ {
		assert.False(t, items[i-1].CreatedAt.Before(items[i].CreatedAt), "порядок обязан быть от новой встречи к старой")
	}

	trimmed, err := meetings.ListForUser(ctx, owner, 2)
	require.NoError(t, err)
	require.Len(t, trimmed, 2, "предел выдачи обязан ограничить ответ")
	assert.Equal(t, []string{items[0].MeetingID, items[1].MeetingID},
		[]string{trimmed[0].MeetingID, trimmed[1].MeetingID}, "усечённый список обязан держать самые новые встречи")

	strangerItems, err := meetings.ListForUser(ctx, stranger, 50)
	require.NoError(t, err)
	require.Len(t, strangerItems, 1)
	assert.Equal(t, foreign.ID, strangerItems[0].MeetingID)

	fresh, err := meetings.StatusForUser(ctx, second.meeting.ID, owner)
	require.NoError(t, err)
	assert.Equal(t, models.TaskCreated, fresh.Status)
	assert.Empty(t, fresh.FailReason, "у незавершённой задачи причины отказа в ответе нет")
	assert.False(t, fresh.StatusChangedAt.Before(fresh.CreatedAt))

	failedAt := failTask(t, db, newest.task.ID)

	status, err := meetings.StatusForUser(ctx, newest.meeting.ID, owner)
	require.NoError(t, err)
	assert.Equal(t, models.TaskFailed, status.Status)
	assert.Equal(t, failText, status.FailReason)
	assert.False(t, status.StatusChangedAt.Before(failedAt), "дата перемены не может быть раньше отказа")

	foreignStatus, err := meetings.StatusForUser(ctx, newest.meeting.ID, stranger)
	require.ErrorIs(t, err, ErrMeetingNotFound)
	assert.Empty(t, foreignStatus.MeetingID)

	// Материалы различают отсутствие записи: у встречи, до которой обработка не дошла, их нет.
	pending, err := meetings.MaterialsForUser(ctx, second.meeting.ID, owner)
	require.NoError(t, err)
	assert.False(t, pending.HasTranscript())
	assert.False(t, pending.HasSummary())
	assert.True(t, pending.TranscribedAt.IsZero())

	done := completeMeeting(t, db, second.meeting.ID, second.task.ID, owner)
	assert.True(t, done.HasTranscript())
	assert.True(t, done.HasSummary())
	assert.Equal(t, models.TaskCompleted, done.Status)
	assert.False(t, done.TranscribedAt.IsZero())
}

// TestQueriesSearchOnRealDatabase проверяет поиск настоящими текстами: регистр не важен, подстановки
// значением не становятся, фрагмент обрезан по символам и взят из более показательного материала, чужие
// встречи в результат не попадают (§12 intent.md).
func TestQueriesSearchOnRealDatabase(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	owner := createUser(t, db, "helper_search_owner")
	stranger := createUser(t, db, "helper_search_stranger")
	meetings := NewMeetings(db)

	inTranscript, _ := mustIntake(t, ctx, meetings, owner)
	insertResult(t, db, "transcripts", inTranscript.ID, "Сначала обсудили сроки, а потом Бюджет отдела и риски.")

	inSummary, _ := mustIntake(t, ctx, meetings, owner)
	insertResult(t, db, "transcripts", inSummary.ID, "Обсудили очередь задач и релиз.")
	insertResult(t, db, "summaries", inSummary.ID, "Итоги: бюджет утверждён, срок — декабрь.")

	literalPercent, _ := mustIntake(t, ctx, meetings, owner)
	insertResult(t, db, "transcripts", literalPercent.ID, "Готовность теста составляет 100% от плана.")

	literalUnderscore, _ := mustIntake(t, ctx, meetings, owner)
	insertResult(t, db, "transcripts", literalUnderscore.ID, "План работ назван план_работы без пробелов.")

	long, _ := mustIntake(t, ctx, meetings, owner)
	insertResult(t, db, "transcripts", long.ID, strings.Repeat("абвгд ", 600)+" "+searchWord+" в самом конце длинной расшифровки")

	foreign, _ := mustIntake(t, ctx, meetings, stranger)
	insertResult(t, db, "transcripts", foreign.ID, "Чужой разговор о слове бюджет.")

	matches, err := meetings.SearchForUser(ctx, owner, searchWord, 50)
	require.NoError(t, err)

	found := map[string]models.MeetingMatch{}
	for _, match := range matches {
		found[match.MeetingID] = match
	}

	require.Len(t, matches, len(found), "встреча обязана упоминаться в результате один раз")
	require.Contains(t, found, inTranscript.ID, "совпадение в транскрипции обязано найтись")
	require.Contains(t, found, inSummary.ID, "совпадение только в выжимке обязано найтись ровно одной строкой")
	require.NotContains(t, found, foreign.ID, "чужая встреча в результат не входит")

	for _, match := range matches {
		assert.LessOrEqual(t, utf8.RuneCountInString(match.Excerpt), searchFragmentRunes,
			"фрагмент обязан обрезаться по символам")
		assert.True(t, utf8.ValidString(match.Excerpt), "фрагмент обязан резать по границе символа")
		assert.NotEmpty(t, match.Status)
		assert.False(t, match.CreatedAt.IsZero())
	}

	// Фрагмент берётся из выжимки, когда слово есть в ней, — она короче и показательнее.
	assert.Contains(t, found[inSummary.ID].Excerpt, "Итоги:")
	assert.Contains(t, found[inTranscript.ID].Excerpt, "Бюджет", "регистра совпадения не меняет найденный фрагмент")
	assert.Contains(t, found[long.ID].Excerpt, searchWord, "фрагмент обязан содержать самое вхождение")
	assert.Contains(t, found[long.ID].Excerpt, "…", "обрезанный слева фрагмент обязан быть помечен")

	upper, err := meetings.SearchForUser(ctx, owner, strings.ToUpper(searchWord), 50)
	require.NoError(t, err)
	assert.Len(t, upper, len(matches), "регистр запроса на результат не влияет")

	percent, err := meetings.SearchForUser(ctx, owner, "100%", 50)
	require.NoError(t, err)
	require.Len(t, percent, 1, "поиск по «100%» обязан искать этот текст буквально, а не все подряд")
	assert.Equal(t, literalPercent.ID, percent[0].MeetingID)

	underscore, err := meetings.SearchForUser(ctx, owner, "план_работы", 50)
	require.NoError(t, err)
	require.Len(t, underscore, 1)
	assert.Equal(t, literalUnderscore.ID, underscore[0].MeetingID)

	wildcard, err := meetings.SearchForUser(ctx, owner, "планXработы", 50)
	require.NoError(t, err)
	assert.Empty(t, wildcard, "подчёркивание не должно заменять любой символ")

	empty, err := meetings.SearchForUser(ctx, owner, "нет-такого-слова", 50)
	require.NoError(t, err, "пустой результат поиском не является ошибкой")
	assert.Empty(t, empty)

	limited, err := meetings.SearchForUser(ctx, owner, searchWord, 1)
	require.NoError(t, err)
	assert.Len(t, limited, 1, "предел выдачи обязан ограничить и поиск")
}

// TestQueriesDeleteRemovesEveryRelatedRow проверяет, что удаление убирает встречу со всеми связанными
// записями одним запросом (каскад обеспечивает схема), повторное удаление различимо, а чужая встреча не
// удаляется (§7, §11 intent.md).
func TestQueriesDeleteRemovesEveryRelatedRow(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	owner := createUser(t, db, "helper_delete_owner")
	stranger := createUser(t, db, "helper_delete_stranger")
	meetings := NewMeetings(db)

	kept, _ := mustIntake(t, ctx, meetings, owner)
	victim, victimTask := mustIntake(t, ctx, meetings, owner)

	completeMeeting(t, db, victim.ID, victimTask.ID, owner)

	before := countsOf(t, db)

	require.Equal(t, 2, before["meetings"])

	// Каскад проверяется по строкам именно этой встречи: до удаления они есть во всех связанных
	// таблицах, после — ни одной.
	events := relatedRows(t, db, "task_status_events", victimTask.ID)

	related := map[string]string{
		"meeting_contents": victim.ID, "processing_tasks": victim.ID, "transcripts": victim.ID,
		"summaries": victim.ID, "task_status_events": victimTask.ID,
	}

	deltas := map[string]int{"meetings": 1, "meeting_contents": 1, "processing_tasks": 1, "transcripts": 1, "summaries": 1}

	require.GreaterOrEqual(t, events, 4, "история завершённой обработки обязана быть полной")

	for table := range related {
		require.NotZero(t, relatedRows(t, db, table, related[table]), "проверка каскада требует заполненной таблицы %s", table)
	}

	deltas["task_status_events"] = events

	require.ErrorIs(t, meetings.DeleteForUser(ctx, victim.ID, stranger), ErrMeetingNotFound, "чужую встречу удалить нельзя")
	assert.Equal(t, before, countsOf(t, db), "отказ не должен изменить ни одной строки")

	require.NoError(t, meetings.DeleteForUser(ctx, victim.ID, owner))

	after := countsOf(t, db)

	assert.Equal(t, 1, after["meetings"])

	for table, delta := range deltas {
		assert.Equal(t, before[table]-delta, after[table], "из %s обязаны уйти только строки удалённой встречи", table)

		if id, owned := related[table]; owned {
			assert.Zero(t, relatedRows(t, db, table, id), "из %s обязана уйти строка удалённой встречи", table)
		}
	}

	require.ErrorIs(t, meetings.DeleteForUser(ctx, victim.ID, owner), ErrMeetingNotFound,
		"повторное удаление обязано быть различимым")

	items, err := meetings.ListForUser(ctx, owner, 50)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, kept.ID, items[0].MeetingID, "удалённая встреча не должна остаться в списке")

	_, err = meetings.StatusForUser(ctx, victim.ID, owner)
	require.ErrorIs(t, err, ErrMeetingNotFound)
}

// TestQueriesDeleteDuringProcessing проверяет разрешённую гонку (design D5): встречу в рабочих статусах
// удалять можно, а последующие попытки исполнителя не должны оставить записей о несуществующей встрече и
// не должны уронить процесс.
func TestQueriesDeleteDuringProcessing(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	owner := createUser(t, db, "helper_delete_race")
	meetings, tasks := NewMeetings(db), NewTasks(db)

	racing, racingTask := mustIntake(t, ctx, meetings, owner)

	claimed, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, racingTask.ID, claimed.ID, "в обработку должна попасть задача гонки")

	require.NoError(t, meetings.DeleteForUser(ctx, racing.ID, owner), "удаление из рабочего статуса разрешено")

	// Исполнитель узнаёт об уходе встречи на первом же обращении: строки задачи больше нет, поэтому
	// переход отдаёт различимое иное состояние, а запись результата отклоняется ссылкой базы.
	err = tasks.SaveTranscript(ctx, claimed.ID, racing.ID, "расшифровка после удаления", "mock")
	require.Error(t, err, "сохранение результата удалённой встречи обязано отклоняться")
	assertRejectedByStorage(t, err)

	err = tasks.MarkFailed(ctx, claimed.ID, "встреча удалена пользователем")
	assertRejectedByStorage(t, err)

	for _, table := range relatedTables {
		assert.Zero(t, countRowsWhere(t, db, table), "%s обязан остаться пустым после удаления гонки", table)
	}

	// Пул жив и продолжает обрабатывать другие встречи.
	next, nextTask := mustIntake(t, ctx, meetings, owner)

	claimedNext, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok, "после гонки очередь обязана отдавать следующую задачу")
	assert.Equal(t, nextTask.ID, claimedNext.ID)

	require.NoError(t, tasks.SaveTranscript(ctx, claimedNext.ID, next.ID, "расшифровка следующей встречи", "mock"))
}

// TestQueriesRetryReturnsFailedTaskToQueue проверяет повтор сбросом существующей задачи (design D4):
// очистка причины и запись истории одной транзакцией, отказ повтора чужой встречи и завершённой
// обработки, сквозной проход повторённой задачи с перезаписью материалов и однократность одновременных
// повторов.
func TestQueriesRetryReturnsFailedTaskToQueue(t *testing.T) {
	t.Parallel()

	dsn := testDSN(t)
	db := connect(t, dsn)

	ctx := context.Background()
	owner := createUser(t, db, "helper_retry_owner")
	stranger := createUser(t, db, "helper_retry_stranger")
	meetings, tasks := NewMeetings(db), NewTasks(db)

	meeting, task := mustIntake(t, ctx, meetings, owner)

	setTaskStatus(t, db, task.ID, models.TaskCreated, models.TaskProcessing)
	require.NoError(t, tasks.SaveTranscript(ctx, task.ID, meeting.ID, "расшифровка первой попытки", "mock"))
	require.NoError(t, tasks.MarkFailed(ctx, task.ID, "модель недоступна"))

	_, changed, err := tasks.RetryForMeeting(ctx, meeting.ID, stranger)
	require.NoError(t, err)
	assert.False(t, changed, "чужой встрече повтор недоступен")

	retried, changed, err := tasks.RetryForMeeting(ctx, meeting.ID, owner)
	require.NoError(t, err)
	require.True(t, changed, "задача из отказа обязана вернуться в очередь")
	assert.Equal(t, task.ID, retried.ID)
	assert.Equal(t, models.TaskCreated, retried.Status)

	var reason string

	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COALESCE(fail_reason, '') FROM processing_tasks WHERE id = $1", task.ID).Scan(&reason))
	assert.Empty(t, reason, "причина отказа обязана быть очищена")

	history := eventsOf(t, db, task.ID)
	last := history[len(history)-1]
	assert.Equal(t, models.TaskFailed, last.From)
	assert.Equal(t, models.TaskCreated, last.To)

	// Сквозной проход повторённой задачи теми же исполнителями: материалы перезаписываются, строк
	// результатов по-прежнему по одной на встречу.
	again, ok, err := tasks.ClaimNext(ctx)
	require.NoError(t, err)
	require.True(t, ok, "повторённая задача обязана вернуться в очередь")
	assert.Equal(t, task.ID, again.ID)

	require.NoError(t, tasks.SaveTranscript(ctx, again.ID, meeting.ID, "расшифровка второй попытки", "mock"))
	require.NoError(t, tasks.SaveSummary(ctx, again.ID, meeting.ID, "выжимка второй попытки", "mock"))
	require.NoError(t, tasks.Complete(ctx, again.ID))

	materials, err := meetings.MaterialsForUser(ctx, meeting.ID, owner)
	require.NoError(t, err)
	assert.Equal(t, "расшифровка второй попытки", materials.TranscriptBody)
	assert.Equal(t, "выжимка второй попытки", materials.SummaryBody)
	assert.Equal(t, 1, countRowsWhere(t, db, "transcripts"))
	assert.Equal(t, 1, countRowsWhere(t, db, "summaries"))

	_, changed, err = tasks.RetryForMeeting(ctx, meeting.ID, owner)
	require.NoError(t, err)
	assert.False(t, changed, "завершённую обработку повторять не требуется")
	assert.Equal(t, models.TaskCompleted, taskStatus(t, db, meeting.ID))

	// Два одновременных повтора: условие по статусу проверяется самой строкой задачи, поэтому успешен
	// ровно один.
	raced, racedTask := mustIntake(t, ctx, meetings, owner)

	failTask(t, db, racedTask.ID)

	assert.Equal(t, 1, retryTwice(t, ctx, tasks, raced.ID, owner), "успешный повтор обязан быть ровно один")
	assert.Equal(t, models.TaskCreated, taskStatus(t, db, raced.ID))
	assert.Equal(t, 2, countRowsWhere(t, db, "processing_tasks"), "повтор не заводит новой задачи")
}

// failTask переводит задачу встречи в отказ с сохранённой причиной и возвращает момент перемены статуса
// по часам базы.
func failTask(t *testing.T, db *sql.DB, taskID string) time.Time {
	t.Helper()

	setTaskStatus(t, db, taskID, models.TaskCreated, models.TaskProcessing)
	require.NoError(t, NewTasks(db).MarkFailed(context.Background(), taskID, failText))

	var failedAt time.Time

	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT updated_at FROM processing_tasks WHERE id = $1", taskID).Scan(&failedAt))

	return failedAt
}

// completeMeeting проводит задачу встречи до завершения с обоими материалами и возвращает прочитанные
// материалы — он же кормит проверку различения наличия записей.
func completeMeeting(t *testing.T, db *sql.DB, meetingID, taskID, userID string) models.MeetingMaterials {
	t.Helper()

	ctx := context.Background()
	tasks := NewTasks(db)

	setTaskStatus(t, db, taskID, models.TaskCreated, models.TaskProcessing)
	require.NoError(t, tasks.SaveTranscript(ctx, taskID, meetingID, "полная расшифровка встречи", "mock"))
	require.NoError(t, tasks.SaveSummary(ctx, taskID, meetingID, "выжимка встречи", "mock"))
	require.NoError(t, tasks.Complete(ctx, taskID))

	materials, err := NewMeetings(db).MaterialsForUser(ctx, meetingID, userID)
	require.NoError(t, err)

	return materials
}

// retryTwice запускает два повтора одновременно и возвращает число успешных.
func retryTwice(t *testing.T, ctx context.Context, tasks *Tasks, meetingID, userID string) int {
	t.Helper()

	start := make(chan struct{})
	results := make(chan bool, 2)
	wg := sync.WaitGroup{}

	for range 2 {
		wg.Go(func() {
			<-start

			_, changed, err := tasks.RetryForMeeting(ctx, meetingID, userID)
			results <- err == nil && changed
		})
	}

	close(start)
	wg.Wait()
	close(results)

	var successes int

	for changed := range results {
		if changed {
			successes++
		}
	}

	return successes
}

// taskStatus читает текущий статус задачи встречи.
func taskStatus(t *testing.T, db *sql.DB, meetingID string) string {
	t.Helper()

	var status string

	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT status FROM processing_tasks WHERE meeting_id = $1", meetingID).Scan(&status))

	return status
}

// insertResult записывает результат обработки напрямую: тесту нужен конкретный текст в конкретной
// таблице, а переходы статусов проверяются своими вызовами.
func insertResult(t *testing.T, db *sql.DB, table, meetingID, body string) {
	t.Helper()

	//nolint:gosec // G202: имя таблицы передаёт сам тест — оно берётся из кода, не из ввода.
	query := "INSERT INTO " + table + " (meeting_id, body, provider) VALUES ($1, $2, 'mock')"

	//nolint:queryargs // Имя таблицы передаёт код теста литералом, не ввод: подставляется идентификатор объекта.
	_, err := db.ExecContext(t.Context(), query, meetingID, body)
	require.NoErrorf(t, err, "запись результата в %s не удалась", table)
}

// countsOf читает число строк всех связанных таблиц одним набором чисел.
func countsOf(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()

	counts := make(map[string]int, len(relatedTables))
	for _, table := range relatedTables {
		counts[table] = countRowsWhere(t, db, table)
	}

	return counts
}

// relatedRows возвращает число строк таблицы, относящихся к указанной встрече или задаче.
func relatedRows(t *testing.T, db *sql.DB, table, id string) int {
	t.Helper()

	column := "meeting_id"
	if table == "task_status_events" {
		column = "task_id"
	}

	var count int

	//nolint:queryargs // Имя таблицы и столбца передаёт код теста литералом, не ввод: подставляется идентификатор объекта.
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table+" WHERE "+column+" = $1", id).Scan(&count))

	return count
}

// assertRejectedByStorage проверяет различимый отказ базы обращению исполнителя: ноль затронутых строк
// перехода либо нарушение внешней ссылки при записи результата. Оба случая штатны (design D5), а вот
// тихий успех означал бы строки о несуществующей встрече.
func assertRejectedByStorage(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)

	if errors.Is(err, ErrUnexpectedStatus) {
		return
	}

	if foreignKey, ok := errors.AsType[*pq.Error](err); ok {
		assert.Equal(t, "23503", string(foreignKey.Code), "ожидалось нарушение внешней ссылки")

		return
	}

	t.Fatalf("отказ обращения к базе оказался неразличим: %v", err)
}
