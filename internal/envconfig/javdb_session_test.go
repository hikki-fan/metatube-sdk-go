package envconfig

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testSessionRefreshToken  = "refresh-token-0123456789abcdef0123456789"
	testSessionCallbackToken = "callback-token-fedcba9876543210fedcba987"
)

func TestParseJavDBSessionConfigFromMap_Disabled(t *testing.T) {
	cfg := ParseJavDBSessionConfigFromMap(nil)
	assert.Equal(t, JavDBSessionConfigDisabled, cfg.State)
	assert.False(t, cfg.Enabled())
	assert.False(t, cfg.Invalid())
	assert.NoError(t, cfg.Err)
	assert.Equal(t, DefaultJavDBRecoveryWait, cfg.RecoveryWait)
	assert.Equal(t, DefaultJavDBRecoveryBudget, cfg.RecoveryBudget)

	// Compose 默认占位符：URL 与令牌为空，仅携带默认等待与总预算时，仍保持静默关闭。
	cfg = ParseJavDBSessionConfigFromMap(map[string]string{
		EnvJavDBAutoFilmBaseURL:      "",
		EnvJavDBAutoFilmRefreshToken: "   ",
		EnvJavDBCallbackToken:        "",
		EnvJavDBRecoveryWait:         "75s",
		EnvJavDBRecoveryBudget:       "92s",
	})
	assert.Equal(t, JavDBSessionConfigDisabled, cfg.State)
	assert.NoError(t, cfg.Err)
	assert.Equal(t, 75*time.Second, cfg.RecoveryWait)
	assert.Equal(t, 92*time.Second, cfg.RecoveryBudget)
}

func TestParseJavDBSessionConfigFromMap_Enabled(t *testing.T) {
	cfg := ParseJavDBSessionConfigFromMap(map[string]string{
		EnvJavDBAutoFilmBaseURL:      "http://192.168.50.100:7070/",
		EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
		EnvJavDBCallbackToken:        testSessionCallbackToken,
		EnvJavDBRecoveryWait:         "60s",
		EnvJavDBRecoveryBudget:       "85s",
	})
	assert.Equal(t, JavDBSessionConfigEnabled, cfg.State)
	assert.True(t, cfg.Enabled())
	assert.False(t, cfg.Invalid())
	assert.NoError(t, cfg.Err)
	assert.Equal(t, "http://192.168.50.100:7070", cfg.AutoFilmBaseURL)
	assert.Equal(t, testSessionRefreshToken, cfg.AutoFilmRefreshToken)
	assert.Equal(t, testSessionCallbackToken, cfg.CallbackToken)
	assert.Equal(t, 60*time.Second, cfg.RecoveryWait)
	assert.Equal(t, 85*time.Second, cfg.RecoveryBudget)

	// 省略 wait/budget 时使用默认 75s / 92s。
	cfg = ParseJavDBSessionConfigFromMap(map[string]string{
		EnvJavDBAutoFilmBaseURL:      "https://autofilm.internal:7443",
		EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
		EnvJavDBCallbackToken:        testSessionCallbackToken,
	})
	assert.Equal(t, JavDBSessionConfigEnabled, cfg.State)
	assert.Equal(t, "https://autofilm.internal:7443", cfg.AutoFilmBaseURL)
	assert.Equal(t, DefaultJavDBRecoveryWait, cfg.RecoveryWait)
	assert.Equal(t, DefaultJavDBRecoveryBudget, cfg.RecoveryBudget)
}

func TestParseJavDBSessionConfigFromMap_InvalidAndSanitizedErrors(t *testing.T) {
	secretLeak := "super-secret-value-never-log-1234567890"

	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing_callback_token",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
			},
		},
		{
			name: "missing_base_url",
			env: map[string]string{
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "identical_tokens",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: secretLeak,
				EnvJavDBCallbackToken:        secretLeak,
			},
		},
		{
			name: "short_refresh_token",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: "short-secret",
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "too_long_callback_token",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        strings.Repeat("a", 129),
			},
		},
		{
			name: "unsafe_token_chars",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: strings.Repeat("x", 31) + "/",
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "url_with_userinfo",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://admin:" + secretLeak + "@127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "url_with_path",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070/api",
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "url_with_query",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070?token=" + secretLeak,
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "url_with_fragment",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070#" + secretLeak,
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "unsupported_scheme",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "ftp://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
			},
		},
		{
			name: "invalid_recovery_wait",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
				EnvJavDBRecoveryWait:         "not-a-duration-" + secretLeak,
			},
		},
		{
			name: "non_positive_recovery_budget",
			env: map[string]string{
				EnvJavDBAutoFilmBaseURL:      "http://127.0.0.1:7070",
				EnvJavDBAutoFilmRefreshToken: testSessionRefreshToken,
				EnvJavDBCallbackToken:        testSessionCallbackToken,
				EnvJavDBRecoveryBudget:       "-5s",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ParseJavDBSessionConfigFromMap(tc.env)
			assert.Equal(t, JavDBSessionConfigInvalid, cfg.State)
			assert.True(t, cfg.Invalid())
			assert.False(t, cfg.Enabled())
			require.Error(t, cfg.Err)
			assert.ErrorIs(t, cfg.Err, ErrJavDBSessionConfigInvalid)
			// 脱敏校验：绝不泄露密钥或原始敏感值。
			assert.NotContains(t, cfg.Err.Error(), secretLeak)
			assert.NotContains(t, cfg.Err.Error(), testSessionRefreshToken)
			assert.NotContains(t, cfg.Err.Error(), testSessionCallbackToken)
		})
	}
}

func TestLoadJavDBSessionConfig_ProcessEnv(t *testing.T) {
	t.Setenv(EnvJavDBAutoFilmBaseURL, "http://192.168.50.100:7070")
	t.Setenv(EnvJavDBAutoFilmRefreshToken, testSessionRefreshToken)
	t.Setenv(EnvJavDBCallbackToken, testSessionCallbackToken)
	t.Setenv(EnvJavDBRecoveryWait, "70s")
	t.Setenv(EnvJavDBRecoveryBudget, "90s")

	cfg := LoadJavDBSessionConfig()
	assert.Equal(t, JavDBSessionConfigEnabled, cfg.State)
	assert.Equal(t, "http://192.168.50.100:7070", cfg.AutoFilmBaseURL)
	assert.Equal(t, 70*time.Second, cfg.RecoveryWait)
	assert.Equal(t, 90*time.Second, cfg.RecoveryBudget)
}
