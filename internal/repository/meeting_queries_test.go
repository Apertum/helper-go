package repository

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/models"
)

// searchKeyword — искомое слово юнитов; вместе с wildcardKeyword показывает, что подстановки уходят в
// базу экранированными.
const (
	searchKeyword   = "бюджет"
	wildcardKeyword = `100%`
)

// newQueriesMock подставляет мокированное соединение для выборок результатов обработки.
func newQueriesMock(t *testing.T) (*Meetings, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return NewMeetings(db), mock
}

// listRows — форма строки списка встреч: идентификатор, имя файла, дата, статус и выжимка.
func listRows(rows ...models.MeetingListItem) *sqlmock.Rows {
	out := sqlmock.NewRows([]string{"id", "source_name", "created_at", "status", "summary"})
	for _, row := range rows {
		out.AddRow(row.MeetingID, row.SourceName, row.CreatedAt, row.Status, row.SummaryBody)
	}

	return out
}

// TestQueriesFilterOwnerInsideSQL проверяет главное правило доступа: фильтр по владельцу встроен в
// каждый запрос выборки, поэтому варианта прочитать чужую встречу в пакете нет.
func TestQueriesFilterOwnerInsideSQL(t *testing.T) {
	t.Parallel()

	queries := map[string]string{
		"список":    listMeetingsSQL,
		"состояние": statusByUserSQL,
		"материалы": materialsByUserSQL,
		"поиск":     searchMeetingsSQL,
		"удаление":  deleteMeetingSQL,
		"повтор":    retryTaskSQL,
	}

	for name, query := range queries {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Contains(t, query, "user_id = $", "запрос «%s» обязан отбирать строки по владельцу", name)
		})
	}
}

// TestListForUserReadsOwnMeetings проверяет чтение списка с текущим статусом и выжимкой и предел
// выдачи параметром, а не подстановкой в текст запроса.
func TestListForUserReadsOwnMeetings(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	first := models.MeetingListItem{MeetingID: testID, SourceName: testSourceName, CreatedAt: testMoment, Status: models.TaskCompleted, SummaryBody: "выжимка"}
	second := models.MeetingListItem{MeetingID: taskTestID, SourceName: "brief.txt", CreatedAt: testMoment, Status: models.TaskProcessing}

	mock.ExpectQuery(regexp.QuoteMeta(listMeetingsSQL)).WithArgs(testUserID, 50).
		WillReturnRows(listRows(first, second))

	items, err := repo.ListForUser(context.Background(), testUserID, 50)

	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Equal(t, models.TaskCompleted, items[0].Status)
	assert.Equal(t, "выжимка", items[0].SummaryBody)
	assert.Empty(t, items[1].SummaryBody, "пока выжимки нет, поле остаётся пустым")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestListForUserEmptyIsNotError проверяет, что у нового пользователя пустой список — обычная выборка.
func TestListForUserEmptyIsNotError(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(listMeetingsSQL)).WithArgs(testUserID, 50).WillReturnRows(listRows())

	items, err := repo.ListForUser(context.Background(), testUserID, 50)

	require.NoError(t, err)
	assert.Empty(t, items)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestListForUserPropagatesFailure проверяет различимый отказ базы: его нельзя выдать за пустой список.
func TestListForUserPropagatesFailure(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(listMeetingsSQL)).WithArgs(testUserID, 50).WillReturnError(errBroken)

	items, err := repo.ListForUser(context.Background(), testUserID, 50)

	assert.Empty(t, items)
	require.ErrorIs(t, err, errBroken)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestStatusForUserReadsFailureReason проверяет поля состояния (§7 intent.md): статус, обе даты и
// причину отказа из колонки, которая у незавершённой задачи остаётся NULL.
func TestStatusForUserReadsFailureReason(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	rows := sqlmock.NewRows([]string{"id", "status", "created_at", "updated_at", "fail_reason"}).
		AddRow(testID, models.TaskFailed, testMoment, testMoment.Add(time.Minute), "речевой клиент недоступен")
	mock.ExpectQuery(regexp.QuoteMeta(statusByUserSQL)).WithArgs(testID, testUserID).WillReturnRows(rows)

	status, err := repo.StatusForUser(context.Background(), testID, testUserID)

	require.NoError(t, err)
	assert.Equal(t, models.TaskFailed, status.Status)
	assert.Equal(t, "речевой клиент недоступен", status.FailReason)
	assert.True(t, status.StatusChangedAt.After(status.CreatedAt))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestStatusForUserSeparatesNotFound проверяет одинаковый отказ для чужой и неизвестной встречи.
func TestStatusForUserSeparatesNotFound(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(statusByUserSQL)).WithArgs(testID, testUserID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "status", "created_at", "updated_at", "fail_reason"}))

	status, err := repo.StatusForUser(context.Background(), testID, testUserID)

	assert.Empty(t, status.MeetingID)
	require.ErrorIs(t, err, ErrMeetingNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMaterialsForUserReadsResults проверяет чтение материалов вместе со статусом: транскрипция с
// провайдером и моментом сохранения плюс выжимка.
func TestMaterialsForUserReadsResults(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	rows := sqlmock.NewRows([]string{"id", "status", "body", "provider", "created_at", "summary"}).
		AddRow(testID, models.TaskCompleted, "полный текст", "mock", testMoment, "выжимка")
	mock.ExpectQuery(regexp.QuoteMeta(materialsByUserSQL)).WithArgs(testID, testUserID).WillReturnRows(rows)

	materials, err := repo.MaterialsForUser(context.Background(), testID, testUserID)

	require.NoError(t, err)
	assert.Equal(t, "полный текст", materials.TranscriptBody)
	assert.Equal(t, "mock", materials.TranscriptProvider)
	assert.Equal(t, testMoment, materials.TranscribedAt)
	assert.Equal(t, "выжимка", materials.AnswerContext())
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMaterialsForUserToleratesMissingResults проверяет встречу, до которой обработка не дошла:
// запрос сворачивает отсутствующие записи в пустые строки (`COALESCE`), а момент сохранения остаётся
// NULL — решение о готовности материалов принимает сервис.
func TestMaterialsForUserToleratesMissingResults(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	rows := sqlmock.NewRows([]string{"id", "status", "body", "provider", "created_at", "summary"}).
		AddRow(testID, models.TaskProcessing, "", "", nil, "")
	mock.ExpectQuery(regexp.QuoteMeta(materialsByUserSQL)).WithArgs(testID, testUserID).WillReturnRows(rows)

	materials, err := repo.MaterialsForUser(context.Background(), testID, testUserID)

	require.NoError(t, err)
	assert.False(t, materials.HasTranscript())
	assert.False(t, materials.HasSummary())
	assert.True(t, materials.TranscribedAt.IsZero())
	assert.Empty(t, materials.AnswerContext())
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSearchForUserEscapesWildcards проверяет, что подстановки значения не становятся средствами
// сопоставления: в шаблон уходит экранированное слово, а позиция ищет значение буквально.
func TestSearchForUserEscapesWildcards(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	rows := sqlmock.NewRows([]string{"meeting_id", "created_at", "status", "excerpt"}).
		AddRow(testID, testMoment, models.TaskCompleted, "…обсудили бюджет отдела…")
	mock.ExpectQuery(regexp.QuoteMeta(searchMeetingsSQL)).
		WithArgs(testUserID, `%100\%%`, wildcardKeyword, 50, likeEscapeChar).
		WillReturnRows(rows)

	matches, err := repo.SearchForUser(context.Background(), testUserID, wildcardKeyword, 50)

	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, "…обсудили бюджет отдела…", matches[0].Excerpt)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestEscapeLikePattern проверяет сворачивание подстановок в обычные символы.
func TestEscapeLikePattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "обычное слово", value: searchKeyword, want: searchKeyword},
		{name: "процент", value: wildcardKeyword, want: `100\%`},
		{name: "подчёркивание", value: "a_b", want: `a\_b`},
		{name: "обратный слеш", value: `C:\dir`, want: `C:\\dir`},
		{name: "пустое значение", value: "", want: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, likeEscaper.Replace(test.value))
		})
	}
}

// TestDeleteForUserRemovesMeeting проверяет единственное удаление: один запрос, каскад обеспечивает
// схема, кода удаления связанных таблиц в пакете нет.
func TestDeleteForUserRemovesMeeting(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	mock.ExpectExec(regexp.QuoteMeta(deleteMeetingSQL)).WithArgs(testID, testUserID).
		WillReturnResult(sqlmock.NewResult(0, 1))

	require.NoError(t, repo.DeleteForUser(context.Background(), testID, testUserID))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestDeleteForUserSeparatesNotFound проверяет, что ноль затронутых строк — различимое «не найдено».
func TestDeleteForUserSeparatesNotFound(t *testing.T) {
	t.Parallel()

	repo, mock := newQueriesMock(t)

	mock.ExpectExec(regexp.QuoteMeta(deleteMeetingSQL)).WithArgs(testID, testUserID).
		WillReturnResult(sqlmock.NewResult(0, 0))

	require.ErrorIs(t, repo.DeleteForUser(context.Background(), testID, testUserID), ErrMeetingNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestRetryForMeetingReturnsTaskToQueue проверяет повтор: условный переход с очисткой причины и запись
// истории — одной транзакцией, иначе задача стояла бы в очереди без объяснения.
func TestRetryForMeetingReturnsTaskToQueue(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(retryTaskSQL)).WithArgs(testID, testUserID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(taskTestID))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, models.TaskFailed, models.TaskCreated, "").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	task, retried, err := repo.RetryForMeeting(context.Background(), testID, testUserID)

	require.NoError(t, err)
	require.True(t, retried, "задача из отказа обязана вернуться в очередь")
	assert.Equal(t, taskTestID, task.ID)
	assert.Equal(t, testID, task.MeetingID)
	assert.Equal(t, models.TaskCreated, task.Status)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestRetryForMeetingRefusesOtherStates проверяет, что задача не в отказе (или чужая) отдаётся
// различимым «не требуется» без записи истории: повтор идущей обработки означал бы двойную работу.
func TestRetryForMeetingRefusesOtherStates(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(retryTaskSQL)).WithArgs(testID, testUserID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()

	task, retried, err := repo.RetryForMeeting(context.Background(), testID, testUserID)

	require.NoError(t, err)
	assert.False(t, retried)
	assert.Empty(t, task.ID)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestRetryForMeetingRollsBackWithoutHistory проверяет неделимость: отказ записи истории откатывает и
// переход, иначе задача встала бы в очередь без записи в истории.
func TestRetryForMeetingRollsBackWithoutHistory(t *testing.T) {
	t.Parallel()

	repo, mock := newTasksMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(retryTaskSQL)).WithArgs(testID, testUserID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(taskTestID))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).WithArgs(taskTestID, models.TaskFailed, models.TaskCreated, "").
		WillReturnError(errBroken)
	mock.ExpectRollback()

	_, retried, err := repo.RetryForMeeting(context.Background(), testID, testUserID)

	assert.False(t, retried)
	require.ErrorIs(t, err, errBroken)
	require.NoError(t, mock.ExpectationsWereMet())
}
