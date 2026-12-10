package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"helper-go/internal/models"
)

// likeEscapeChar — символ экранирования подстановок `LIKE`/`ILIKE`. Он передаётся параметром, а не
// литералом в тексте запроса: так сопоставление не зависит от `standard_conforming_strings` и от того,
// как драйвер экранирует обратный слеш.
const likeEscapeChar = `\`

// Границы фрагмента текста поиска (§12 intent.md). Мера — в символах, а не в байтах, иначе
// многосимвольная буква оказалась бы обрезанной посередине.
const (
	searchFragmentRunes     = 200
	searchFragmentLeadRunes = 40
)

// Выборки результатов обработки. Принадлежность встроена в каждый запрос: отдельного метода чтения
// встречи без фильтра по владельцу в этом файле нет, поэтому отказ неотличим от отсутствия встречи.
// Статус присоединяется внутренним соединением — встреча без задачи невозможна по построению
// (`CreateWithContentAndTask`), а «встреча без статуса» была бы состоянием, которого в системе нет.
const (
	listMeetingsSQL = `
		SELECT m.id, m.source_name, m.created_at, t.status, COALESCE(su.body, '')
		FROM meetings AS m
		JOIN processing_tasks AS t ON t.meeting_id = m.id
		LEFT JOIN summaries AS su ON su.meeting_id = m.id
		WHERE m.user_id = $1
		ORDER BY m.created_at DESC
		LIMIT $2`
	statusByUserSQL = `
		SELECT m.id, t.status, m.created_at, t.updated_at, COALESCE(t.fail_reason, '')
		FROM meetings AS m
		JOIN processing_tasks AS t ON t.meeting_id = m.id
		WHERE m.id = $1 AND m.user_id = $2`
	materialsByUserSQL = `
		SELECT m.id, t.status, COALESCE(tr.body, ''), COALESCE(tr.provider, ''), tr.created_at, COALESCE(su.body, '')
		FROM meetings AS m
		JOIN processing_tasks AS t ON t.meeting_id = m.id
		LEFT JOIN transcripts AS tr ON tr.meeting_id = m.id
		LEFT JOIN summaries AS su ON su.meeting_id = m.id
		WHERE m.id = $1 AND m.user_id = $2`
	// deleteMeetingSQL — единственное удаление встречи: содержимое, задача, история статусов,
	// транскрипция и выжимка уходят по `ON DELETE CASCADE` внутри этого же запроса, то есть атомарно
	// (§11). Повторять каскад отдельными `DELETE` означало бы всякий раз не забыть новую связанную
	// таблицу.
	deleteMeetingSQL = `DELETE FROM meetings WHERE id = $1 AND user_id = $2`
)

// likeEscaper сворачивает подстановки значения в обычные символы: без него «100%» из запроса поиска
// означало бы «показать все мои встречи».
var likeEscaper = strings.NewReplacer(likeEscapeChar, likeEscapeChar+likeEscapeChar, "%", likeEscapeChar+"%", "_", likeEscapeChar+"_")

// searchFragmentSQL — выражение, оставляющее фрагмент текста вокруг первого регистронезависимого
// вхождения: перед ним сохраняется searchFragmentLeadRunes символов, всего не больше
// searchFragmentRunes, а обрезка слева помечается многоточием. Пустая строка означает, что вхождения
// в этом тексте нет. Выражение применяется и к выжимке, и к транскрипции, поэтому собирается
// функцией, а не переписывается дважды.
func searchFragmentSQL(column string) string {
	text := "COALESCE(" + column + ", '')"
	position := "strpos(lower(" + text + "), lower($3))"

	return fmt.Sprintf("CASE WHEN %[1]s = 0 THEN '' WHEN %[1]s <= %[3]d THEN left(%[2]s, %[4]d) "+
		"ELSE '…' || substr(%[2]s, %[1]s - %[3]d, %[4]d) END", position, text, searchFragmentLeadRunes, searchFragmentRunes)
}

// searchMeetingsSQL — поиск по текстам сохранённых транскрипций и выжимок (§12 intent.md): встречи
// автора сужаются индексом `meetings_user_id_created_at_idx`, связанные строки читаются по первичным
// ключам, регистронезависимое вхождение проверяется уже по отфильтрованным строкам. Встреча отдаётся
// один раз: фрагмент берётся из выжимки как более короткий материал, а если слова в ней нет — из
// транскрипции. Аргументы: владелец, шаблон, исходное слово, предел выдачи, символ экранирования.
var searchMeetingsSQL = fmt.Sprintf(`
		SELECT meeting_id, created_at, status,
		       COALESCE(NULLIF(summary_excerpt, ''), NULLIF(transcript_excerpt, ''), '') AS excerpt
		FROM (
			SELECT m.id AS meeting_id, m.created_at, t.status,
			       %s AS summary_excerpt,
			       %s AS transcript_excerpt
			FROM meetings AS m
			JOIN processing_tasks AS t ON t.meeting_id = m.id
			LEFT JOIN transcripts AS tr ON tr.meeting_id = m.id
			LEFT JOIN summaries AS su ON su.meeting_id = m.id
			WHERE m.user_id = $1
			  AND (COALESCE(tr.body, '') ILIKE $2 ESCAPE $5 OR COALESCE(su.body, '') ILIKE $2 ESCAPE $5)
		) AS matched
		ORDER BY created_at DESC
		LIMIT $4`, searchFragmentSQL("su.body"), searchFragmentSQL("tr.body"))

// ListForUser читает встречи автора токена от новой к старой, не больше limit штук, вместе с текущим
// статусом и выжимкой, если она уже получена (§7 intent.md). Пустой список — обычное состояние
// нового пользователя, а не ошибка.
func (r *Meetings) ListForUser(ctx context.Context, userID string, limit int) ([]models.MeetingListItem, error) {
	rows, err := r.db.QueryContext(ctx, listMeetingsSQL, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("чтение списка встреч: %w", err)
	}

	defer func() { _ = rows.Close() }() //nolint:errdiscarded // Ответ выбран до конца, ошибке закрытия реагировать нечем.

	var items []models.MeetingListItem

	for rows.Next() {
		var item models.MeetingListItem

		if err = rows.Scan(&item.MeetingID, &item.SourceName, &item.CreatedAt, &item.Status, &item.SummaryBody); err != nil {
			return nil, fmt.Errorf("чтение списка встреч: %w", err)
		}

		items = append(items, item)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение списка встреч: %w", err)
	}

	return items, nil
}

// StatusForUser читает состояние обработки встречи её владельцем: статус задачи, дату создания
// встречи, дату последней перемены статуса и причину отказа, если он был (§7 intent.md).
func (r *Meetings) StatusForUser(ctx context.Context, meetingID, userID string) (models.MeetingStatus, error) {
	var status models.MeetingStatus

	err := r.db.QueryRowContext(ctx, statusByUserSQL, meetingID, userID).
		Scan(&status.MeetingID, &status.Status, &status.CreatedAt, &status.StatusChangedAt, &status.FailReason)
	if err != nil {
		return models.MeetingStatus{}, notFoundOrError(err, "чтение состояния встречи")
	}

	return status, nil
}

// MaterialsForUser читает сохранённые материалы встречи вместе с её статусом: одна выборка кормит и
// выдачу транскрипции, и ответ на вопрос. Пустое тело означает отсутствие записи — столбцы `body`
// объявлены `NOT NULL`, поэтому пустоту даёт только отсутствующая строка результата.
func (r *Meetings) MaterialsForUser(ctx context.Context, meetingID, userID string) (models.MeetingMaterials, error) {
	var (
		materials   models.MeetingMaterials
		transcribed sql.NullTime
	)

	err := r.db.QueryRowContext(ctx, materialsByUserSQL, meetingID, userID).
		Scan(&materials.MeetingID, &materials.Status, &materials.TranscriptBody,
			&materials.TranscriptProvider, &transcribed, &materials.SummaryBody)
	if err != nil {
		return models.MeetingMaterials{}, notFoundOrError(err, "чтение материалов встречи")
	}

	if transcribed.Valid {
		materials.TranscribedAt = transcribed.Time
	}

	return materials, nil
}

// SearchForUser ищет по встречам автора токена регистронезависимым вхождением слова в транскрипцию и
// выжимку (§12 intent.md). В шаблон значение идёт экранированным, а в вычисление позиции — как есть:
// подстановки пользователю не разрешаются, а позиция обязана искать именно введённые символы.
func (r *Meetings) SearchForUser(ctx context.Context, userID, keyword string, limit int) ([]models.MeetingMatch, error) {
	pattern := "%" + likeEscaper.Replace(keyword) + "%"

	rows, err := r.db.QueryContext(ctx, searchMeetingsSQL, userID, pattern, keyword, limit, likeEscapeChar)
	if err != nil {
		return nil, fmt.Errorf("поиск встреч: %w", err)
	}

	defer func() { _ = rows.Close() }() //nolint:errdiscarded // Ответ выбран до конца, ошибке закрытия реагировать нечем.

	var matches []models.MeetingMatch

	for rows.Next() {
		var match models.MeetingMatch

		if err = rows.Scan(&match.MeetingID, &match.CreatedAt, &match.Status, &match.Excerpt); err != nil {
			return nil, fmt.Errorf("поиск встреч: %w", err)
		}

		matches = append(matches, match)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("поиск встреч: %w", err)
	}

	return matches, nil
}

// DeleteForUser удаляет встречу её владельца вместе со всеми связанными записями. Нуль затронутых
// строк означает «такой встречи у этого пользователя нет» — чужая встреча и неизвестная отдаются
// одинаково.
func (r *Meetings) DeleteForUser(ctx context.Context, meetingID, userID string) error {
	res, err := r.db.ExecContext(ctx, deleteMeetingSQL, meetingID, userID)
	if err != nil {
		return fmt.Errorf("удаление встречи: %w", err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("проверка удаления встречи: %w", err)
	}

	if affected == 0 {
		return fmt.Errorf("удаление встречи: %w", ErrMeetingNotFound)
	}

	return nil
}

// notFoundOrError сворачивает отсутствие строки к различимой ошибке «не найдено»: чужая встреча и
// никогда не существовавшая отдаются одной ошибкой, чтобы по ответу нельзя было узнать о
// существовании чужих данных (design D9 изменений 1–3).
func notFoundOrError(err error, operation string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", operation, ErrMeetingNotFound)
	}

	return fmt.Errorf("%s: %w", operation, err)
}
