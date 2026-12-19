package main

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// Ширины колонок задаются кодом: список и поиск печатаются таблицей, а не сырым JSON, и длинная выжимка
// не должна разъезжать по ширине терминала (design D5).
const (
	cellNameRunes    = 32
	cellSummaryRunes = 48
	cellExcerptRunes = 64

	// cellGap — разделитель колонок.
	cellGap = 2

	// ellipsis — признак обрезанного значения и усечённой строки.
	ellipsis = "…"

	// stampLayout — единый формат даты в выводе утилиты: с секундами, но без пояса и наносекунд.
	stampLayout = "2006-01-02 15:04:05"
)

// column — описание колонки таблицы: заголовок и сколько мест под неё отводится.
type column struct {
	title string
	width int
}

// renderTable печатает строки фиксированной шириной по рунам: таблица должна оставаться ровной и на
// кириллице, где байтовая ширина больше видимой, и в перенаправленном выводе, где терминальных
// последовательностей быть не должно.
func renderTable(w io.Writer, columns []column, rows [][]string) {
	headings := make([]string, 0, len(columns))
	widths := make([]int, 0, len(columns))

	for _, col := range columns {
		headings = append(headings, col.title)
		widths = append(widths, col.width)
	}

	writeRow(w, headings, widths)

	for _, row := range rows {
		writeRow(w, row, widths)
	}
}

// writeRow печатает строку, дополняя каждую колонку до её ширины; последняя — без правого дополнения,
// чтобы в выводе не было хвостовых пробелов.
func writeRow(w io.Writer, cells []string, widths []int) {
	var builder strings.Builder

	for i, cell := range cells {
		value := clip(cell, widths[i])

		if i == len(cells)-1 {
			builder.WriteString(value)

			break
		}

		builder.WriteString(pad(value, widths[i]))
		builder.WriteString(strings.Repeat(" ", cellGap))
	}

	fmt.Fprintln(w, builder.String())
}

// clip обрезает значение по рунам, оставляя место на многоточие.
func clip(value string, width int) string {
	value = strings.Join(strings.Fields(value), " ")

	runes := []rune(value)
	if len(runes) <= width {
		return value
	}

	if width <= utf8.RuneCountInString(ellipsis) {
		return ellipsis
	}

	return string(runes[:width-utf8.RuneCountInString(ellipsis)]) + ellipsis
}

func pad(value string, width int) string {
	if missing := width - utf8.RuneCountInString(value); missing > 0 {
		return value + strings.Repeat(" ", missing)
	}

	return value
}

// stamp форматирует момент тем временем, которым его прислал сервис: часы в ответах серверные (UTC), и
// перевод в пояс запуска только разошёлся бы с тем, что видно в базе и журнале.
func stamp(value time.Time) string {
	if value.IsZero() {
		return "-"
	}

	return value.Format(stampLayout)
}

// label пишет пару «подпись — значение»: так выглядят ответы одиночных команд, где таблицы нет.
func label(w io.Writer, name, value string) {
	if value == "" {
		return
	}

	fmt.Fprintf(w, "%s: %s\n", name, value)
}
