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

const (
	testUserID      = "2b3c4d5e-6f70-4a1b-9c2d-3e4f5a6b7c8d"
	testSourceName  = "planerka.mp3"
	testContentType = "audio/mpeg"
)

// testPayload — содержимое фиктивной записи; длина сверяется с аргументом size_bytes.
var testPayload = []byte("fixed-audio-payload")

// testMoment — момент создания встречи для строк мока: столбец timestamptz обязан содержать значение,
// иначе чтение в time.Time падает, а проверка формы строки ничего не проверяет.
var testMoment = time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

// newMeetingsMock подставляет мокированное соединение: запросы сверяются буквально, поэтому расхождение
// с константой пакета заметно сразу.
func newMeetingsMock(t *testing.T) (*Meetings, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	t.Cleanup(func() { _ = db.Close() }) //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	return NewMeetings(db), mock
}

// TestMeetingsCreateTransactional проверяет, что приём встречи — одна транзакция из четырёх запросов:
// строка встречи, её байты, задача и первая запись истории. Порядок важен: внешние ключи его требуют.
func TestMeetingsCreateTransactional(t *testing.T) {
	t.Parallel()

	repo, mock := newMeetingsMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(createMeetingQuery)).
		WithArgs(testUserID, testSourceName, testContentType, len(testPayload)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(testID))
	mock.ExpectExec(regexp.QuoteMeta(createContentQuery)).
		WithArgs(testID, testPayload).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta(createTaskQuery)).
		WithArgs(testID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(taskTestID))
	mock.ExpectExec(regexp.QuoteMeta(insertEventQuery)).
		WithArgs(taskTestID, nil, models.TaskCreated, "").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	meeting, task, err := repo.CreateWithContentAndTask(context.Background(), testUserID, testSourceName, testContentType, testPayload)

	require.NoError(t, err)
	assert.Equal(t, testID, meeting.ID)
	assert.Equal(t, int64(len(testPayload)), meeting.SizeBytes)
	assert.Equal(t, taskTestID, task.ID)
	assert.Equal(t, testID, task.MeetingID)
	assert.Equal(t, models.TaskCreated, task.Status)
	require.NoError(t, mock.ExpectationsWereMet(), "приём обязан остаться одной транзакцией")
}

// TestMeetingsCreateRollsBackOnTaskFailure проверяет неделимость: отказ вставки задачи откатывает
// встречу и её байты. Иначе осталась бы встреча, которую никто не обработает.
func TestMeetingsCreateRollsBackOnTaskFailure(t *testing.T) {
	t.Parallel()

	repo, mock := newMeetingsMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(createMeetingQuery)).
		WithArgs(testUserID, testSourceName, testContentType, len(testPayload)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(testID))
	mock.ExpectExec(regexp.QuoteMeta(createContentQuery)).
		WithArgs(testID, testPayload).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta(createTaskQuery)).
		WithArgs(testID).
		WillReturnError(errBroken)
	mock.ExpectRollback()

	meeting, task, err := repo.CreateWithContentAndTask(context.Background(), testUserID, testSourceName, testContentType, testPayload)

	require.Error(t, err)
	assert.Empty(t, meeting.ID)
	assert.Empty(t, task.ID)
	require.ErrorIs(t, err, errBroken)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMeetingsByIDForUserSeparatesNotFound проверяет различимый отказ: чужая meetingID и неизвестная
// отдаются одной и той же ошибкой, поэтому по ответу нельзя узнать о существовании чужой встречи.
func TestMeetingsByIDForUserSeparatesNotFound(t *testing.T) {
	t.Parallel()

	repo, mock := newMeetingsMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(selectMeetingByUserSQL)).
		WithArgs(testID, testUserID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "source_name", "content_type", "size_bytes", "created_at"}))

	meeting, err := repo.ByIDForUser(context.Background(), testID, testUserID)

	assert.Empty(t, meeting.ID)
	require.ErrorIs(t, err, ErrMeetingNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMeetingsByIDForUserReadsMeeting проверяет чтение своей встречи фильтром по владельцу в самом
// запросе — отдельного метода без фильтра в пакете нет.
func TestMeetingsByIDForUserReadsMeeting(t *testing.T) {
	t.Parallel()

	repo, mock := newMeetingsMock(t)

	rows := sqlmock.NewRows([]string{"id", "user_id", "source_name", "content_type", "size_bytes", "created_at"}).
		AddRow(testID, testUserID, testSourceName, testContentType, int64(len(testPayload)), testMoment)
	mock.ExpectQuery(regexp.QuoteMeta(selectMeetingByUserSQL)).WithArgs(testID, testUserID).WillReturnRows(rows)

	meeting, err := repo.ByIDForUser(context.Background(), testID, testUserID)

	require.NoError(t, err)
	assert.Equal(t, testSourceName, meeting.SourceName)
	assert.Equal(t, int64(len(testPayload)), meeting.SizeBytes)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMeetingsContentRoundTrip проверяет, что конвейер получает ровно записанные байты вместе с именем
// и типом: подпись результата mock-клиента строится этими значениями.
func TestMeetingsContentRoundTrip(t *testing.T) {
	t.Parallel()

	repo, mock := newMeetingsMock(t)

	rows := sqlmock.NewRows([]string{"meeting_id", "payload", "source_name", "content_type"}).
		AddRow(testID, testPayload, testSourceName, testContentType)
	mock.ExpectQuery(regexp.QuoteMeta(selectContentSQL)).WithArgs(testID).WillReturnRows(rows)

	content, err := repo.ContentForMeeting(context.Background(), testID)

	require.NoError(t, err)
	assert.Equal(t, testPayload, content.Payload)
	assert.Equal(t, testSourceName, content.FileName)
	assert.Equal(t, testContentType, content.ContentType)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestMeetingsContentNotFound проверяет различимый отказ для неизвестной встречи.
func TestMeetingsContentNotFound(t *testing.T) {
	t.Parallel()

	repo, mock := newMeetingsMock(t)

	mock.ExpectQuery(regexp.QuoteMeta(selectContentSQL)).WithArgs(testID).
		WillReturnRows(sqlmock.NewRows([]string{"meeting_id", "payload", "source_name", "content_type"}))

	content, err := repo.ContentForMeeting(context.Background(), testID)

	assert.Empty(t, content.MeetingID)
	require.ErrorIs(t, err, ErrContentNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}
