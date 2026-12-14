package javdb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

const (
	cookieCloudAutofilmMarker     = "javdb-origin-v1"
	cookieFingerprintDomainPrefix = "autofilm-javdb-cookie-v1\n"
	cookieFingerprintHexLength    = 64
	sessionRequestIDHexLength     = 32
	maxJSSafeInteger              = int64(9007199254740991) // 2^53 - 1
)

var (
	// ErrCookieCloudUnavailable 表示 CookieCloud 网络不可达、超时或返回非 200 / 异常响应。
	ErrCookieCloudUnavailable = errors.New("javdb: cookiecloud unavailable")
	// ErrCookieCloudDecryptFailed 表示 CookieCloud 密文解密或明文 JSON 解析失败。
	ErrCookieCloudDecryptFailed = errors.New("javdb: cookiecloud decrypt failed")
	// ErrCookieCloudOwnershipInvalid 表示 CookieCloud 记录不满足 autofilm="javdb-origin-v1" 或域名归属不匹配。
	ErrCookieCloudOwnershipInvalid = errors.New("javdb: cookiecloud ownership invalid")
	// ErrCookieCloudFingerprintConflict 表示同一 (domain, path, name, hostOnly) 键存在不同 value 冲突。
	ErrCookieCloudFingerprintConflict = errors.New("javdb: cookiecloud fingerprint conflict")
	// ErrCookieCloudCookiesExpired 表示专用记录合法且解密成功，但适用原站的 Cookie 均已过期。
	ErrCookieCloudCookiesExpired = errors.New("javdb: cookiecloud cookies expired")
)

func normalizeOriginHost(origin string) (string, error) {
	trimmed := strings.TrimSpace(origin)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty origin", ErrCookieCloudOwnershipInvalid)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("%w: invalid origin", ErrCookieCloudOwnershipInvalid)
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return "", fmt.Errorf("%w: empty origin host", ErrCookieCloudOwnershipInvalid)
	}
	return host, nil
}

func normalizeOriginURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "https://javdb.com", nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid JavDB origin URL")
	}
	host := strings.ToLower(parsed.Host)
	return parsed.Scheme + "://" + host, nil
}

func cookieMatchesOriginHost(rawDomain, originHost string) bool {
	lowerRaw := strings.ToLower(strings.TrimSpace(rawDomain))
	if lowerRaw == "" || originHost == "" {
		return false
	}
	return lowerRaw == originHost || lowerRaw == "."+originHost
}

func cookieHostOnlyFlag(rawDomain string, hostOnly *bool) string {
	if hostOnly != nil {
		if *hostOnly {
			return "1"
		}
		return "0"
	}
	if strings.HasPrefix(strings.TrimSpace(rawDomain), ".") {
		return "0"
	}
	return "1"
}

func cookieHostOnlyBool(rawDomain string, hostOnly *bool) bool {
	if hostOnly != nil {
		return *hostOnly
	}
	return !strings.HasPrefix(strings.TrimSpace(rawDomain), ".")
}

// CookieFingerprintV1FromMap 按契约 cookie_fingerprint_v1 对 CookieCloud 的 cookie_data 计算指纹。
// 必须在过期过滤之前调用；仅纳入匹配 origin（host 或 .host）的条目，存在键冲突时报错拒绝。
func CookieFingerprintV1FromMap(byDomain map[string][]cookieCloudCookie, origin string) (string, error) {
	fp, _, err := cookieFingerprintV1FromMap(byDomain, origin)
	return fp, err
}

func cookieFingerprintV1FromMap(byDomain map[string][]cookieCloudCookie, origin string) (string, int, error) {
	originHost, err := normalizeOriginHost(origin)
	if err != nil {
		return "", 0, err
	}
	if len(byDomain) == 0 {
		return "", 0, fmt.Errorf("%w: no cookies for origin", ErrCookieCloudOwnershipInvalid)
	}
	var flattened []cookieCloudCookie
	for domainKey, entries := range byDomain {
		for _, entry := range entries {
			item := entry
			if strings.TrimSpace(item.Domain) == "" {
				item.Domain = domainKey
			}
			flattened = append(flattened, item)
		}
	}
	return cookieFingerprintV1FromList(flattened, originHost)
}

// CookieFingerprintV1FromList 按契约 cookie_fingerprint_v1 对 Cookie 列表计算指纹。
func CookieFingerprintV1FromList(entries []cookieCloudCookie, origin string) (string, error) {
	originHost, err := normalizeOriginHost(origin)
	if err != nil {
		return "", err
	}
	fp, _, err := cookieFingerprintV1FromList(entries, originHost)
	return fp, err
}

func cookieFingerprintV1FromList(entries []cookieCloudCookie, originHost string) (string, int, error) {
	type key4 struct {
		domain   string
		path     string
		name     string
		hostOnly string
	}

	seen := make(map[key4]string, len(entries))
	matchedCount := 0

	for _, entry := range entries {
		rawDomain := strings.TrimSpace(entry.Domain)
		if !cookieMatchesOriginHost(rawDomain, originHost) {
			continue
		}
		if entry.Name == "" {
			continue
		}
		matchedCount++

		domain := strings.ToLower(strings.TrimPrefix(rawDomain, "."))
		cookiePath := entry.Path
		if cookiePath == "" {
			cookiePath = "/"
		}
		hostOnly := cookieHostOnlyFlag(rawDomain, entry.HostOnly)
		k := key4{
			domain:   domain,
			path:     cookiePath,
			name:     entry.Name,
			hostOnly: hostOnly,
		}
		if prevValue, exists := seen[k]; exists {
			if prevValue != entry.Value {
				return "", matchedCount, fmt.Errorf("%w: conflicting cookie values for (%s, %s, %s, %s)",
					ErrCookieCloudFingerprintConflict, k.domain, k.path, k.name, k.hostOnly)
			}
			continue
		}
		seen[k] = entry.Value
	}

	if matchedCount == 0 || len(seen) == 0 {
		return "", 0, fmt.Errorf("%w: no cookies matching origin", ErrCookieCloudOwnershipInvalid)
	}

	tuples := make([][]string, 0, len(seen))
	for k, val := range seen {
		tuples = append(tuples, []string{k.domain, k.path, k.name, k.hostOnly, val})
	}

	sort.Slice(tuples, func(i, j int) bool {
		a, b := tuples[i], tuples[j]
		for idx := 0; idx < 5; idx++ {
			if a[idx] != b[idx] {
				return a[idx] < b[idx]
			}
		}
		return false
	})

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(tuples); err != nil {
		return "", matchedCount, fmt.Errorf("encode canonical cookie fingerprint JSON: %w", err)
	}
	canonicalJSON := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))

	sum := sha256.New()
	_, _ = sum.Write([]byte(cookieFingerprintDomainPrefix))
	_, _ = sum.Write(canonicalJSON)
	return hex.EncodeToString(sum.Sum(nil)), matchedCount, nil
}

func isLowerHex(s string, expectedLen int) bool {
	if len(s) != expectedLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func shortFingerprint(fp string) string {
	if len(fp) <= 12 {
		return fp
	}
	return fp[:12]
}
