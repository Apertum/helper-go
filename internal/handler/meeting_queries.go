package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/sirupsen/logrus"

	"helper-go/internal/auth"
	"helper-go/internal/middleware"
	"helper-go/internal/models"
	"helper-go/internal/service"
)

// meetingIDParam — имя параметра пути, общего для всех действий под встречей: один источник имени для
// семи маршрутов, иначе опечатка в нём означала бы пустой идентификатор в одном маршруте из семи.
const meetingIDParam = "meetingID"

// maxQuestionBodyBytes — предел тела запроса вопроса. Он больше questionMaxLen сервиса с запасом на
// конверт JSON: вопрос в четыре байта на символ плюс ключ и скобки не должен отсекаться раньше, чем
// его оценит сервис, а без предела тело вопроса стало бы бесплатным способом выжать память.
const maxQuestionBodyBytes = 16 << 10

// Метки записей журнала: по ним строки находятся тестом и разбором журнала. Тексты вопросов, ответов,
// транскрипций и выжимок в журнал не пишутся (§19 intent.md).
const (
	listOperation       = "список встреч"
	statusOperation     = "состояние встречи"
	transcriptOperation = "транскрипция встречи"
	searchOperation     = "поиск встреч"
	retryOperation      = "повтор обработки встречи"
	deleteOperation     = "удаление встречи"
	questionOperation   = "вопрос о встрече"
)

// meetingNotFoundText — единственный текст отказа по чужой и неизвестной встрече: он не сообщает,
// существует ли такая встреча (spec `meeting-queries`).
const meetingNotFoundText = "встреча не найдена"

// questionRequest — тело запроса вопроса. Поле описано явно: принять map[string]any означало бы
// ответить клиенту раньше, чем разобрано то, что он утверждал.
type questionRequest struct {
	Question string `json:"question"`
}

// MeetingQueryService — то, что обработчику нужно от выборок и действий над сохранёнными встречами.
// Реализация — service.MeetingQueries; различение «нет встречи», «материалов нет» и «повтор не
// требуется» делает сервис, обработчик лишь оформляет ответ существующим конвертом.
type MeetingQueryService interface {
	List(ctx context.Context, userID string) (service.MeetingList, error)
	Status(ctx context.Context, meetingID, userID string) (models.MeetingStatus, error)
	Transcript(ctx context.Context, meetingID, userID string) (service.MeetingTranscript, error)
	Find(ctx context.Context, userID, keyword string) (service.MeetingMatches, error)
	Retry(ctx context.Context, meetingID, userID string) (service.MeetingRetry, error)
	Delete(ctx context.Context, meetingID, userID string) error
	Question(ctx context.Context, meetingID, userID, question string) (service.MeetingAnswer, error)
}

// MeetingQueries — обработчик выборок и действий над встречей (§7 intent.md). Приём файлов живёт в
// Meetings: у него свои лимиты слотов и разбора формы, а здесь нет ни одного принятого тела, кроме
// вопроса.
type MeetingQueries struct {
	svc MeetingQueryService
}

// NewMeetingQueries собирает обработчик над сервисом выборок.
func NewMeetingQueries(svc MeetingQueryService) *MeetingQueries {
	return &MeetingQueries{svc: svc}
}

// List отдаёт встречи автора токена: `GET /api/v1/meetings`. Ответ содержит применённый предел выдачи,
// чтобы потребитель отличил «встреч ровно столько» от «показаны первые».
func (h *MeetingQueries) List(w http.ResponseWriter, r *http.Request) {
	principal, found := queryIdentity(w, r)
	if !found {
		return
	}

	result, err := h.svc.List(r.Context(), principal.ID)
	if err != nil {
		rejectQueryFailure(w, r, listOperation, principal.ID, "", err)

		return
	}

	logrus.WithFields(queryFields(listOperation, principal.ID, "")).WithField("count", len(result.Meetings)).
		Info("список встреч выдан")

	writeQueryResult(w, listOperation, result)
}

// Status отдаёт состояние обработки встречи: `GET /api/v1/meetings/{meetingID}/status`.
func (h *MeetingQueries) Status(w http.ResponseWriter, r *http.Request) {
	principal, meetingID, found := queryMeeting(w, r)
	if !found {
		return
	}

	status, err := h.svc.Status(r.Context(), meetingID, principal.ID)
	if err != nil {
		rejectQueryFailure(w, r, statusOperation, principal.ID, meetingID, err)

		return
	}

	logrus.WithFields(queryFields(statusOperation, principal.ID, meetingID)).WithField("status", status.Status).
		Info("состояние встречи выдано")

	writeQueryResult(w, statusOperation, status)
}

// Transcript отдаёт сохранённую расшифровку: `GET /api/v1/meetings/{meetingID}/transcript`. Пока её
// нет, сервис отвечает отказом с текущим статусом — обработчик передаёт его текст как есть.
func (h *MeetingQueries) Transcript(w http.ResponseWriter, r *http.Request) {
	principal, meetingID, found := queryMeeting(w, r)
	if !found {
		return
	}

	transcript, err := h.svc.Transcript(r.Context(), meetingID, principal.ID)
	if err != nil {
		rejectQueryFailure(w, r, transcriptOperation, principal.ID, meetingID, err)

		return
	}

	logrus.WithFields(queryFields(transcriptOperation, principal.ID, meetingID)).WithField("provider", transcript.Provider).
		Info("транскрипция встречи выдана")

	writeQueryResult(w, transcriptOperation, transcript)
}

// Search ищет слово в материалах встреч автора токена: `GET /api/v1/meetings/search?keyword=`.
// Значение берётся из строки запроса и не нормализуется здесь — границы и обрезку пробелов знает
// сервис.
func (h *MeetingQueries) Search(w http.ResponseWriter, r *http.Request) {
	principal, found := queryIdentity(w, r)
	if !found {
		return
	}

	keyword := r.URL.Query().Get("keyword")

	result, err := h.svc.Find(r.Context(), principal.ID, keyword)
	if err != nil {
		rejectQueryFailure(w, r, searchOperation, principal.ID, "", err)

		return
	}

	logrus.WithFields(queryFields(searchOperation, principal.ID, "")).WithField("count", len(result.Matches)).
		Info("поиск встреч выполнен")

	writeQueryResult(w, searchOperation, result)
}

// Retry возвращает завершённую ошибкой обработку в очередь: `POST /api/v1/meetings/{meetingID}/retry`.
// Успех отдаётся тем же 200, что и прочие операции: повтор становится новой очередью той же задачи, а
// не новым ресурсом.
func (h *MeetingQueries) Retry(w http.ResponseWriter, r *http.Request) {
	principal, meetingID, found := queryMeeting(w, r)
	if !found {
		return
	}

	result, err := h.svc.Retry(r.Context(), meetingID, principal.ID)
	if err != nil {
		rejectQueryFailure(w, r, retryOperation, principal.ID, meetingID, err)

		return
	}

	fields := queryFields(retryOperation, principal.ID, meetingID)
	fields["task_id"] = result.TaskID
	fields["status"] = result.Status

	logrus.WithFields(fields).Info("обработка встречи поставлена в очередь заново")

	writeQueryResult(w, retryOperation, result)
}

// Delete удаляет встречу вместе со всеми её связанными записями: `DELETE /api/v1/meetings/{meetingID}`.
// Успех — 204 без тела: возвращать после удаления нечего, а тело обязывало бы клиента разбирать
// ответ несуществующей встречи.
func (h *MeetingQueries) Delete(w http.ResponseWriter, r *http.Request) {
	principal, meetingID, found := queryMeeting(w, r)
	if !found {
		return
	}

	if err := h.svc.Delete(r.Context(), meetingID, principal.ID); err != nil {
		rejectQueryFailure(w, r, deleteOperation, principal.ID, meetingID, err)

		return
	}

	logrus.WithFields(queryFields(deleteOperation, principal.ID, meetingID)).
		Info("встреча удалена вместе со связанными записями")

	w.WriteHeader(http.StatusNoContent)
}

// Question отвечает на вопрос по сохранённым материалам встречи:
// `POST /api/v1/meetings/{meetingID}/question`. Тело разбирается с запретом неизвестных полей:
// опечатка в имени поля не должна превращаться в пустой вопрос, на который модель ответила бы чем
// попало. Ни вопрос, ни ответ не сохраняются и в журнал не попадают.
func (h *MeetingQueries) Question(w http.ResponseWriter, r *http.Request) {
	principal, meetingID, found := queryMeeting(w, r)
	if !found {
		return
	}

	question, ok := decodeQuestionBody(w, r)
	if !ok {
		return
	}

	answer, err := h.svc.Question(r.Context(), meetingID, principal.ID, question)
	if err != nil {
		rejectQueryFailure(w, r, questionOperation, principal.ID, meetingID, err)

		return
	}

	logrus.WithFields(queryFields(questionOperation, principal.ID, meetingID)).
		WithField("answer_bytes", len(answer.Answer)).
		Info("ответ на вопрос о встрече выдан")

	writeQueryResult(w, questionOperation, answer)
}

// queryIdentity — автор токена. Middleware требует токен на всём префиксе, но проверка остаётся в
// обработчике: без неё ноль в идентификаторе ушёл бы в выборку.
func queryIdentity(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	principal, found := middleware.Identity(r.Context())
	if !found {
		middleware.WriteFailure(w, http.StatusUnauthorized, middleware.AuthenticationErrorCode,
			middleware.AuthenticationFailureText)

		return auth.Principal{}, false
	}

	return principal, true
}

// queryMeeting — автор токена и идентификатор встречи из пути. Пустой идентификатор маршрутом не
// создаётся, поэтому отдельной проверки формы ему нет.
func queryMeeting(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	principal, found := queryIdentity(w, r)
	if !found {
		return auth.Principal{}, "", false
	}

	return principal, strings.TrimSpace(chi.URLParam(r, meetingIDParam)), true
}

// queryFields — общий набор полей журнала выборок: вид операции ищет тест и разбор журнала,
// идентификаторы находят строку в потоке записей; содержимого встреч здесь нет намеренно.
func queryFields(operation, userID, meetingID string) logrus.Fields {
	fields := logrus.Fields{fieldOperation: operation, fieldUserID: userID}
	if meetingID != "" {
		fields["meeting_id"] = meetingID
	}

	return fields
}

// rejectQueryFailure оформляет отказ: тексты правил открыты клиенту, недоступная встреча отвечает
// общим текстом без признаков её существования, сбой зависимости прячется в журнал (§15 intent.md).
func rejectQueryFailure(w http.ResponseWriter, r *http.Request, operation, userID, meetingID string, cause error) {
	switch {
	case errors.Is(cause, service.ErrInvalidKeyword), errors.Is(cause, service.ErrInvalidQuestion):
		warnQuery(operation, userID, meetingID, "запрос отклонён по форме", cause)

		rejectValidation(w, cause)
	case errors.Is(cause, service.ErrMeetingNotFound):
		warnQuery(operation, userID, meetingID, "запрос отклонён: встреча недоступна", cause)

		middleware.WriteFailure(w, http.StatusNotFound, middleware.NotFoundCode, meetingNotFoundText)
	case errors.Is(cause, service.ErrMaterialsNotReady), errors.Is(cause, service.ErrRetryNotNeeded):
		warnQuery(operation, userID, meetingID, "запрос отклонён: состояние встречи не подходит", cause)

		middleware.WriteFailure(w, http.StatusConflict, middleware.ConflictCode, cause.Error())
	default:
		internalFailure(w, r, operation, cause)
	}
}

// warnQuery пишет отказ уровня предупреждения: сам по себе он не авария, а проверка доступа.
func warnQuery(operation, userID, meetingID, reason string, cause error) {
	logrus.WithError(cause).WithFields(queryFields(operation, userID, meetingID)).
		Warn(operation + ": " + reason)
}

// writeQueryResult отдаёт тело успеха; ошибку сериализации скрыть нельзя — она остаётся в журнале.
func writeQueryResult(w http.ResponseWriter, operation string, body any) {
	if err := middleware.WriteJSON(w, http.StatusOK, body); err != nil {
		logrus.WithError(err).WithField(fieldOperation, operation).
			Error("не удалось отправить результат выборки")
	}
}

// decodeQuestionBody разбирает тело вопроса, отбрасывая неизвестные поля; при неудаче отвечает 400 и
// возвращает false, чтобы обработчик не продолжал работу с пустым вопросом.
func decodeQuestionBody(w http.ResponseWriter, r *http.Request) (string, bool) {
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxQuestionBodyBytes))
	decoder.DisallowUnknownFields()

	var body questionRequest

	if err := decoder.Decode(&body); err != nil {
		logrus.WithError(err).WithField(fieldOperation, questionOperation).
			Warn("тело вопроса отклонено")

		middleware.WriteFailure(w, http.StatusBadRequest, middleware.ValidationErrorCode,
			"тело запроса должно быть корректным JSON с полем question")

		return "", false
	}

	return body.Question, true
}
