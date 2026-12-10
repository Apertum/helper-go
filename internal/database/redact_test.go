package database

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactDSN(t *testing.T) {
	t.Parallel()

	const (
		wantFull    = "host=localhost port=5432 database=helper"
		password    = "secretpass"
		quotedPass  = "p a s s"
		wantNoPort  = "host=db.internal database=helper"
		wantMinimal = "host=10.0.0.5 port=6432"
	)

	tests := []struct {
		name   string
		dsn    string
		want   string
		denied []string
	}{
		{
			name:   "URL с паролем и параметрами",
			dsn:    "postgres://app:" + password + "@localhost:5432/helper?sslmode=disable",
			want:   wantFull,
			denied: []string{password, "app@", "sslmode"},
		},
		{
			name:   "URL без порта",
			dsn:    "postgres://app@" + "db.internal" + "/helper",
			want:   wantNoPort,
			denied: []string{"app@"},
		},
		{
			name:   "URL с именем базы в query",
			dsn:    "postgres://app:pwd@10.0.0.5:6432?dbname=helper&sslmode=require",
			want:   "host=10.0.0.5 port=6432 database=helper",
			denied: []string{"pwd", "sslmode"},
		},
		{
			name:   "keyword/value с паролем",
			dsn:    "host=localhost port=5432 dbname=helper user=app password=" + password + " sslmode=disable",
			want:   wantFull,
			denied: []string{password, "user=", "sslmode"},
		},
		{
			name:   "keyword/value с паролем в кавычках",
			dsn:    "host=localhost port=5432 dbname=helper password='" + quotedPass + "'",
			want:   wantFull,
			denied: []string{quotedPass, "password="},
		},
		{
			name:   "keyword/value без пароля и имени базы",
			dsn:    "host=10.0.0.5 port=6432 user=app",
			want:   wantMinimal,
			denied: []string{"user="},
		},
		{
			name:   "значение без разделения",
			dsn:    "не-строка-подключения",
			want:   unknownDSN,
			denied: []string{"не-строка-подключения"},
		},
		{
			name:   "пустая строка",
			dsn:    "",
			want:   unknownDSN,
			denied: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := RedactDSN(tc.dsn)

			assert.Equal(t, tc.want, got)

			for _, denied := range tc.denied {
				assert.NotContains(t, got, denied)
			}
		})
	}
}
