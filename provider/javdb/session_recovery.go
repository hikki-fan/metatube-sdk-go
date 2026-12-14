package javdb

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/antchfx/htmlquery"
	"github.com/gocolly/colly/v2"
	"golang.org/x/net/html"
)

type javDBFailureKind string

const (
	javDBFailureNone                 javDBFailureKind = ""
	javDBFailureLoginRequired        javDBFailureKind = "login_required"
	javDBFailureForbidden            javDBFailureKind = "forbidden"
	javDBFailureInteractiveChallenge javDBFailureKind = "interactive_challenge"
	javDBFailureRateLimited          javDBFailureKind = "rate_limited"
)

type javDBResponseInspection struct {
	StatusCode int
	Kind       javDBFailureKind
	RetryAfter time.Duration
	FinalURL   string
}

type javDBAttemptOutcome struct {
	StatusCode int
	Kind       javDBFailureKind
	RetryAfter time.Duration
	Err        error
}

type managedCookieKey struct {
	urlHost   string
	jarDomain string
	path      string
	name      string
}

// managedCookieJarState 追踪已通过 CookieCloud 写入的受管 Cookie，
// 刷新时同时更新 Scraper 与 Fetcher 的 CookieJar 并清理消失的受管 Cookie。
type managedCookieJarState struct {
	mu         sync.Mutex
	generation uint64
	managed    map[managedCookieKey]struct{}
}

func (s *managedCookieJarState) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

func (s *managedCookieJarState) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generation = 0
	s.managed = nil
}

func (s *managedCookieJarState) ApplySnapshot(
	applyFn func(rawURL string, cookies []*http.Cookie) error,
	snapshot SessionSnapshot,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if snapshot.Generation > 0 && snapshot.Generation < s.generation {
		return nil
	}

	defaultHost := "javdb.com"
	if originHost, err := normalizeOriginHost(snapshot.Origin); err == nil && originHost != "" {
		defaultHost = originHost
	}

	nextManaged := make(map[managedCookieKey]struct{}, len(snapshot.Cookies))
	toSetByHost := make(map[string][]*http.Cookie)

	for i, cookie := range snapshot.Cookies {
		if cookie == nil || strings.TrimSpace(cookie.Name) == "" {
			continue
		}
		urlHost := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(cookie.Domain)), ".")
		if urlHost == "" {
			urlHost = defaultHost
		}
		cookiePath := cookie.Path
		if cookiePath == "" {
			cookiePath = "/"
		}
		isHostOnly := false
		if i < len(snapshot.HostOnly) {
			isHostOnly = snapshot.HostOnly[i]
		} else {
			isHostOnly = !strings.HasPrefix(strings.TrimSpace(cookie.Domain), ".")
		}

		cloned := *cookie
		cloned.Path = cookiePath
		if isHostOnly {
			// Go net/http/cookiejar 仅在 Cookie.Domain 为空时按 host-only 存储。
			cloned.Domain = ""
		}

		key := managedCookieKey{
			urlHost:   urlHost,
			jarDomain: cloned.Domain,
			path:      cookiePath,
			name:      cloned.Name,
		}
		nextManaged[key] = struct{}{}
		toSetByHost[urlHost] = append(toSetByHost[urlHost], &cloned)
	}

	// 对上次存在、本次已消失的受管 Cookie 写入同域名同路径过期删除条目清除残留。
	toExpireByHost := make(map[string][]*http.Cookie)
	for oldKey := range s.managed {
		if _, stillPresent := nextManaged[oldKey]; stillPresent {
			continue
		}
		toExpireByHost[oldKey.urlHost] = append(toExpireByHost[oldKey.urlHost], &http.Cookie{
			Name:    oldKey.name,
			Value:   "",
			Domain:  oldKey.jarDomain,
			Path:    oldKey.path,
			Expires: time.Unix(1, 0),
			MaxAge:  -1,
		})
	}

	for host, expired := range toExpireByHost {
		if err := applyFn("https://"+host+"/", expired); err != nil {
			return err
		}
	}
	for host, cookies := range toSetByHost {
		if err := applyFn("https://"+host+"/", cookies); err != nil {
			return err
		}
	}

	s.managed = nextManaged
	if snapshot.Generation > s.generation {
		s.generation = snapshot.Generation
	} else {
		s.generation++
	}
	return nil
}

// hasJavDBActorContent 检测 HTML 文档是否包含正常 JavDB 演员详情或演员搜索内容（供 AGY-D 演员恢复复用）。
func hasJavDBActorContent(document *html.Node) bool {
	if document == nil {
		return false
	}
	if len(htmlquery.Find(document, `//div[contains(@class,"actor-header")] | //div[contains(@class,"actor-section")] | //span[contains(@class,"actor-section-name")]`)) > 0 {
		return true
	}
	return len(htmlquery.Find(document, `//div[contains(@class,"actors")]//a[contains(@href,"/actors/")] | //div[contains(@class,"actor-item")]//a[contains(@href,"/actors/")]`)) > 0
}

var interactiveChallengeMarkers = []string{
	// Cloudflare / Turnstile
	"cf-turnstile",
	"challenges.cloudflare.com",
	"cdn-cgi/challenge-platform",
	"cf-browser-verification",
	"cf_chl_opt",
	"cf-challenge",
	"just a moment...",
	"checking your browser",
	"attention required! | cloudflare",
	// hCaptcha / reCAPTCHA
	"h-captcha",
	"hcaptcha.com/1/api.js",
	"g-recaptcha",
	"recaptcha/api.js",
	"www.google.com/recaptcha",
	// 二次验证 / OTP
	"two-factor",
	"two_factor",
	"otp_attempt",
	"authenticator code",
	"one-time password",
	"兩步驗證",
	"两步验证",
	"二步验证",
	"雙重驗證",
	"双重验证",
	// 年龄墙
	"action=\"/over18\"",
	"action='/over18'",
	"over18-modal",
	"age-verification",
	"age_verification",
	"are you at least 18",
	"over 18 years old",
	"已滿18歲",
	"已满18岁",
	"未滿18歲",
	"未满18岁",
}

func isJavDBChallengeURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	cleaned := path.Clean(strings.ToLower(parsed.Path))
	return cleaned == "/over18" || strings.HasPrefix(cleaned, "/cdn-cgi/challenge")
}

// isJavDBInteractiveChallengeHTML 检测页面 HTML 是否为明确交互式挑战或年龄墙（供电影与 AGY-D 演员共用）。
func isJavDBInteractiveChallengeHTML(body []byte, hasValidContent func(*html.Node) bool) bool {
	if len(body) == 0 {
		return false
	}
	if hasValidContent != nil {
		if doc, err := html.Parse(strings.NewReader(string(body))); err == nil && hasValidContent(doc) {
			return false
		}
	}
	lower := strings.ToLower(string(body))
	for _, marker := range interactiveChallengeMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// isJavDBLoginRequiredHTML 检测页面 HTML 是否为明确登录页（排除已有业务内容的登录弹窗，供电影与 AGY-D 演员共用）。
func isJavDBLoginRequiredHTML(body []byte, hasValidContent func(*html.Node) bool) bool {
	if len(body) == 0 {
		return false
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return false
	}
	if hasValidContent != nil && hasValidContent(doc) {
		return false
	}
	return containsJavDBLoginForm(doc)
}

func inspectJavDBResponse(r *colly.Response, hasValidContent func(*html.Node) bool) javDBResponseInspection {
	var out javDBResponseInspection
	if r == nil {
		return out
	}
	out.StatusCode = r.StatusCode
	if r.Request != nil && r.Request.URL != nil {
		out.FinalURL = r.Request.URL.String()
	}

	// 1. 429 限流最高优先
	if r.StatusCode == http.StatusTooManyRequests {
		out.Kind = javDBFailureRateLimited
		if r.Headers != nil {
			out.RetryAfter = parseRetryAfterHeader(r.Headers.Get("Retry-After"), time.Now())
		}
		return out
	}

	// 2. 明确交互式挑战或年龄墙（包含带挑战页面的 403 / 503 / 200）
	if r.Headers != nil && strings.EqualFold(strings.TrimSpace(r.Headers.Get("Cf-Mitigated")), "challenge") {
		out.Kind = javDBFailureInteractiveChallenge
		return out
	}
	if out.FinalURL != "" && isJavDBChallengeURL(out.FinalURL) {
		out.Kind = javDBFailureInteractiveChallenge
		return out
	}
	if r.Headers != nil && r.StatusCode >= 300 && r.StatusCode < 400 {
		if loc := r.Headers.Get("Location"); loc != "" {
			resolvedLoc := loc
			if r.Request != nil && r.Request.URL != nil {
				if parsedLoc, err := r.Request.URL.Parse(loc); err == nil {
					resolvedLoc = parsedLoc.String()
				}
			}
			if isJavDBChallengeURL(resolvedLoc) {
				out.Kind = javDBFailureInteractiveChallenge
				return out
			}
			if isJavDBLoginURL(resolvedLoc) {
				out.Kind = javDBFailureLoginRequired
				return out
			}
		}
	}
	if isJavDBInteractiveChallengeHTML(r.Body, hasValidContent) {
		out.Kind = javDBFailureInteractiveChallenge
		return out
	}

	// 3. 明确登录 URL 重定向或显式登录表单
	if out.FinalURL != "" && isJavDBLoginURL(out.FinalURL) {
		out.Kind = javDBFailureLoginRequired
		return out
	}
	if isJavDBLoginRequiredHTML(r.Body, hasValidContent) {
		out.Kind = javDBFailureLoginRequired
		return out
	}

	// 4. 真实 HTTP 403（严禁仅凭错误字符串包含 "403"/"forbidden" 误判）
	if r.StatusCode == http.StatusForbidden {
		out.Kind = javDBFailureForbidden
		return out
	}
	return out
}

func mergeJavDBInspection(current, next javDBResponseInspection) javDBResponseInspection {
	if next.FinalURL != "" {
		current.FinalURL = next.FinalURL
	}
	if next.StatusCode != 0 {
		current.StatusCode = next.StatusCode
	}
	if next.RetryAfter > current.RetryAfter {
		current.RetryAfter = next.RetryAfter
	}
	if failureKindPriority(next.Kind) > failureKindPriority(current.Kind) {
		current.Kind = next.Kind
	}
	return current
}

func failureKindPriority(kind javDBFailureKind) int {
	switch kind {
	case javDBFailureRateLimited:
		return 4
	case javDBFailureInteractiveChallenge:
		return 3
	case javDBFailureLoginRequired:
		return 2
	case javDBFailureForbidden:
		return 1
	default:
		return 0
	}
}

func classifyJavDBAttemptError(inspection javDBResponseInspection, visitErr error) javDBAttemptOutcome {
	outcome := javDBAttemptOutcome{
		StatusCode: inspection.StatusCode,
		Kind:       inspection.Kind,
		RetryAfter: inspection.RetryAfter,
		Err:        visitErr,
	}
	switch inspection.Kind {
	case javDBFailureRateLimited:
		outcome.Err = ErrSessionRateLimited
	case javDBFailureInteractiveChallenge:
		outcome.Err = ErrSessionInteractiveChallenge
	case javDBFailureLoginRequired:
		outcome.Err = ErrLoginRequired
	case javDBFailureForbidden:
		if outcome.Err == nil {
			outcome.Err = errors.New(http.StatusText(http.StatusForbidden))
		}
	}
	return outcome
}

// withJavDBRecoveryBudget 按契约计算 request_deadline = min(parent_deadline, request_start + 92s)。
func withJavDBRecoveryBudget(ctx context.Context, coordinator *SessionCoordinator) (context.Context, time.Time, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	budget := defaultRecoveryBudget
	now := time.Now()
	if coordinator != nil {
		budget = coordinator.RecoveryBudget()
		if coordinator.nowFn != nil {
			now = coordinator.nowFn()
		}
	}
	deadline := now.Add(budget)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	budgetCtx, cancel := context.WithDeadline(ctx, deadline)
	return budgetCtx, deadline, cancel
}

type javDBLocalSessionOps interface {
	isCookieCloudConfigured() bool
	ensureLocalCookieCloud(ctx context.Context) (*cookieCloudRefreshResult, error)
	forceLocalCookieCloud(ctx context.Context, attemptStart time.Time) (*cookieCloudRefreshResult, error)
}

// executeJavDBWithRecovery 执行完整的 JavDB 原站请求与会话恢复流程（供电影与 AGY-D 演员共用）：
// 1. 最多 3 次原站尝试，最多 1 次 AutoFilm 远程恢复。
// 2. 交互式挑战/429 立即分类熔断/冷却，绝不触发重登。
// 3. CookieCloud 不可达/解密失败/归属异常绝不触发重登；全过期专用记录允许以 cookies_expired 触发一次恢复。
// 4. 首次强刷成功后保留既有一次原站重试；仍失败才发起 AutoFilm 通知单飞并等待 + 兜底 + 8s 最终原站重试。
func executeJavDBWithRecovery[T any](
	ctx context.Context,
	coordinator *SessionCoordinator,
	local javDBLocalSessionOps,
	attempt func(attemptCtx context.Context) (T, javDBAttemptOutcome),
) (T, error) {
	var zero T
	reqCtx, requestDeadline, cancel := withJavDBRecoveryBudget(ctx, coordinator)
	defer cancel()

	remoteTriggered := false

	ensureSession := func() (*cookieCloudRefreshResult, error) {
		if coordinator != nil {
			return coordinator.ensureCookieCloudCookies(reqCtx)
		}
		if local != nil {
			return local.ensureLocalCookieCloud(reqCtx)
		}
		return &cookieCloudRefreshResult{}, nil
	}

	forceRefresh := func(attemptStart time.Time, baseGen uint64) (*cookieCloudRefreshResult, error) {
		if coordinator != nil {
			return coordinator.forceCookieCloudRefresh(reqCtx, cookieCloudRefreshOpts{
				attemptStart:   attemptStart,
				baseGeneration: baseGen,
				bypassCooldown: false,
			})
		}
		if local != nil {
			return local.forceLocalCookieCloud(reqCtx, attemptStart)
		}
		return nil, errors.New("CookieCloud is not configured")
	}

	finalRetryTimeout := defaultFinalOriginRetryBudget
	if coordinator != nil && coordinator.finalRetryTimeout > 0 {
		finalRetryTimeout = coordinator.finalRetryTimeout
	}

	runFinalRetry := func() (T, error) {
		finalCtx, finalCancel := context.WithTimeout(reqCtx, finalRetryTimeout)
		defer finalCancel()

		res, outcome := attempt(finalCtx)
		if outcome.Kind == javDBFailureNone && outcome.Err == nil {
			return res, nil
		}
		switch outcome.Kind {
		case javDBFailureInteractiveChallenge:
			coordinator.recordOriginChallenge()
			return zero, outcome.Err
		case javDBFailureRateLimited:
			coordinator.recordOriginRateLimit(outcome.RetryAfter)
			return zero, outcome.Err
		case javDBFailureLoginRequired, javDBFailureForbidden:
			// 契约 2.2：新会话最后一次原站重试仍失效 -> 进入 300s 冷却，本轮结束，禁止递归触发。
			coordinator.recordFinalRetryFailure()
			return zero, outcome.Err
		default:
			return zero, outcome.Err
		}
	}

	// 步骤 1：首次原站请求前准备 CookieCloud 会话，记录 F0 / Generation。
	initialState, ensureErr := ensureSession()
	if ensureErr != nil {
		// 契约 1.30：专用记录归属合法、解密成功，但适用 Cookie 均已过期 -> 允许以 cookies_expired 触发一次恢复。
		if errors.Is(ensureErr, ErrCookieCloudCookiesExpired) &&
			coordinator != nil && coordinator.Enabled() &&
			initialState != nil && initialState.Dedicated && initialState.ExpiredFingerprint != "" {
			remoteTriggered = true
			recovered, recErr := coordinator.recoverSession(
				reqCtx,
				requestDeadline,
				initialState.ExpiredFingerprint,
				initialState.Generation,
				"cookies_expired",
			)
			if recErr != nil || !recovered {
				if recErr != nil {
					return zero, fmt.Errorf("%w (%v)", ensureErr, recErr)
				}
				return zero, ensureErr
			}
			// 恢复成功后执行原站请求（本次为本请求唯一的一次恢复后重试，受最终原站重试预算约束）。
			return runFinalRetry()
		}
		// CookieCloud 不可达 / 解密失败 / 归属异常 / 指纹冲突：禁止触发账号重登。
		return zero, ensureErr
	}

	var baseGen uint64
	if initialState != nil {
		baseGen = initialState.Generation
	}

	// 步骤 2：第 1 次原站尝试。
	attemptStart := time.Now()
	if coordinator != nil && coordinator.nowFn != nil {
		attemptStart = coordinator.nowFn()
	}
	res1, out1 := attempt(reqCtx)
	if out1.Kind == javDBFailureNone && out1.Err == nil {
		return res1, nil
	}
	switch out1.Kind {
	case javDBFailureInteractiveChallenge:
		coordinator.recordOriginChallenge()
		return zero, out1.Err
	case javDBFailureRateLimited:
		coordinator.recordOriginRateLimit(out1.RetryAfter)
		return zero, out1.Err
	case javDBFailureLoginRequired, javDBFailureForbidden:
		// 进入会话恢复流程。
	default:
		return zero, out1.Err
	}

	cookieCloudConfigured := false
	if local != nil {
		cookieCloudConfigured = local.isCookieCloudConfigured()
	}
	if !cookieCloudConfigured && coordinator != nil {
		coordinator.mu.Lock()
		binding, bindErr := coordinator.resolveBindingLocked(nil)
		coordinator.mu.Unlock()
		cookieCloudConfigured = bindErr == nil && binding != nil
	}
	if !cookieCloudConfigured {
		return zero, out1.Err
	}

	// 步骤 3 & 4：优先检查是否已有并发更新会话，否则执行一次共享强制 CookieCloud 拉取。
	reasonText := "403 response"
	if out1.Kind == javDBFailureLoginRequired {
		reasonText = "login page"
	}
	log.Printf("JavDB origin returned a %s; refreshing CookieCloud session", reasonText)

	refreshedState, refreshErr := forceRefresh(attemptStart, baseGen)
	if refreshErr != nil {
		// 专用记录全过期：直接以 cookies_expired 走远程恢复（不做无意义的旧 Cookie 重试）。
		if errors.Is(refreshErr, ErrCookieCloudCookiesExpired) &&
			!remoteTriggered && coordinator != nil && coordinator.Enabled() &&
			refreshedState != nil && refreshedState.Dedicated && refreshedState.ExpiredFingerprint != "" {
			remoteTriggered = true
			recovered, recErr := coordinator.recoverSession(
				reqCtx,
				requestDeadline,
				refreshedState.ExpiredFingerprint,
				refreshedState.Generation,
				"cookies_expired",
			)
			if recErr != nil || !recovered {
				if out1.Err != nil {
					if recErr != nil {
						return zero, fmt.Errorf("%w (session recovery failed: %v)", out1.Err, recErr)
					}
					return zero, out1.Err
				}
				return zero, recErr
			}
			return runFinalRetry()
		}

		log.Printf("JavDB CookieCloud session refresh failed; returning the origin error")
		if out1.Err != nil {
			return zero, fmt.Errorf("%w (CookieCloud refresh failed: %v)", out1.Err, refreshErr)
		}
		return zero, refreshErr
	}

	// 步骤 5：拉取成功后保留现有的一次原站重试（即使 F1 == F0 也允许一次重试）。
	log.Printf("JavDB CookieCloud session refreshed; retrying the origin once")
	res2, out2 := attempt(reqCtx)
	if out2.Kind == javDBFailureNone && out2.Err == nil {
		return res2, nil
	}
	switch out2.Kind {
	case javDBFailureInteractiveChallenge:
		coordinator.recordOriginChallenge()
		return zero, out2.Err
	case javDBFailureRateLimited:
		coordinator.recordOriginRateLimit(out2.RetryAfter)
		return zero, out2.Err
	case javDBFailureLoginRequired, javDBFailureForbidden:
		// 仍为登录失效，判断是否允许进入 AutoFilm 远程恢复。
	default:
		return zero, out2.Err
	}

	// 步骤 6~9：仅在联动已启用、尚未使用远程恢复、且本次实际使用的是合法专用记录指纹 F1 时发起 AutoFilm 恢复。
	if remoteTriggered || coordinator == nil || !coordinator.Enabled() {
		return zero, out2.Err
	}
	if refreshedState == nil || !refreshedState.Dedicated || refreshedState.Fingerprint == "" {
		return zero, out2.Err
	}

	remoteReason := "forbidden"
	if out2.Kind == javDBFailureLoginRequired {
		remoteReason = "login_required"
	}
	remoteTriggered = true
	recovered, recErr := coordinator.recoverSession(
		reqCtx,
		requestDeadline,
		refreshedState.Fingerprint,
		refreshedState.Generation,
		remoteReason,
	)
	if recErr != nil || !recovered {
		if out2.Err != nil {
			if recErr != nil {
				return zero, fmt.Errorf("%w (session recovery failed: %v)", out2.Err, recErr)
			}
			return zero, out2.Err
		}
		return zero, recErr
	}

	// 步骤 10：使用新会话执行最终一次原站重试（最多 8s，受请求剩余预算限制）。
	return runFinalRetry()
}
