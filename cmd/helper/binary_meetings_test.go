package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helper-go/internal/database"
	"helper-go/internal/models"
	"helper-go/internal/testdb"
)

// Разбор mock-клиентами заметно меньше лимита дозавершения, поэтому конвейер успевает довести взятую
// задачу до конца во время фазы ожидания остановки.
const (
	uploadWait    = 30 * time.Second
	uploadPolling = 100 * time.Millisecond
)

// Сквозной путь собранного процесса: загрузка файла по HTTP с токеном → обработка конвейером
// mock-клиентами → задача в `completed`, расшифровка и выжимка сохранены с именем реализации, история
// переходов полна и непрерывна.
func TestBuiltBinaryProcessesUploadedMeeting(t *testing.T) {
	t.Parallel()

	dsn := mustTestDatabaseDSN(t)

	var (
		binary    = mustBuildHelper(t)
		address   = freeAddress(t)
		login     = fmt.Sprintf("meet-%d", time.Now().UnixNano())
		password  = "binary-test-password-1"
		meetingID string
		taskID    string
		problem   string
	)

	result := mustRunHelperWithWork(t, binary, address, dsn, migrationsDir(t), func(baseURL string) {
		token, err := registerAndLogin(baseURL, login, password)
		if err != nil {
			problem = err.Error()

			return
		}

		meetingID, taskID, err = uploadMeetingFile(baseURL, token)
		if err != nil {
			problem = err.Error()

			return
		}

		if pollErr := pollTaskStatus(dsn, taskID, models.TaskCompleted); pollErr != nil {
			problem = pollErr.Error()
		}
	})

	// Ошибки работы сообщаются после завершения процесса: падение внутри работы оставило бы дочерний
	// процесс без сигнала остановки.
	require.Emptyf(t, problem, "сквозной путь не состоялся; журнал процесса: %s", result.log)

	assert.Equal(t, 0, result.code, "штатная остановка даёт код 0: %s", result.log)

	details := loadMeetingDetails(t, dsn, meetingID, taskID)

	assert.Equal(t, models.TaskCompleted, details.status)
	assert.Equal(t, "встреча.mp3", details.sourceName)
	assert.Equal(t, "audio/mpeg", details.contentType)
	assert.Positive(t, details.sizeBytes)
	assert.Equal(t, "mock", details.transcriptProvider)
	assert.Equal(t, "mock", details.summaryProvider)
	assert.NotEmpty(t, details.transcriptBody, "расшифровка пустая")
	assert.NotEmpty(t, details.summaryBody, "выжимка пустая")
	assert.Less(t, len(details.summaryBody), len(details.transcriptBody), "выжимка короче расшифровки")

	assertStatusChain(t, loadStatusEvents(t, dsn, taskID), []string{
		models.TaskProcessing, models.TaskTranscribed, models.TaskSummarized, models.TaskCompleted,
	})

	assert.NotContains(t, result.log, password, "пароль в журнал процесса не попадает")

	cleanupMeeting(t, dsn, login, meetingID)
}

// Сигнал во время разбора взятой задачи: конвейер ждёт её, а не бросает в рабочем статусе (design D8).
// Код возврата — ноль, задача доведена до `completed`, рабочих статусов не осталось. Текст об остановке
// получает задача, которую ожидание не дождалось, — этот случай проверяют тесты `internal/pipeline`,
// где время ожидания искусственно меньше времени разбора.
func TestBuiltBinaryFinishesClaimedTaskOnSignal(t *testing.T) {
	t.Parallel()

	dsn := mustTestDatabaseDSN(t)

	var (
		binary    = mustBuildHelper(t)
		address   = freeAddress(t)
		login     = fmt.Sprintf("stop-%d", time.Now().UnixNano())
		password  = "binary-test-password-1"
		meetingID string
		taskID    string
		problem   string
	)

	result := mustRunHelperWithWork(t, binary, address, dsn, migrationsDir(t), func(baseURL string) {
		token, err := registerAndLogin(baseURL, login, password)
		if err != nil {
			problem = err.Error()

			return
		}

		meetingID, taskID, err = uploadMeetingFile(baseURL, token)
		if err != nil {
			problem = err.Error()

			return
		}

		// Сигал подаётся сразу после начала разбора: задача уже взята и обязана дождаться завершения.
		if pollErr := pollTaskStatus(dsn, taskID, models.TaskProcessing); pollErr != nil {
			problem = pollErr.Error()
		}
	})

	require.Emptyf(t, problem, "подготовку прервать не удалось; журнал процесса: %s", result.log)

	assert.Equal(t, 0, result.code, "остановка с дождавшимся разбором даёт код 0: %s", result.log)

	status := loadTaskStatus(t, dsn, taskID)

	assert.Equal(t, models.TaskCompleted, status, "взятая задача доводится фазой ожидания до конца")
	assert.NotContains(t,
		[]string{models.TaskCreated, models.TaskProcessing, models.TaskTranscribed, models.TaskSummarized}, status,
		"оставленный рабочий статус означал бы потерянное состояние")

	cleanupMeeting(t, dsn, login, meetingID)
}

// registerAndLogin регистрирует учётную запись и возвращает токен доступа: приём встреч принимает
// только автора токена.
func registerAndLogin(baseURL, login, password string) (string, error) {
	body := fmt.Sprintf(`{"login":%q,"password":%q}`, login, password)

	status, text := httpCall(http.MethodPost, baseURL+"/api/v1/auth/register", body, "")
	if status != http.StatusCreated {
		return "", fmt.Errorf("регистрация ответила %d: %s", status, text)
	}

	var pair struct {
		AccessToken string `json:"access_token"`
	}

	if err := json.Unmarshal([]byte(text), &pair); err != nil {
		return "", fmt.Errorf("разобрать ответ регистрации: %w", err)
	}

	if pair.AccessToken == "" {
		return "", fmt.Errorf("ответ регистрации без токена: %s", text)
	}

	return pair.AccessToken, nil
}

// uploadMeetingFile загружает файл встречи собранным процессом и возвращает идентификаторы из ответа.
func uploadMeetingFile(baseURL, token string) (meetingID, taskID string, err error) {
	var body bytes.Buffer

	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("file", "встреча.mp3")
	if err != nil {
		return "", "", fmt.Errorf("собрать форму: %w", err)
	}

	if _, err = part.Write([]byte("байты-записи-встречи")); err != nil {
		return "", "", fmt.Errorf("записать содержимое: %w", err)
	}

	if err = writer.Close(); err != nil {
		return "", "", fmt.Errorf("закрыть форму: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/meetings", &body)
	if err != nil {
		return "", "", fmt.Errorf("создать запрос загрузки: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)

	status, text := doRequest(req)

	if status != http.StatusCreated {
		return "", "", fmt.Errorf("загрузка ответила %d: %s", status, text)
	}

	var got struct {
		MeetingID string `json:"meeting_id"`
		TaskID    string `json:"task_id"`
		Status    string `json:"status"`
	}

	if err = json.Unmarshal([]byte(text), &got); err != nil {
		return "", "", fmt.Errorf("разобрать ответ загрузки: %w", err)
	}

	if got.MeetingID == "" || got.TaskID == "" || got.Status != models.TaskCreated {
		return "", "", fmt.Errorf("ответ загрузки неполный: %s", text)
	}

	return got.MeetingID, got.TaskID, nil
}

// httpCall — запрос с телом и необязательным токеном; возвращает статус и текст ответа.
func httpCall(method, url, body, accessToken string) (statusCode int, responseBody string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader([]byte(body)))
	if err != nil {
		return 0, "запрос не создан: " + err.Error()
	}

	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}

	return doRequest(req)
}

func doRequest(req *http.Request) (statusCode int, responseBody string) {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "запрос не прошёл: " + err.Error()
	}

	defer func() { _ = resp.Body.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "тело ответа не прочитано: " + err.Error()
	}

	return resp.StatusCode, string(data)
}

// pollTaskStatus ждёт указанного статуса задачи. Отказ задачей считается досрочно: ждать его перехода
// бессмысленно, а текст причины говорит о проблеме больше таймаута.
func pollTaskStatus(dsn, taskID, want string) error {
	deadline := time.Now().Add(uploadWait)

	for time.Now().Before(deadline) {
		status, err := fetchTaskStatus(dsn, taskID)
		if err != nil {
			return err
		}

		switch status {
		case want:
			return nil
		case models.TaskFailed:
			reason, reasonErr := fetchFailReason(dsn, taskID)
			if reasonErr != nil {
				return reasonErr
			}

			return fmt.Errorf("задача %s отказала: %s", taskID, reason)
		}

		time.Sleep(uploadPolling)
	}

	return fmt.Errorf("задача %s не перешла в %s за %s", taskID, want, uploadWait.String())
}

func fetchTaskStatus(dsn, taskID string) (string, error) {
	db, err := openTestDB(dsn)
	if err != nil {
		return "", err
	}

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var status string

	if err = db.QueryRowContext(ctx, "SELECT status FROM processing_tasks WHERE id = $1", taskID).Scan(&status); err != nil {
		return "", fmt.Errorf("состояние задачи %s не прочитано: %w", taskID, err)
	}

	return status, nil
}

func fetchFailReason(dsn, taskID string) (string, error) {
	db, err := openTestDB(dsn)
	if err != nil {
		return "", err
	}

	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var reason sql.NullString

	if err = db.QueryRowContext(ctx, "SELECT fail_reason FROM processing_tasks WHERE id = $1", taskID).Scan(&reason); err != nil {
		return "", fmt.Errorf("причина отказа задачи %s не прочитана: %w", taskID, err)
	}

	return reason.String, nil
}

// loadTaskStatus читает состояние задачи, требуя, чтобы она существовала: сообщение об ошибке полезнее
// пустой строки.
func loadTaskStatus(t *testing.T, dsn, taskID string) string {
	t.Helper()

	status, err := fetchTaskStatus(dsn, taskID)
	require.NoError(t, err)

	return status
}

// openTestDB открывает подключение к схеме прогона для прямых запросов проверки.
func openTestDB(dsn string) (*sql.DB, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	return database.Open(ctx, dsn)
}

// meetingDetails — снимок встречи и её результатов.
type meetingDetails struct {
	status             string
	sourceName         string
	contentType        string
	sizeBytes          int64
	transcriptBody     string
	transcriptProvider string
	summaryBody        string
	summaryProvider    string
}

func loadMeetingDetails(t *testing.T, dsn, meetingID, taskID string) meetingDetails {
	t.Helper()

	db := openTestDBOrFail(t, dsn)
	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var details meetingDetails

	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT m.source_name, m.content_type, m.size_bytes, t.status
		  FROM meetings m
		  JOIN processing_tasks t ON t.meeting_id = m.id
		 WHERE m.id = $1 AND t.id = $2`, meetingID, taskID).
		Scan(&details.sourceName, &details.contentType, &details.sizeBytes, &details.status),
		"встреча и задача не найдены")

	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT body, provider FROM transcripts WHERE meeting_id = $1", meetingID).
		Scan(&details.transcriptBody, &details.transcriptProvider), "расшифровка не сохранена")

	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT body, provider FROM summaries WHERE meeting_id = $1", meetingID).
		Scan(&details.summaryBody, &details.summaryProvider), "выжимка не сохранена")

	return details
}

// loadStatusEvents читает историю переходов задачи общим механизмом.
func loadStatusEvents(t *testing.T, dsn, taskID string) []testdb.StatusEvent {
	t.Helper()

	db := openTestDBOrFail(t, dsn)
	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	events, err := testdb.EventsOf(ctx, db, taskID)
	require.NoError(t, err)
	require.NotEmpty(t, events, "история переходов пуста")

	return events
}

// assertStatusChain проверяет порядок ожидаемых статусов в истории и непрерывность переходов: каждый
// следующий начинается там, где закончился предыдущий. Пропущенный или переписанный переход виден.
func assertStatusChain(t *testing.T, events []testdb.StatusEvent, want []string) {
	t.Helper()

	for i := 1; i < len(events); i++ {
		if events[i].From != "" {
			assert.Equal(t, events[i-1].To, events[i].From,
				"переход %d начинается не с предыдущего статуса: %+v", i, events)
		}
	}

	position := 0

	for _, event := range events {
		if position < len(want) && event.To == want[position] {
			position++
		}
	}

	assert.Equal(t, len(want), position, "цепочка переходов неполна: %+v", events)
}

// cleanupMeeting убирает созданную прогоном пару «встреча и учётная запись»: содержимое, задачи,
// результаты и история снимаются каскадом.
func cleanupMeeting(t *testing.T, dsn, login, meetingID string) {
	t.Helper()

	db := openTestDBOrFail(t, dsn)
	defer func() { _ = db.Close() }() //nolint:errdiscarded // Ресурс закрывают в уборке, ошибке реагировать нечем.

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if meetingID != "" {
		_, err := db.ExecContext(ctx, "DELETE FROM meetings WHERE id = $1", meetingID)
		require.NoError(t, err, "встреча не удалена")
	}

	if _, err := db.ExecContext(ctx, "DELETE FROM users WHERE login = $1", login); err != nil {
		t.Errorf("учётная запись %s не удалена: %v", login, err)
	}
}

// openTestDBOrFail открывает подключение к тестовой базе с сообщением о причине неудачи.
func openTestDBOrFail(t *testing.T, dsn string) *sql.DB {
	t.Helper()

	db, err := openTestDB(dsn)
	require.NoErrorf(t, err, "подключение к тестовой базе не удалось: %s", database.RedactDSN(dsn))

	return db
}
