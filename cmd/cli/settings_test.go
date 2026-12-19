package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Настройки выбираются одним порядком источников на весь запуск; ошибка в собственной конфигурации должна
// быть названа до любых обращений к сети.

func TestSettingsPreferEnvironmentOverFlag(t *testing.T) {
	t.Setenv(envAPIAddress, "http://127.0.0.1:9099")
	t.Setenv(envLogin, "из-переменной")

	values, err := resolveSettings("http://127.0.0.1:9090", true, "из-флага", true)
	require.NoError(t, err)

	assert.Equal(t, "http://127.0.0.1:9099", values.apiAddress)
	assert.Equal(t, "из-переменной", values.login)
}

// Флаг, равный значению по умолчанию и не переданный явно, явным не считается: источник значения в тексте
// отказа должен называться честно.
func TestUnsetFlagIsNotAnExplicitSource(t *testing.T) {
	t.Setenv(envAPIAddress, "")
	t.Setenv(envLogin, "")

	value, source := addressSetting.pick("", false, defaultAPIAddress)

	assert.Equal(t, defaultAPIAddress, value)
	assert.Equal(t, "значением по умолчанию", source)

	_, source = addressSetting.pick("", true, defaultAPIAddress)
	assert.Equal(t, "флагом "+flagAPIAddress, source)

	value, source = addressSetting.pick("http://127.0.0.1:9099", false, defaultAPIAddress)
	assert.Equal(t, "http://127.0.0.1:9099", value)
	assert.Equal(t, "переменной окружения "+envAPIAddress, source)
}

func TestDefaultAddressIsUsedWhenNothingIsSet(t *testing.T) {
	t.Setenv(envAPIAddress, "")
	t.Setenv(envLogin, "")

	values, err := resolveSettings("", false, "", false)
	require.NoError(t, err)

	assert.Equal(t, defaultAPIAddress, values.apiAddress)
	assert.Empty(t, values.login, "логин нужен только входу и регистрации")
}

func TestInvalidAddressNamesSettingAndSource(t *testing.T) {
	t.Setenv(envAPIAddress, "")
	t.Setenv(envLogin, "")

	_, err := resolveSettings("localhost:8080", true, "", false)
	require.Error(t, err)

	assert.Contains(t, err.Error(), envAPIAddress)
	assert.Contains(t, err.Error(), flagAPIAddress)
	assert.Contains(t, err.Error(), "флагом")
	assert.Contains(t, err.Error(), "localhost:8080")
}

func TestAddressIsNormalizedOrRejected(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		value   string
		wanted  string
		wantErr bool
	}{
		{name: "адрес с портом", value: "http://127.0.0.1:8080", wanted: "http://127.0.0.1:8080"},
		{name: "конечный слэш снят", value: "https://helper.example/ ", wanted: "https://helper.example"},
		{name: "без схемы", value: "127.0.0.1:8080", wantErr: true},
		{name: "чужая схема", value: "ftp://127.0.0.1:8080", wantErr: true},
		{name: "без хоста", value: "http://", wantErr: true},
		{name: "пустое значение", value: "", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			address, err := normalizeAddress(tc.value)

			if tc.wantErr {
				assert.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wanted, address)
		})
	}
}
