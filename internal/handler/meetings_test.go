package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/auth"
	"helper-go/internal/middleware"
	"helper-go/internal/models"
)

const (
	uploadMarker      = "СОДЕРЖИМОЕ-ФАЙЛА-НЕ-ПОПАДАЕТ-НИКУДА"
	testMeetingID     = "22222222-2222-4222-8222-222222222222"
	testUploadTaskID  = "33333333-3333-4333-8333-333333333333"
	testUploaderID    = "11111111-1111-4111-8111-111111111111"
	testUploaderLogin = "ivan.petrov"
	testFilename      = "встреча.mp3"
	testUploadWait    = 5 * time.Second
)

var errUploadStorage = errors.New("запись встречи не удалась")

// intakeStub — подставной приём встреч: задаёт исход и запоминает, чем его вызвали. release держит
// вызов внутри приёма, пока тест его не отпустит, — так проверяются занятые слоты загрузки.
type intakeStub struct {
	meeting models.Meeting
	task    models.ProcessingTask
	err     error

	release <-chan struct{}
	entered atomic.Int64

	mu       sync.Mutex
	calls    int
	userID   string
	fileName string
	fileType string
	payload  []byte
}

func (s *intakeStub) CreateWithContentAndTask(ctx context.Context, userID, sourceName, contentType string,
	payload []byte,
) (models.Meeting, models.ProcessingTask, error) {
	s.mu.Lock()
	s.calls++
	s.userID, s.fileName, s.fileType, s.payload = userID, sourceName, contentType, payload
	s.mu.Unlock()

	s.entered.Add(1)

	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			return models.Meeting{}, models.ProcessingTask{}, ctx.Err()
		}
	}

	if s.err != nil {
		return models.Meeting{}, models.ProcessingTask{}, s.err
	}

	return s.meeting, s.task, nil
}

// intakeCall — что заглушка запомнила после обращения обработчика. Поля читаются по имени:
// позиционная пятёрка заставляла писать пустые идентификаторы ради одного значения.
type intakeCall struct {
	calls    int
	userID   string
	fileName string
	fileType string
	payload  []byte
}

func (s *intakeStub) snapshot() intakeCall {
	s.mu.Lock()
	defer s.mu.Unlock()

	return intakeCall{calls: s.calls, userID: s.userID, fileName: s.fileName,
		fileType: s.fileType, payload: s.payload}
}

func (s *intakeStub) busy() int64 { return s.entered.Load() }

// uploadHandler — обработчик за защищённой веткой: идентичность кладёт middleware проверки токена тем
// же путём, что и в бою. Nil-идентичность означает запрос без токена.
func uploadHandler(meetings *Meetings, principal *auth.Principal) http.Handler {
	var verifier middleware.TokenVerifier = &verifierStub{err: auth.ErrMissingToken}
	if principal != nil {
		verifier = &verifierStub{principal: *principal}
	}

	return middleware.Auth(verifier)(http.HandlerFunc(meetings.Upload))
}

// uploadCall — запрос с идентичностью автора токена: заголовок обязателен, его проверяет middleware
// раньше, чем верификатор.
func uploadCall(t *testing.T, meetings *Meetings, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()

	req.Header.Set("Authorization", "Bearer "+testToken)

	rec := httptest.NewRecorder()
	uploadHandler(meetings, &auth.Principal{ID: testUploaderID, Login: testUploaderLogin}).ServeHTTP(rec, req)

	return rec
}

// uploadRequest — форма с одним файлом; поля формы добавляются как «имя=значение», чтобы проверить,
// что идентификатор пользователя из них не берётся. Тип содержания задаётся заголовком части, а не
// угадывается по имени.
func uploadRequest(t *testing.T, fields []string, fileName, contentType string, payload []byte) *http.Request {
	t.Helper()

	var body bytes.Buffer

	writer := multipart.NewWriter(&body)

	for _, field := range fields {
		name, value, found := strings.Cut(field, "=")
		if found {
			require.NoError(t, writer.WriteField(name, value))
		}
	}

	header := make(textproto.MIMEHeader, 2)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, uploadFormField, fileName))

	if contentType != "" {
		header.Set("Content-Type", contentType)
	}

	part, err := writer.CreatePart(header)
	require.NoError(t, err)

	_, err = part.Write(payload)
	require.NoError(t, err)

	require.NoError(t, writer.Close())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/meetings", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	return req
}

// rawUploadRequest — тело задаётся потоком читателей: позволяет собрать содержимое больше предела,
// не выделяя его целиком в памяти теста.
func rawUploadRequest(t *testing.T, boundary string, body io.Reader) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/meetings", body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)

	return req
}

func TestUploadAcceptsFileAndQueuesProcessing(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{
		meeting: models.Meeting{ID: testMeetingID, UserID: testUploaderID, SourceName: testFilename, ContentType: "audio/mpeg", SizeBytes: 11},
		task:    models.ProcessingTask{ID: testUploadTaskID, MeetingID: testMeetingID, Status: models.TaskCreated},
	}

	rec := uploadCall(t, NewMeetings(intake), uploadRequest(t, nil, testFilename, "audio/mpeg", []byte("bytes-of-audio")))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, middleware.ContentTypeJSON, rec.Header().Get("Content-Type"))

	var got map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, map[string]string{"meeting_id": testMeetingID, "task_id": testUploadTaskID, "status": models.TaskCreated}, got)

	seen := intake.snapshot()

	assert.Equal(t, 1, seen.calls)
	assert.Equal(t, testUploaderID, seen.userID, "владельцем становится автор токена")
	assert.Equal(t, testFilename, seen.fileName)
	assert.Equal(t, "audio/mpeg", seen.fileType)
	assert.Equal(t, []byte("bytes-of-audio"), seen.payload)
}

// Поле формы с идентификатором пользователя игнорируется: иначе любой клиент записал бы встречу на
// чужой аккаунт (spec api-authentication — доступ к чужому ресурсу исключён разбором запроса).
func TestUploadIgnoresIdentityFromForm(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{
		meeting: models.Meeting{ID: testMeetingID},
		task:    models.ProcessingTask{ID: testUploadTaskID, Status: models.TaskCreated},
	}

	rec := uploadCall(t, NewMeetings(intake),
		uploadRequest(t, []string{"user_id=other-user", "id=other-user"}, testFilename, "audio/mpeg", []byte("bytes")))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	assert.Equal(t, testUploaderID, intake.snapshot().userID)
	assert.NotContains(t, rec.Body.String(), "other-user")
}

// Имя файла нормализуется путём формы: путь не должен превращаться ни в относительный путь, ни в мусор
// в столбце source_name.
func TestUploadNormalizesFileName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		fileName string
		wantName string
	}{
		{name: "абсолютный путь отсечён", fileName: "/etc/passwd.mp3", wantName: "passwd.mp3"},
		{name: "относительный путь отсечён", fileName: "../../запись.mp3", wantName: "запись.mp3"},
		{name: "точки в имени сохранены", fileName: "отчёт.2026-12-01.wav", wantName: "отчёт.2026-12-01.wav"},
		// Обратный слэш — разделитель только на Windows, но клиенты с Windows шлют путь целиком: имя
		// обязано получаться одинаковым на любой ОС, где собран сервис.
		{name: "путь Windows отсечён", fileName: `C:\Users\ivan\встреча.mp3`, wantName: "встреча.mp3"},
		{name: "относительный путь Windows отсечён", fileName: `..\..\каталог\запись.wav`, wantName: "запись.wav"},
		{name: "смешанные разделители отсечены", fileName: `/tmp\вложенный/запись.m4a`, wantName: "запись.m4a"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			intake := &intakeStub{
				meeting: models.Meeting{ID: testMeetingID},
				task:    models.ProcessingTask{ID: testUploadTaskID, Status: models.TaskCreated},
			}

			rec := uploadCall(t, NewMeetings(intake), uploadRequest(t, nil, tc.fileName, "", []byte("bytes")))

			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

			seen := intake.snapshot()

			assert.Equal(t, tc.wantName, seen.fileName)
			assert.NotEmpty(t, seen.fileType, "тип определяется по расширению нормализованного имени")
		})
	}
}

// Тип содержания берётся из белого списка: по объявлению части либо по расширению имени, когда
// объявление о содержимом ничего не говорит. Неопознанное и там, и там отвергается: распознавание не
// должно разбирать содержимое, чей формат неизвестен.
func TestUploadContentTypeRecognition(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		fileName    string
		contentType string
		wantType    string // пусто означает ожидание отказа
	}{
		{name: "тип из белого списка", fileName: "встреча.mp3", contentType: "audio/mpeg", wantType: "audio/mpeg"},
		{name: "тип с параметром", fileName: "стенограмма.txt", contentType: "text/plain; charset=utf-8", wantType: "text/plain"},
		{name: "другое имя того же формата", fileName: "запись.webm", contentType: "video/webm", wantType: "audio/webm"},
		{name: "формат назван нестандартно", fileName: "запись.wav", contentType: "audio/x-wav", wantType: "audio/wav"},
		{name: "поток без указания формата решается расширением", fileName: "встреча.m4a", contentType: "application/octet-stream", wantType: "audio/mp4"},
		{name: "без объявления типа решает расширение", fileName: "встреча.mp3", contentType: "", wantType: "audio/mpeg"},
		{name: "ни объявления, ни знакомого расширения", fileName: "встреча", contentType: "", wantType: ""},
		{name: "расширение имени каталога не решает", fileName: `C:\встречи.mp3\запись`, contentType: "", wantType: ""},
		{name: "неизвестный формат", fileName: "встреча.bin", contentType: "application/octet-stream", wantType: ""},
		{name: "тип вне списка", fileName: "встреча.pdf", contentType: "application/pdf", wantType: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			intake := &intakeStub{
				meeting: models.Meeting{ID: testMeetingID},
				task:    models.ProcessingTask{ID: testUploadTaskID, Status: models.TaskCreated},
			}

			rec := uploadCall(t, NewMeetings(intake), uploadRequest(t, nil, tc.fileName, tc.contentType, []byte("bytes")))

			if tc.wantType == "" {
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)

				assert.Zero(t, intake.snapshot().calls, "встреча с неопознанным содержимым не заводится")

				return
			}

			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

			assert.Equal(t, tc.wantType, intake.snapshot().fileType)
		})
	}
}

// Пустое поле, пустой файл, испорченная форма — отказ по форме: пустая запись означала бы задачу,
// которую конвейер обязан провалить.
func TestUploadRejectsMalformedForm(t *testing.T) {
	t.Parallel()

	t.Run("тело не multipart", func(t *testing.T) {
		t.Parallel()

		intake := &intakeStub{}

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/meetings", strings.NewReader(`{"login":"x"}`))
		req.Header.Set("Content-Type", middleware.ContentTypeJSON)

		rec := uploadCall(t, NewMeetings(intake), req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)
	})

	t.Run("файл не передан", func(t *testing.T) {
		t.Parallel()

		intake := &intakeStub{}

		var body bytes.Buffer

		writer := multipart.NewWriter(&body)
		require.NoError(t, writer.WriteField("comment", "без файла"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/meetings", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())

		rec := uploadCall(t, NewMeetings(intake), req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)
	})

	t.Run("файл пуст", func(t *testing.T) {
		t.Parallel()

		intake := &intakeStub{}

		rec := uploadCall(t, NewMeetings(intake), uploadRequest(t, nil, testFilename, "audio/mpeg", nil))

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)
	})

	t.Run("имя файла отсутствует", func(t *testing.T) {
		t.Parallel()

		intake := &intakeStub{}

		rec := uploadCall(t, NewMeetings(intake), uploadRequest(t, nil, "", "audio/mpeg", []byte("bytes")))

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)
	})

	t.Run("имя файла длиннее допустимого", func(t *testing.T) {
		t.Parallel()

		intake := &intakeStub{}

		rec := uploadCall(t, NewMeetings(intake),
			uploadRequest(t, nil, strings.Repeat("а", uploadFilenameMaxLen)+".mp3", "audio/mpeg", []byte("bytes")))

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)
	})

	t.Run("граница формы испорчена", func(t *testing.T) {
		t.Parallel()

		intake := &intakeStub{}

		rec := uploadCall(t, NewMeetings(intake),
			rawUploadRequest(t, "нет-такой-границы", strings.NewReader("совсем не форма")))

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, middleware.ValidationErrorCode, envelope(t, rec).Code)

		assert.Zero(t, intake.snapshot().calls)
	})
}

// Файл больше предела отвергается до записи: тело дочитывается ровно до лимита, ответ называет причину,
// встреча не заводится.
func TestUploadRejectsFileOverLimit(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{}

	const boundary = "check-upload-limit"

	body := io.MultiReader(
		strings.NewReader(multipartPrefix(boundary, "big.mp3", "audio/mpeg")),
		&repeatReader{left: MaxUploadBytes + 2*uploadBodyOverhead},
	)

	rec := uploadCall(t, NewMeetings(intake), rawUploadRequest(t, boundary, body))

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
	assert.Equal(t, middleware.PayloadTooLargeCode, envelope(t, rec).Code)
	assert.Contains(t, envelope(t, rec).Error, "предел")

	assert.Zero(t, intake.snapshot().calls)
}

// Файл ровно предельного размера проходит: граница лимита включительна, запас тела учтён.
func TestUploadAcceptsFileAtLimit(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{
		meeting: models.Meeting{ID: testMeetingID},
		task:    models.ProcessingTask{ID: testUploadTaskID, Status: models.TaskCreated},
	}

	const boundary = "check-upload-at-limit"

	body := io.MultiReader(
		strings.NewReader(multipartPrefix(boundary, "limit.mp3", "audio/mpeg")),
		&repeatReader{left: MaxUploadBytes},
		strings.NewReader("\r\n--"+boundary+"--\r\n"),
	)

	rec := uploadCall(t, NewMeetings(intake), rawUploadRequest(t, boundary, body))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	seen := intake.snapshot()

	assert.Equal(t, 1, seen.calls)
	assert.Len(t, seen.payload, MaxUploadBytes)
}

// Занятые слоты: загрузка сверх лимита получает 503, не дожидаясь освобождения, — очередь в памяти
// удвоила бы потребление.
func TestUploadRejectsWhenSlotsBusy(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	intake := &intakeStub{
		meeting: models.Meeting{ID: testMeetingID},
		task:    models.ProcessingTask{ID: testUploadTaskID, Status: models.TaskCreated},
		release: release,
	}

	meetings := NewMeetings(intake)

	requests := make([]*http.Request, 0, uploadSlots)
	for range uploadSlots {
		requests = append(requests, uploadRequest(t, nil, testFilename, "audio/mpeg", []byte(uploadMarker)))
	}

	for _, req := range requests {
		go uploadCall(t, meetings, req)
	}

	waitForCondition(t, func() bool { return intake.busy() == uploadSlots },
		"слоты загрузки не заняты до конца")

	rec := uploadCall(t, meetings, uploadRequest(t, nil, testFilename, "audio/mpeg", []byte("пятая")))

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, middleware.ServiceUnavailableCode, envelope(t, rec).Code)

	close(release)
}

// После закрытия приёма слоты не выдаются: начатые дособерутся, новые получат 503. Повторный вызов
// ничего не меняет — фазы остановки могут позвать остановку приёма повторно.
func TestStopAcceptingRefusesNewUploads(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{
		meeting: models.Meeting{ID: testMeetingID},
		task:    models.ProcessingTask{ID: testUploadTaskID, Status: models.TaskCreated},
	}

	meetings := NewMeetings(intake)
	meetings.StopAccepting()
	meetings.StopAccepting()

	rec := uploadCall(t, meetings, uploadRequest(t, nil, testFilename, "audio/mpeg", []byte("bytes")))

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, middleware.ServiceUnavailableCode, envelope(t, rec).Code)

	assert.Zero(t, intake.snapshot().calls)
}

// Отказ хранилища не выдаётся за успех: клиент получает 500, причина остаётся в журнале.
func TestUploadReportsStorageFailure(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{err: errUploadStorage}

	rec := uploadCall(t, NewMeetings(intake), uploadRequest(t, nil, testFilename, "audio/mpeg", []byte("bytes")))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, middleware.ServerErrorCode, envelope(t, rec).Code)
}

// Обработчик не принимает запрос без идентичности: маршрут стоит под middleware проверки токена, и
// прямой вызов не должен это ограничение обходить.
func TestUploadWithoutIdentityRefused(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{}

	rec := httptest.NewRecorder()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/meetings", strings.NewReader("bytes"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")

	uploadHandler(NewMeetings(intake), nil).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, middleware.AuthenticationErrorCode, envelope(t, rec).Code)

	assert.Zero(t, intake.snapshot().calls)
}

// Байты и текст содержимого не попадают ни в ответ, ни в журнал: каналы диагностики не должны
// воспроизводить записи встреч (spec meeting-records).
func TestUploadKeepsContentOutOfResponseAndJournal(t *testing.T) {
	t.Parallel()

	intake := &intakeStub{
		meeting: models.Meeting{ID: testMeetingID},
		task:    models.ProcessingTask{ID: testUploadTaskID, Status: models.TaskCreated},
	}

	rec := uploadCall(t, NewMeetings(intake), uploadRequest(t, nil, testFilename, "audio/mpeg", []byte(uploadMarker)))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), uploadMarker)

	records := journal.entries(uploadOperation)
	require.NotEmpty(t, records, "успешная загрузка обязана оставить запись журнала")
	assert.NotContains(t, records, uploadMarker)

	failed := &intakeStub{err: errUploadStorage}

	rec = uploadCall(t, NewMeetings(failed), uploadRequest(t, nil, testFilename, "audio/mpeg", []byte(uploadMarker)))
	require.Equal(t, http.StatusInternalServerError, rec.Code)

	records = journal.entries("приём встречи")
	require.NotEmpty(t, records, "отказ приёма обязан оставить запись журнала")
	assert.NotContains(t, records, uploadMarker)
}

func TestUploadResponseFieldNames(t *testing.T) {
	t.Parallel()

	body, err := json.Marshal(uploadResponse{MeetingID: testMeetingID, TaskID: testUploadTaskID, Status: models.TaskCreated})
	require.NoError(t, err)

	assert.JSONEq(t, `{"meeting_id":"`+testMeetingID+`","task_id":"`+testUploadTaskID+`","status":"created"}`, string(body))
}

// multipartPrefix — начало формы с одной файловой частью: содержимое идёт сразу за заголовками части.
func multipartPrefix(boundary, fileName, contentType string) string {
	return "--" + boundary + "\r\n" +
		fmt.Sprintf(`Content-Disposition: form-data; name="file"; filename=%q`, fileName) + "\r\n" +
		"Content-Type: " + contentType + "\r\n\r\n"
}

// repeatReader отдаёт указанное число нулевых байт: даёт собрать содержимое больше предела без
// аллокации всего тела в тесте.
type repeatReader struct {
	left int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}

	n := min(len(p), r.left)
	r.left -= n

	clear(p[:n])

	return n, nil
}

func waitForCondition(t *testing.T, condition func() bool, reason string) {
	t.Helper()

	deadline := time.Now().Add(testUploadWait)

	for time.Now().Before(deadline) {
		if condition() {
			return
		}

		time.Sleep(time.Millisecond)
	}

	t.Fatalf("условие не выполнилось за %s: %s", testUploadWait.String(), reason)
}
