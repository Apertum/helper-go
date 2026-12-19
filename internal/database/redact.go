package database

import (
	"net/url"
	"strings"
)

// unknownDSN возвращается вместо неразобранной строки подключения: печатать её как есть нельзя —
// в ней может быть пароль.
const unknownDSN = "строка подключения не разобрана"

// RedactDSN возвращает нечувствительную часть строки подключения для логов и текстов ошибок:
// хост, порт и имя базы. Поддерживаются оба формата — URL
// (postgres://user:password@host:port/db?params) и keyword/value
// (host=localhost port=5432 dbname=db user=u password=p). Пользователь, пароль и прочие параметры
// отбрасываются.
func RedactDSN(dsn string) string {
	if strings.Contains(dsn, "://") {
		return redactURL(dsn)
	}

	return redactKeywordValue(dsn)
}

// redactURL разбирает строку подключения как URL: учётные данные и query остаются за кадром.
func redactURL(dsn string) string {
	parsed, err := url.Parse(dsn)
	//nolint:errorreturn // url.Parse включает в текст всю строку подключения с паролем: отдаём постоянное разрешение.
	if err != nil {
		return unknownDSN
	}

	name := strings.TrimPrefix(parsed.Path, "/")
	if name == "" {
		name = parsed.Query().Get("dbname")
	}

	return joinParts(parsed.Hostname(), parsed.Port(), name)
}

// redactKeywordValue разбирает формат ключей PostgreSQL («key=value», значение в одинарных кавычках
// может содержать пробелы). В результат попадают только host, port и dbname.
func redactKeywordValue(dsn string) string {
	var host, port, name string

	for pos := 0; pos < len(dsn); {
		pos = skipSpaces(dsn, pos)

		key, next, found := readKeyword(dsn, pos)
		if !found {
			return unknownDSN
		}

		value, next := readKeywordValue(dsn, next)

		switch key {
		case "host":
			host = value
		case "port":
			port = value
		case "dbname", "database":
			name = value
		default:
			// Прочие параметры — учётные данные, режим шифрования и сервисные — в разрешение адреса
			// не входят и в лог не попадают.
		}

		pos = next
	}

	return joinParts(host, port, name)
}

// skipSpaces пропускает разделители перед следующим ключом.
func skipSpaces(dsn string, pos int) int {
	for pos < len(dsn) && dsn[pos] == ' ' {
		pos++
	}

	return pos
}

// readKeyword читает имя ключа и возвращает позицию после разделителя «=». Пустое имя либо строка без
// «=» означают, что разбирать дальше нечего.
func readKeyword(dsn string, pos int) (key string, next int, found bool) {
	start := pos
	for pos < len(dsn) && dsn[pos] != '=' {
		pos++
	}

	if start == pos || pos == len(dsn) {
		return "", 0, false
	}

	return strings.ToLower(dsn[start:pos]), pos + 1, true
}

// readKeywordValue читает значение: в одинарных кавычках (оно может содержать пробелы) либо до пробела.
func readKeywordValue(dsn string, pos int) (value string, next int) {
	if pos >= len(dsn) {
		return "", pos
	}

	if dsn[pos] == '\'' {
		start := pos + 1
		pos = start

		for pos < len(dsn) && dsn[pos] != '\'' {
			pos++
		}

		value = dsn[start:pos]

		if pos < len(dsn) {
			pos++ // закрывающая кавычка
		}

		return value, pos
	}

	start := pos
	for pos < len(dsn) && dsn[pos] != ' ' {
		pos++
	}

	return dsn[start:pos], pos
}

// joinParts собирает разрешение из известной части; неизвестные поля не выдумываются.
func joinParts(host, port, name string) string {
	parts := make([]string, 0, 3)

	if host != "" {
		parts = append(parts, "host="+host)
	}

	if port != "" {
		parts = append(parts, "port="+port)
	}

	if name != "" {
		parts = append(parts, "database="+name)
	}

	if len(parts) == 0 {
		return unknownDSN
	}

	return strings.Join(parts, " ")
}
