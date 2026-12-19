package models

import "time"

// Представления выборок (§6.4 и §7 intent.md): срезы сразу нескольких таблиц, поэтому ни одной
// сущности схемы они не соответствуют. Написаны так, чтобы байты принятого файла в них отсутствовали
// по построению — репозиторий их для этих выборок не читает.

// MeetingListItem — строка списка встреч: идентификатор, имя файла, дата создания, текущий статус
// обработки и краткая выжимка, если она уже получена (§7 intent.md).
type MeetingListItem struct {
	// MeetingID — идентификатор встречи.
	MeetingID string `json:"meeting_id"`
	// SourceName — имя принятого файла после нормализации.
	SourceName string `json:"source_name"`
	// CreatedAt — момент создания встречи по часам базы.
	CreatedAt time.Time `json:"created_at"`
	// Status — текущий статус задачи обработки этой встречи.
	Status string `json:"status"`
	// SummaryBody — сохранённая выжимка; пуста, пока обработка до неё не дошла.
	SummaryBody string `json:"summary"`
}

// MeetingStatus — состояние обработки встречи: статус задачи, даты создания встречи и последней
// перемены статуса и текст причины отказа (§7 intent.md).
type MeetingStatus struct {
	// MeetingID — идентификатор встречи.
	MeetingID string `json:"meeting_id"`
	// Status — текущий статус задачи обработки.
	Status string `json:"status"`
	// CreatedAt — момент создания встречи.
	CreatedAt time.Time `json:"created_at"`
	// StatusChangedAt — момент последней перемены статуса задачи по часам базы.
	StatusChangedAt time.Time `json:"status_changed_at"`
	// FailReason — текст причины отказа; пуст для всех статусов кроме TaskFailed.
	FailReason string `json:"fail_reason,omitempty"`
}

// MeetingMaterials — материалы встречи и её состояние. Одна выборка кормит и выдачу транскрипции, и
// ответ на вопрос: и там, и там нужно знать, что уже получено, а что ещё нет.
type MeetingMaterials struct {
	// MeetingID — идентификатор встречи.
	MeetingID string
	// Status — текущий статус задачи обработки: им же отвечает сервис, когда материалов нет.
	Status string
	// TranscriptBody — сохранённая транскрипция; пуста, если расшифровки нет (столбец NOT NULL,
	// пустое значение даёт только отсутствующая строка).
	TranscriptBody string
	// TranscriptProvider — реализация клиента, получившая расшифровку; пуст вместе с ней.
	TranscriptProvider string
	// TranscribedAt — момент сохранения расшифровки; нуль, если её нет.
	TranscribedAt time.Time
	// SummaryBody — сохранённая выжимка; пуста, если её нет.
	SummaryBody string
}

// HasTranscript — ответ на вопрос, есть ли у встречи расшифровка.
func (m MeetingMaterials) HasTranscript() bool { return m.TranscriptBody != "" }

// HasSummary — ответ на вопрос, есть ли у встречи выжимка.
func (m MeetingMaterials) HasSummary() bool { return m.SummaryBody != "" }

// AnswerContext — текст, по которому текстовая модель отвечает на вопрос: выжимка как более короткий и
// показательный материал, при её отсутствии — транскрипция. Пустой ответ значит «материалов нет».
func (m MeetingMaterials) AnswerContext() string {
	if m.SummaryBody != "" {
		return m.SummaryBody
	}

	return m.TranscriptBody
}

// MeetingMatch — встреча, в материалах которой нашлось искомое слово, и фрагмент текста вокруг его
// первого вхождения (§12 intent.md).
type MeetingMatch struct {
	// MeetingID — идентификатор найденной встречи.
	MeetingID string `json:"meeting_id"`
	// CreatedAt — момент создания встречи.
	CreatedAt time.Time `json:"created_at"`
	// Status — текущий статус обработки.
	Status string `json:"status"`
	// Excerpt — фрагмент сохранённого текста вокруг первого вхождения искомого слова.
	Excerpt string `json:"excerpt"`
}
