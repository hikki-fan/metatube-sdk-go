package envconfig

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	EnvJavDBAutoFilmBaseURL      = "MT_JAVDB_AUTOFILM_BASE_URL"
	EnvJavDBAutoFilmRefreshToken = "MT_JAVDB_AUTOFILM_REFRESH_TOKEN"
	EnvJavDBCallbackToken        = "MT_JAVDB_CALLBACK_TOKEN"
	EnvJavDBRecoveryWait         = "MT_JAVDB_RECOVERY_WAIT"
	EnvJavDBRecoveryBudget       = "MT_JAVDB_RECOVERY_BUDGET"

	DefaultJavDBRecoveryWait   = 75 * time.Second
	DefaultJavDBRecoveryBudget = 92 * time.Second
)

// ErrJavDBSessionConfigInvalid 表示 MT_JAVDB_* 会话恢复联动环境变量配置非法或不完整。
var ErrJavDBSessionConfigInvalid = errors.New("invalid JavDB session recovery env configuration")

// JavDBSessionConfigState 表示进程级 MT_JAVDB_* 联动配置的解析状态。
type JavDBSessionConfigState uint8

const (
	JavDBSessionConfigDisabled JavDBSessionConfigState = iota
	JavDBSessionConfigEnabled
	JavDBSessionConfigInvalid
)

func (s JavDBSessionConfigState) String() string {
	switch s {
	case JavDBSessionConfigEnabled:
		return "enabled"
	case JavDBSessionConfigInvalid:
		return "invalid"
	default:
		return "disabled"
	}
}

// JavDBSessionConfig 保存解析后的进程级 JavDB 会话联动配置。
// Err 仅包含脱敏错误描述，严禁包含令牌或原始 URL 细节。
type JavDBSessionConfig struct {
	State                JavDBSessionConfigState
	AutoFilmBaseURL      string
	AutoFilmRefreshToken string
	CallbackToken        string
	RecoveryWait         time.Duration
	RecoveryBudget       time.Duration
	Err                  error
}

// Enabled 返回远程 AutoFilm 会话恢复联动是否合法启用。
func (c JavDBSessionConfig) Enabled() bool {
	return c.State == JavDBSessionConfigEnabled
}

// Invalid 返回配置是否处于非法/不完整状态（应降级关闭远程联动但不阻断启动）。
func (c JavDBSessionConfig) Invalid() bool {
	return c.State == JavDBSessionConfigInvalid
}

// LoadJavDBSessionConfig 显式读取当前进程环境变量并解析 MT_JAVDB_* 配置。
func LoadJavDBSessionConfig() JavDBSessionConfig {
	env := make(map[string]string, 5)
	for _, key := range []string{
		EnvJavDBAutoFilmBaseURL,
		EnvJavDBAutoFilmRefreshToken,
		EnvJavDBCallbackToken,
		EnvJavDBRecoveryWait,
		EnvJavDBRecoveryBudget,
	} {
		if val, ok := os.LookupEnv(key); ok {
			env[key] = val
		}
	}
	return ParseJavDBSessionConfigFromMap(env)
}

// ParseJavDBSessionConfigFromMap 从自定义环境变量映射解析 MT_JAVDB_* 配置（供单测与显式加载共用）。
// 区分三种状态：
//   - 全空关闭（URL 与双向令牌均为空） -> JavDBSessionConfigDisabled
//   - 配置非法或不完整（任一缺失、URL 非法、令牌非法或相同、超时配置非法） -> JavDBSessionConfigInvalid
//   - 合法启用 -> JavDBSessionConfigEnabled
func ParseJavDBSessionConfigFromMap(env map[string]string) JavDBSessionConfig {
	lookup := func(target string) string {
		if len(env) == 0 {
			return ""
		}
		if v, ok := env[target]; ok {
			return strings.TrimSpace(v)
		}
		for k, v := range env {
			if strings.EqualFold(k, target) {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}

	baseURL := lookup(EnvJavDBAutoFilmBaseURL)
	refreshToken := lookup(EnvJavDBAutoFilmRefreshToken)
	callbackToken := lookup(EnvJavDBCallbackToken)
	waitRaw := lookup(EnvJavDBRecoveryWait)
	budgetRaw := lookup(EnvJavDBRecoveryBudget)

	cfg := JavDBSessionConfig{
		State:          JavDBSessionConfigDisabled,
		RecoveryWait:   DefaultJavDBRecoveryWait,
		RecoveryBudget: DefaultJavDBRecoveryBudget,
	}

	waitDur, waitErr := parseOptionalPositiveDuration(waitRaw, DefaultJavDBRecoveryWait)
	budgetDur, budgetErr := parseOptionalPositiveDuration(budgetRaw, DefaultJavDBRecoveryBudget)
	if waitErr == nil {
		cfg.RecoveryWait = waitDur
	}
	if budgetErr == nil {
		cfg.RecoveryBudget = budgetDur
	}

	// 契约 4.2：所有相关 URL 和令牌均为空时静默关闭联动。
	if baseURL == "" && refreshToken == "" && callbackToken == "" {
		return cfg
	}

	// 启用路径下，超时参数非法同样视为配置错误（脱敏，不泄露原值）。
	if waitErr != nil {
		cfg.State = JavDBSessionConfigInvalid
		cfg.Err = fmt.Errorf("%w: invalid %s", ErrJavDBSessionConfigInvalid, EnvJavDBRecoveryWait)
		return cfg
	}
	if budgetErr != nil {
		cfg.State = JavDBSessionConfigInvalid
		cfg.Err = fmt.Errorf("%w: invalid %s", ErrJavDBSessionConfigInvalid, EnvJavDBRecoveryBudget)
		return cfg
	}

	if baseURL == "" || refreshToken == "" || callbackToken == "" {
		cfg.State = JavDBSessionConfigInvalid
		cfg.Err = fmt.Errorf("%w: incomplete AutoFilm session recovery settings", ErrJavDBSessionConfigInvalid)
		return cfg
	}

	normalizedBaseURL, urlErr := validateJavDBInternalBaseURL(baseURL)
	if urlErr != nil {
		cfg.State = JavDBSessionConfigInvalid
		cfg.Err = urlErr
		return cfg
	}
	if !isValidJavDBInternalToken(refreshToken) {
		cfg.State = JavDBSessionConfigInvalid
		cfg.Err = fmt.Errorf("%w: invalid %s", ErrJavDBSessionConfigInvalid, EnvJavDBAutoFilmRefreshToken)
		return cfg
	}
	if !isValidJavDBInternalToken(callbackToken) {
		cfg.State = JavDBSessionConfigInvalid
		cfg.Err = fmt.Errorf("%w: invalid %s", ErrJavDBSessionConfigInvalid, EnvJavDBCallbackToken)
		return cfg
	}
	if subtle.ConstantTimeCompare([]byte(refreshToken), []byte(callbackToken)) == 1 {
		cfg.State = JavDBSessionConfigInvalid
		cfg.Err = fmt.Errorf("%w: refresh token and callback token must differ", ErrJavDBSessionConfigInvalid)
		return cfg
	}

	cfg.State = JavDBSessionConfigEnabled
	cfg.AutoFilmBaseURL = normalizedBaseURL
	cfg.AutoFilmRefreshToken = refreshToken
	cfg.CallbackToken = callbackToken
	return cfg
}

func parseOptionalPositiveDuration(raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback, errors.New("invalid duration")
	}
	return d, nil
}

func validateJavDBInternalBaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: invalid %s", ErrJavDBSessionConfigInvalid, EnvJavDBAutoFilmBaseURL)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%w: unsupported scheme in %s", ErrJavDBSessionConfigInvalid, EnvJavDBAutoFilmBaseURL)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: %s must not contain userinfo, query or fragment", ErrJavDBSessionConfigInvalid, EnvJavDBAutoFilmBaseURL)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("%w: %s must be a root URL", ErrJavDBSessionConfigInvalid, EnvJavDBAutoFilmBaseURL)
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func isValidJavDBInternalToken(token string) bool {
	if len(token) < 32 || len(token) > 128 {
		return false
	}
	for i := 0; i < len(token); i++ {
		ch := token[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		isSafePunct := ch == '-' || ch == '_' || ch == '~' || ch == '.'
		if !isAlphaNum && !isSafePunct {
			return false
		}
	}
	return true
}
