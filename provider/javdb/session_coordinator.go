package javdb

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultRecoveryWait           = 75 * time.Second
	defaultRecoveryBudget         = 92 * time.Second
	defaultAutoFilmSubmitTimeout  = 3 * time.Second
	defaultCookieCloudSyncTimeout = 3 * time.Second
	defaultFinalOriginRetryBudget = 8 * time.Second
	defaultFallbackReserve        = defaultCookieCloudSyncTimeout + defaultFinalOriginRetryBudget // 11s
	defaultFlightMaxLifetime      = 125 * time.Second
	defaultCallbackCCRetryDelay   = 150 * time.Millisecond

	cooldownSuccessDuration            = 120 * time.Second
	cooldownFailureDuration            = 300 * time.Second
	cooldownCookieCloudFailureDuration = 5 * time.Second
	cooldownRateLimitMinDuration       = 300 * time.Second
	cooldownInteractiveChallenge       = 1800 * time.Second

	notifyDedupMaxEntries = 256
	notifyDedupTTL        = 15 * time.Minute
	maxInternalRespBytes  = 4096

	autoFilmRefreshPath = "/api/internal/javdb/refresh-session"
)

var (
	// ErrSessionSyncDisabled 表示远程 AutoFilm 会话同步未配置或已关闭。
	ErrSessionSyncDisabled = errors.New("javdb: session sync disabled")
	// ErrInvalidSessionEvent 表示回调或终态事件字段非法。
	ErrInvalidSessionEvent = errors.New("javdb: invalid session event")
	// ErrSessionEventConflict 表示同一 request_id 携带了不同的事件内容。
	ErrSessionEventConflict = errors.New("javdb: session event conflict")
	// ErrSessionCoordinatorClosed 表示协调器已关闭。
	ErrSessionCoordinatorClosed = errors.New("javdb: session coordinator closed")
	// ErrSessionConfigInvalid 表示联动配置不完整、URL 非法或双向令牌非法/相同。
	ErrSessionConfigInvalid = errors.New("javdb: invalid session recovery configuration")
	// ErrSessionBindingMismatch 表示注册到同一协调器的 provider 之间 CookieCloud 或原站配置不一致。
	ErrSessionBindingMismatch = errors.New("javdb: session target binding mismatch")
	// ErrSessionInteractiveChallenge 表示原站或 AutoFilm 命中交互式挑战/年龄墙并进入熔断。
	ErrSessionInteractiveChallenge = errors.New("javdb: interactive challenge detected")
	// ErrSessionRateLimited 表示原站或 AutoFilm 返回 429 限流。
	ErrSessionRateLimited = errors.New("javdb: rate limited")
	// ErrSessionCooldown 表示远程会话刷新处于冷却或熔断期。
	ErrSessionCooldown = errors.New("javdb: session refresh in cooldown")
)

// SessionRecoveryConfig 配置 MetaTube 与 AutoFilm 之间的共享会话联动恢复。
type SessionRecoveryConfig struct {
	AutoFilmBaseURL      string
	AutoFilmRefreshToken string
	CallbackToken        string
	RecoveryWait         time.Duration
	RecoveryBudget       time.Duration
	// HTTPClient 为可选注入项（主要用于单测）；生产环境留空时将自动构造
	// Proxy: nil 且禁止重定向的独立内部 HTTP 客户端。
	HTTPClient *http.Client
}

// SessionEvent 表示 AutoFilm 回调或同步 200 终态响应携带的会话刷新结果。
type SessionEvent struct {
	RequestID         string `json:"request_id"`
	Status            string `json:"status"`
	Reason            string `json:"reason"`
	CookieFingerprint string `json:"cookie_fingerprint"`
	SessionEpoch      int64  `json:"session_epoch"`
}

// CookieCloudBinding 描述一个 JavDB provider 的标准化 CookieCloud 与原站绑定信息。
type CookieCloudBinding struct {
	Host            string
	UUID            string
	Password        string
	Origin          string
	RefreshInterval time.Duration
	HTTPClient      *http.Client
}

func (b CookieCloudBinding) normalized() (CookieCloudBinding, error) {
	host := strings.TrimRight(strings.TrimSpace(b.Host), "/")
	origin, err := normalizeOriginURL(b.Origin)
	if err != nil {
		return CookieCloudBinding{}, err
	}
	interval := b.RefreshInterval
	if interval < time.Second {
		interval = defaultCookieCloudRefreshInterval
	}
	return CookieCloudBinding{
		Host:            host,
		UUID:            strings.TrimSpace(b.UUID),
		Password:        b.Password,
		Origin:          origin,
		RefreshInterval: interval,
		HTTPClient:      b.HTTPClient,
	}, nil
}

func (b CookieCloudBinding) sameIdentity(other CookieCloudBinding) bool {
	return b.Host == other.Host &&
		b.UUID == other.UUID &&
		b.Password == other.Password &&
		b.Origin == other.Origin
}

// SessionSnapshot 表示经协调器验证并发布的会话 Cookie 快照。
type SessionSnapshot struct {
	Origin       string
	Fingerprint  string
	Generation   uint64
	SessionEpoch int64
	Dedicated    bool
	Cookies      []*http.Cookie
	HostOnly     []bool
	FetchedAt    time.Time
}

// SessionTarget 抽象可注册到 SessionCoordinator 的 JavDB provider（电影与演员）。
type SessionTarget interface {
	Name() string
	CookieCloudBinding() (CookieCloudBinding, bool)
	ApplySessionSnapshot(snapshot SessionSnapshot) error
	SessionGeneration() uint64
}

type autoFilmRefreshRequest struct {
	RequestID         string `json:"request_id"`
	Reason            string `json:"reason"`
	CookieFingerprint string `json:"cookie_fingerprint"`
}

type autoFilmAckResponse struct {
	RequestID string `json:"request_id"`
	Status    string `json:"status"`
	Reason    string `json:"reason"`
}

type notifyCacheEntry struct {
	event      SessionEvent
	receivedAt time.Time
}

type cookieCloudFlight struct {
	done      chan struct{}
	bypass    bool
	seq       uint64
	snapshot  *SessionSnapshot
	expiredFP string
	dedicated bool
	err       error
}

type remoteRefreshFlight struct {
	requestID         string
	reason            string
	failedFingerprint string
	baseGeneration    uint64
	startedAt         time.Time

	ackCh   chan struct{}
	ackOnce sync.Once
	ackTime time.Time

	done      chan struct{}
	closeOnce sync.Once

	mu            sync.Mutex
	mergedWaiters int
	finished      bool
	succeeded     bool
	newGeneration uint64
	newFP         string
	err           error
}

func (f *remoteRefreshFlight) markAck(t time.Time) {
	f.mu.Lock()
	if f.ackTime.IsZero() {
		f.ackTime = t
	}
	f.mu.Unlock()
	f.ackOnce.Do(func() { close(f.ackCh) })
}

func (f *remoteRefreshFlight) finish(succeeded bool, newGen uint64, newFP string, err error) bool {
	f.mu.Lock()
	if f.finished {
		f.mu.Unlock()
		return false
	}
	f.finished = true
	f.succeeded = succeeded
	f.newGeneration = newGen
	f.newFP = newFP
	f.err = err
	f.mu.Unlock()
	f.ackOnce.Do(func() { close(f.ackCh) })
	f.closeOnce.Do(func() { close(f.done) })
	return true
}

func (f *remoteRefreshFlight) result() (bool, uint64, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.succeeded, f.newGeneration, f.newFP, f.err
}

func (f *remoteRefreshFlight) addWaiter() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergedWaiters++
	return f.mergedWaiters
}

func (f *remoteRefreshFlight) waiterCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mergedWaiters
}

// SessionCoordinator 协调 JavDB 与 JavDBActor 之间的 CookieCloud 强刷单飞、
// AutoFilm 异步重登通知单飞、回调入队去重、冷却熔断与跨 provider Jar 同步。
type SessionCoordinator struct {
	enabled              bool
	autoFilmBaseURL      string
	autoFilmRefreshToken string
	callbackToken        string
	recoveryWait         time.Duration
	recoveryBudget       time.Duration
	httpClient           *http.Client

	// 可测试覆盖的内部时钟与预算参数（生产保持冻结契约默认值）。
	nowFn                func() time.Time
	submitTimeout        time.Duration
	cookieCloudTimeout   time.Duration
	callbackCCRetryDelay time.Duration
	fallbackReserve      time.Duration
	finalRetryTimeout    time.Duration
	flightMaxLifetime    time.Duration

	mu sync.Mutex

	closed     bool
	closedCh   chan struct{}
	closeOnce  sync.Once
	eventQueue chan SessionEvent
	workerWG   sync.WaitGroup

	targets []SessionTarget
	binding *CookieCloudBinding

	generation            uint64
	latestSessionEpoch    int64
	currentFingerprint    string
	currentDedicated      bool
	lastCommittedFetchSeq uint64
	fetchSeq              uint64

	cookieCloudLoaded      bool
	lastCookieCloudAttempt time.Time
	lastCookieCloudSuccess time.Time
	lastCookieCloudFailure time.Time
	lastCookieCloudError   error
	latestSnapshot         *SessionSnapshot
	lastExpiredFingerprint string

	// CookieCloud 强刷单飞状态。
	ccFlight *cookieCloudFlight

	// AutoFilm 远程恢复单飞状态。
	activeFlight   *remoteRefreshFlight
	flightsByReqID map[string]*remoteRefreshFlight

	// 冷却状态。
	remoteCooldownUntil  time.Time
	remoteCooldownReason string
	challengeUntil       time.Time
	rateLimitUntil       time.Time

	// Notify 回调去重缓存（最多 256 条 / 15 分钟）。
	notifyCache map[string]notifyCacheEntry
}

// NewSessionCoordinator 校验配置并创建共享会话协调器。
// 若所有联动 URL 与令牌均为空，则静默返回关闭远程联动的协调器（仍可共享本地 CookieCloud 强刷）。
// 若配置不完整、URL 非法、令牌格式不合法或双向令牌相同，则返回脱敏配置错误。
func NewSessionCoordinator(cfg SessionRecoveryConfig) (*SessionCoordinator, error) {
	wait := cfg.RecoveryWait
	if wait <= 0 {
		wait = defaultRecoveryWait
	}
	budget := cfg.RecoveryBudget
	if budget <= 0 {
		budget = defaultRecoveryBudget
	}

	baseURL := strings.TrimSpace(cfg.AutoFilmBaseURL)
	refreshToken := strings.TrimSpace(cfg.AutoFilmRefreshToken)
	callbackToken := strings.TrimSpace(cfg.CallbackToken)

	enabled := false
	normalizedBaseURL := ""
	if baseURL != "" || refreshToken != "" || callbackToken != "" {
		if baseURL == "" || refreshToken == "" || callbackToken == "" {
			return nil, fmt.Errorf("%w: incomplete AutoFilm session recovery settings", ErrSessionConfigInvalid)
		}
		var err error
		normalizedBaseURL, err = validateInternalBaseURL(baseURL)
		if err != nil {
			return nil, err
		}
		if err := validateInternalToken(refreshToken); err != nil {
			return nil, fmt.Errorf("%w: invalid refresh token", ErrSessionConfigInvalid)
		}
		if err := validateInternalToken(callbackToken); err != nil {
			return nil, fmt.Errorf("%w: invalid callback token", ErrSessionConfigInvalid)
		}
		if subtle.ConstantTimeCompare([]byte(refreshToken), []byte(callbackToken)) == 1 {
			return nil, fmt.Errorf("%w: refresh token and callback token must differ", ErrSessionConfigInvalid)
		}
		enabled = true
	}

	client := cfg.HTTPClient
	if client == nil {
		client = newInternalAutoFilmHTTPClient()
	}

	c := &SessionCoordinator{
		enabled:              enabled,
		autoFilmBaseURL:      normalizedBaseURL,
		autoFilmRefreshToken: refreshToken,
		callbackToken:        callbackToken,
		recoveryWait:         wait,
		recoveryBudget:       budget,
		httpClient:           client,
		nowFn:                time.Now,
		submitTimeout:        defaultAutoFilmSubmitTimeout,
		cookieCloudTimeout:   defaultCookieCloudSyncTimeout,
		callbackCCRetryDelay: defaultCallbackCCRetryDelay,
		fallbackReserve:      defaultFallbackReserve,
		finalRetryTimeout:    defaultFinalOriginRetryBudget,
		flightMaxLifetime:    defaultFlightMaxLifetime,
		closedCh:             make(chan struct{}),
		eventQueue:           make(chan SessionEvent, 64),
		flightsByReqID:       make(map[string]*remoteRefreshFlight),
		notifyCache:          make(map[string]notifyCacheEntry),
	}

	c.workerWG.Add(1)
	go c.runEventWorker()
	return c, nil
}

func newInternalAutoFilmHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   defaultAutoFilmSubmitTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          10,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   defaultAutoFilmSubmitTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects are disabled for internal AutoFilm client")
		},
	}
}

func validateInternalBaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: invalid AutoFilm base URL", ErrSessionConfigInvalid)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%w: unsupported AutoFilm URL scheme", ErrSessionConfigInvalid)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: AutoFilm base URL must not contain userinfo, query or fragment", ErrSessionConfigInvalid)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("%w: AutoFilm base URL must be a root URL", ErrSessionConfigInvalid)
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func validateInternalToken(token string) error {
	if len(token) < 32 || len(token) > 128 {
		return ErrSessionConfigInvalid
	}
	for i := 0; i < len(token); i++ {
		ch := token[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		isSafePunct := ch == '-' || ch == '_' || ch == '~' || ch == '.'
		if !isAlphaNum && !isSafePunct {
			return ErrSessionConfigInvalid
		}
	}
	return nil
}

// Enabled 返回是否已启用 AutoFilm 远程会话恢复联动。
func (c *SessionCoordinator) Enabled() bool {
	if c == nil {
		return false
	}
	return c.enabled
}

// RecoveryWait 返回回调等待上限（默认 75s）。
func (c *SessionCoordinator) RecoveryWait() time.Duration {
	if c == nil || c.recoveryWait <= 0 {
		return defaultRecoveryWait
	}
	return c.recoveryWait
}

// RecoveryBudget 返回单个 JavDB 请求总预算上限（默认 92s）。
func (c *SessionCoordinator) RecoveryBudget() time.Duration {
	if c == nil || c.recoveryBudget <= 0 {
		return defaultRecoveryBudget
	}
	return c.recoveryBudget
}

// VerifyCallbackToken 使用常量时间比较校验回调请求 Bearer 令牌。
func (c *SessionCoordinator) VerifyCallbackToken(token string) bool {
	if c == nil || !c.enabled || c.callbackToken == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(c.callbackToken)) == 1
}

// Close 幂等关闭后台事件 worker 并唤醒所有等待者。
func (c *SessionCoordinator) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		close(c.closedCh)
		if c.activeFlight != nil {
			c.activeFlight.finish(false, c.generation, c.currentFingerprint, ErrSessionCoordinatorClosed)
			c.activeFlight = nil
		}
		for _, fl := range c.flightsByReqID {
			fl.finish(false, c.generation, c.currentFingerprint, ErrSessionCoordinatorClosed)
		}
		c.flightsByReqID = make(map[string]*remoteRefreshFlight)
		c.mu.Unlock()
		c.workerWG.Wait()
	})
}

// Register 注册一个 JavDB provider（JavDB 或 JavDBActor）到共享协调器，
// 并严格校验所有已注册目标之间的 CookieCloud 配置与原站一致性。
func (c *SessionCoordinator) Register(target SessionTarget) error {
	if c == nil {
		return errors.New("javdb: session coordinator is nil")
	}
	if target == nil {
		return errors.New("javdb: session target is nil")
	}

	rawBinding, hasBinding := target.CookieCloudBinding()
	var normBinding CookieCloudBinding
	if hasBinding {
		var err error
		normBinding, err = rawBinding.normalized()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSessionBindingMismatch, err)
		}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrSessionCoordinatorClosed
	}

	// 检查与其他已注册目标的绑定一致性。
	existingBinding, err := c.resolveBindingLocked(target)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	if hasBinding {
		if existingBinding != nil && !existingBinding.sameIdentity(normBinding) {
			c.mu.Unlock()
			return fmt.Errorf("%w: target %s has mismatched CookieCloud or origin configuration", ErrSessionBindingMismatch, target.Name())
		}
		copied := normBinding
		c.binding = &copied
	}

	alreadyRegistered := false
	for _, existing := range c.targets {
		if existing == target {
			alreadyRegistered = true
			break
		}
	}
	if !alreadyRegistered {
		c.targets = append(c.targets, target)
	}

	var syncSnapshot *SessionSnapshot
	if c.latestSnapshot != nil && target.SessionGeneration() < c.latestSnapshot.Generation {
		snapCopy := *c.latestSnapshot
		syncSnapshot = &snapCopy
	}
	c.mu.Unlock()

	if syncSnapshot != nil {
		_ = target.ApplySessionSnapshot(*syncSnapshot)
	}
	return nil
}

func (c *SessionCoordinator) resolveBindingLocked(exclude SessionTarget) (*CookieCloudBinding, error) {
	var resolved *CookieCloudBinding
	for _, t := range c.targets {
		if t == exclude {
			continue
		}
		raw, ok := t.CookieCloudBinding()
		if !ok {
			continue
		}
		norm, err := raw.normalized()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSessionBindingMismatch, err)
		}
		if resolved == nil {
			copied := norm
			resolved = &copied
		} else if !resolved.sameIdentity(norm) {
			return nil, fmt.Errorf("%w: registered targets disagree on CookieCloud or origin", ErrSessionBindingMismatch)
		}
	}
	if resolved != nil {
		return resolved, nil
	}
	return c.binding, nil
}

// ValidateSessionEvent 严格校验 AutoFilm 回调或终态事件字段格式与枚举组合。
func ValidateSessionEvent(event SessionEvent) error {
	if !isLowerHex(event.RequestID, sessionRequestIDHexLength) {
		return fmt.Errorf("%w: invalid request_id", ErrInvalidSessionEvent)
	}
	if !isLowerHex(event.CookieFingerprint, cookieFingerprintHexLength) {
		return fmt.Errorf("%w: invalid cookie_fingerprint", ErrInvalidSessionEvent)
	}
	if event.SessionEpoch < 0 || event.SessionEpoch > maxJSSafeInteger {
		return fmt.Errorf("%w: invalid session_epoch", ErrInvalidSessionEvent)
	}

	switch event.Status {
	case "refreshed":
		if event.SessionEpoch <= 0 {
			return fmt.Errorf("%w: refreshed event requires positive session_epoch", ErrInvalidSessionEvent)
		}
		switch event.Reason {
		case "login_required", "forbidden", "cookies_expired", "background_login":
			return nil
		default:
			return fmt.Errorf("%w: invalid reason for refreshed status", ErrInvalidSessionEvent)
		}
	case "already_fresh":
		if event.SessionEpoch <= 0 {
			return fmt.Errorf("%w: already_fresh event requires positive session_epoch", ErrInvalidSessionEvent)
		}
		switch event.Reason {
		case "session_changed", "export_repaired":
			return nil
		default:
			return fmt.Errorf("%w: invalid reason for already_fresh status", ErrInvalidSessionEvent)
		}
	case "failed":
		switch event.Reason {
		case "login_failed", "export_failed", "timeout", "interactive_challenge",
			"rate_limited", "configuration_error", "session_still_valid", "unavailable":
			return nil
		default:
			return fmt.Errorf("%w: invalid reason for failed status", ErrInvalidSessionEvent)
		}
	default:
		return fmt.Errorf("%w: invalid status", ErrInvalidSessionEvent)
	}
}

func sameSessionEvent(a, b SessionEvent) bool {
	return a.RequestID == b.RequestID &&
		a.Status == b.Status &&
		a.Reason == b.Reason &&
		a.CookieFingerprint == b.CookieFingerprint &&
		a.SessionEpoch == b.SessionEpoch
}

func (c *SessionCoordinator) pruneNotifyCacheLocked(now time.Time) {
	for id, entry := range c.notifyCache {
		if now.Sub(entry.receivedAt) > notifyDedupTTL {
			delete(c.notifyCache, id)
		}
	}
}

func (c *SessionCoordinator) recordNotifyCacheLocked(now time.Time, event SessionEvent) {
	if len(c.notifyCache) >= notifyDedupMaxEntries {
		var oldestID string
		var oldestTime time.Time
		for id, entry := range c.notifyCache {
			if oldestTime.IsZero() || entry.receivedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = entry.receivedAt
			}
		}
		if oldestID != "" {
			delete(c.notifyCache, oldestID)
		}
	}
	c.notifyCache[event.RequestID] = notifyCacheEntry{
		event:      event,
		receivedAt: now,
	}
}

// Notify 接收 AutoFilm 回调事件：执行严格校验、15min/256条去重与过时判断，
// 并异步入队处理 CookieCloud 强刷与等待者唤醒（不阻塞 HTTP 回调响应）。
// 返回值为 "accepted" / "duplicate" / "ignored" 之一，或分类错误。
func (c *SessionCoordinator) Notify(event SessionEvent) (string, error) {
	if c == nil {
		return "", ErrSessionSyncDisabled
	}
	if !c.enabled {
		return "", ErrSessionSyncDisabled
	}
	if err := ValidateSessionEvent(event); err != nil {
		return "", err
	}

	now := c.nowFn()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return "", ErrSessionCoordinatorClosed
	}

	c.pruneNotifyCacheLocked(now)
	if prev, ok := c.notifyCache[event.RequestID]; ok {
		c.mu.Unlock()
		if sameSessionEvent(prev.event, event) {
			return "duplicate", nil
		}
		return "", ErrSessionEventConflict
	}

	_, hasMatchingFlight := c.flightsByReqID[event.RequestID]
	activeFlight := c.activeFlight

	isStale := false
	if event.Status == "refreshed" || event.Status == "already_fresh" {
		if !hasMatchingFlight && event.SessionEpoch < c.latestSessionEpoch {
			isStale = true
		} else if !hasMatchingFlight && activeFlight == nil &&
			event.SessionEpoch == c.latestSessionEpoch &&
			c.currentDedicated && c.currentFingerprint == event.CookieFingerprint {
			isStale = true
		}
	} else if event.Status == "failed" {
		if !hasMatchingFlight && event.SessionEpoch < c.latestSessionEpoch {
			isStale = true
		}
	}

	c.recordNotifyCacheLocked(now, event)
	if isStale {
		c.mu.Unlock()
		log.Printf("JavDB session callback ignored status=%s reason=%s fp=%s",
			event.Status, event.Reason, shortFingerprint(event.CookieFingerprint))
		return "ignored", nil
	}
	c.mu.Unlock()

	select {
	case c.eventQueue <- event:
		return "accepted", nil
	case <-c.closedCh:
		return "", ErrSessionCoordinatorClosed
	default:
		// 极端情况下缓冲满时，启动单次独立 goroutine 保底投递而不阻塞回调响应。
		c.workerWG.Add(1)
		go func(ev SessionEvent) {
			defer c.workerWG.Done()
			select {
			case c.eventQueue <- ev:
			case <-c.closedCh:
			}
		}(event)
		return "accepted", nil
	}
}

func (c *SessionCoordinator) runEventWorker() {
	defer c.workerWG.Done()
	for {
		select {
		case <-c.closedCh:
			return
		case event := <-c.eventQueue:
			c.processSessionEvent(event)
		}
	}
}

func (c *SessionCoordinator) processSessionEvent(event SessionEvent) {
	started := c.nowFn()
	if event.Status == "failed" {
		c.applyFailureEvent(event)
		return
	}

	// 成功类事件：refreshed / already_fresh
	// 强制拉取一次 CookieCloud（绕过旧时间戳与 5s 失败缓存），验证新指纹并同步更新所有已注册 provider。
	fetchOnce := func() (*cookieCloudRefreshResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), c.cookieCloudTimeout)
		defer cancel()
		return c.forceCookieCloudRefresh(ctx, cookieCloudRefreshOpts{
			bypassCooldown:      true,
			timeout:             c.cookieCloudTimeout,
			targetEpoch:         event.SessionEpoch,
			expectedFingerprint: event.CookieFingerprint,
			fromCallback:        true,
		})
	}

	res, err := fetchOnce()
	if errors.Is(err, ErrCookieCloudUnavailable) {
		delay := c.callbackCCRetryDelay
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
				timer.Stop()
			case <-c.closedCh:
				timer.Stop()
				return
			}
		} else {
			select {
			case <-c.closedCh:
				return
			default:
			}
		}
		res, err = fetchOnce()
	}

	elapsed := c.nowFn().Sub(started)

	c.mu.Lock()
	flight := c.findFlightForEventLocked(event.RequestID)
	waiters := 0
	if flight != nil {
		waiters = flight.waiterCount()
	}

	if errors.Is(err, ErrCookieCloudUnavailable) {
		// CookieCloud 暂不可读：保留仍在等待的 flight，交由等待截止前的最终 3s CookieCloud 兜底处理。
		c.mu.Unlock()
		log.Printf("JavDB session callback refresh deferred on transient CookieCloud error status=%s reason=%s fp=%s waiters=%d elapsed=%s",
			event.Status, event.Reason, shortFingerprint(event.CookieFingerprint), waiters, elapsed.Round(time.Millisecond))
		return
	}

	if err != nil || res == nil || !res.Dedicated || res.Fingerprint == "" ||
		(flight != nil && res.Fingerprint == flight.failedFingerprint) {
		log.Printf("JavDB session callback refresh failed status=%s reason=%s fp=%s waiters=%d elapsed=%s",
			event.Status, event.Reason, shortFingerprint(event.CookieFingerprint), waiters, elapsed.Round(time.Millisecond))
		if flight != nil && flight.requestID == event.RequestID {
			if err == nil {
				err = fmt.Errorf("%w: refreshed CookieCloud fingerprint mismatch", ErrCookieCloudOwnershipInvalid)
			}
			c.clearFlightLocked(flight)
			flight.finish(false, c.generation, c.currentFingerprint, err)
		}
		c.mu.Unlock()
		return
	}

	if event.SessionEpoch > c.latestSessionEpoch {
		c.latestSessionEpoch = event.SessionEpoch
	}
	now := c.nowFn()
	c.setCooldownLocked(now, cooldownSuccessDuration, "refreshed")

	newGen := c.generation
	newFP := c.currentFingerprint
	if res != nil && res.Fingerprint != "" {
		newFP = res.Fingerprint
	}

	if flight != nil {
		c.clearFlightLocked(flight)
		flight.finish(true, newGen, newFP, nil)
	}
	// 如果是 background_login 等新会话到达，同时唤醒当前正在等待的任意活跃恢复单飞。
	if c.activeFlight != nil && c.activeFlight != flight {
		af := c.activeFlight
		if newFP != "" && newFP != af.failedFingerprint {
			c.clearFlightLocked(af)
			af.finish(true, newGen, newFP, nil)
		}
	}
	c.mu.Unlock()

	log.Printf("JavDB session callback applied status=%s reason=%s fp=%s waiters=%d elapsed=%s",
		event.Status, event.Reason, shortFingerprint(newFP), waiters, elapsed.Round(time.Millisecond))
}

func (c *SessionCoordinator) applyFailureEvent(event SessionEvent) {
	now := c.nowFn()
	c.mu.Lock()
	defer c.mu.Unlock()

	flight := c.findFlightForEventLocked(event.RequestID)
	if flight == nil && c.activeFlight != nil {
		if event.Reason == "interactive_challenge" {
			c.setChallengeCooldownLocked(now, cooldownInteractiveChallenge)
		}
		log.Printf("JavDB session callback failed ignored for active flight status=%s reason=%s fp=%s",
			event.Status, event.Reason, shortFingerprint(event.CookieFingerprint))
		return
	}

	var retErr error
	switch event.Reason {
	case "interactive_challenge":
		c.setChallengeCooldownLocked(now, cooldownInteractiveChallenge)
		retErr = ErrSessionInteractiveChallenge
	case "rate_limited":
		c.setRateLimitCooldownLocked(now, cooldownRateLimitMinDuration)
		retErr = ErrSessionRateLimited
	case "session_still_valid":
		c.setCooldownLocked(now, cooldownFailureDuration, event.Reason)
		retErr = fmt.Errorf("%w: session_still_valid", ErrSessionCooldown)
	default:
		c.setCooldownLocked(now, cooldownFailureDuration, event.Reason)
		retErr = fmt.Errorf("%w: %s", ErrSessionCooldown, event.Reason)
	}

	waiters := 0
	if flight != nil {
		waiters = flight.waiterCount()
		c.clearFlightLocked(flight)
		flight.finish(false, c.generation, c.currentFingerprint, retErr)
	}
	log.Printf("JavDB session callback failed status=%s reason=%s fp=%s waiters=%d",
		event.Status, event.Reason, shortFingerprint(event.CookieFingerprint), waiters)
}

func (c *SessionCoordinator) findFlightForEventLocked(requestID string) *remoteRefreshFlight {
	if fl, ok := c.flightsByReqID[requestID]; ok {
		return fl
	}
	if c.activeFlight != nil && c.activeFlight.requestID == requestID {
		return c.activeFlight
	}
	return nil
}

func (c *SessionCoordinator) clearFlightLocked(flight *remoteRefreshFlight) {
	if flight == nil {
		return
	}
	if c.activeFlight == flight {
		c.activeFlight = nil
	}
	delete(c.flightsByReqID, flight.requestID)
}

func (c *SessionCoordinator) setCooldownLocked(now time.Time, d time.Duration, reason string) {
	until := now.Add(d)
	if until.After(c.remoteCooldownUntil) {
		c.remoteCooldownUntil = until
		c.remoteCooldownReason = reason
	}
}

func (c *SessionCoordinator) setChallengeCooldownLocked(now time.Time, d time.Duration) {
	if d < cooldownInteractiveChallenge {
		d = cooldownInteractiveChallenge
	}
	until := now.Add(d)
	if until.After(c.challengeUntil) {
		c.challengeUntil = until
	}
}

func (c *SessionCoordinator) setRateLimitCooldownLocked(now time.Time, d time.Duration) {
	if d < cooldownRateLimitMinDuration {
		d = cooldownRateLimitMinDuration
	}
	until := now.Add(d)
	if until.After(c.rateLimitUntil) {
		c.rateLimitUntil = until
	}
}

// recordOriginChallenge 在原站检测到交互式挑战或年龄墙时进入 1800s 熔断。
func (c *SessionCoordinator) recordOriginChallenge() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.setChallengeCooldownLocked(c.nowFn(), cooldownInteractiveChallenge)
	c.mu.Unlock()
}

// recordOriginRateLimit 在原站返回 429 时进入至少 300s（或更长 Retry-After）限流冷却。
func (c *SessionCoordinator) recordOriginRateLimit(retryAfter time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.setRateLimitCooldownLocked(c.nowFn(), retryAfter)
	c.mu.Unlock()
}

// recordFinalRetryFailure 在新会话最后一次原站重试仍失效时进入 300s 冷却。
func (c *SessionCoordinator) recordFinalRetryFailure() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.setCooldownLocked(c.nowFn(), cooldownFailureDuration, "final_retry_failed")
	c.mu.Unlock()
}

type sessionStateSnapshot struct {
	Generation         uint64
	Fingerprint        string
	Dedicated          bool
	ExpiredFingerprint string
	Loaded             bool
}

func (c *SessionCoordinator) currentState() sessionStateSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return sessionStateSnapshot{
		Generation:         c.generation,
		Fingerprint:        c.currentFingerprint,
		Dedicated:          c.currentDedicated,
		ExpiredFingerprint: c.lastExpiredFingerprint,
		Loaded:             c.cookieCloudLoaded,
	}
}

type cookieCloudRefreshOpts struct {
	attemptStart        time.Time
	baseGeneration      uint64
	bypassCooldown      bool
	timeout             time.Duration
	targetEpoch         int64
	expectedFingerprint string
	fromCallback        bool
}

type cookieCloudRefreshResult struct {
	Generation         uint64
	Fingerprint        string
	Dedicated          bool
	ExpiredFingerprint string
	ReusedExisting     bool
}

// ensureCookieCloudCookies 共享延迟刷新 CookieCloud（遵守 10 分钟正常缓存与 1 分钟重试间隔）。
func (c *SessionCoordinator) ensureCookieCloudCookies(ctx context.Context) (*cookieCloudRefreshResult, error) {
	now := c.nowFn()
	c.mu.Lock()
	binding, err := c.resolveBindingLocked(nil)
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if binding == nil {
		c.mu.Unlock()
		return &cookieCloudRefreshResult{}, nil
	}
	if c.cookieCloudLoaded && now.Sub(c.lastCookieCloudSuccess) < binding.RefreshInterval {
		res := &cookieCloudRefreshResult{
			Generation:     c.generation,
			Fingerprint:    c.currentFingerprint,
			Dedicated:      c.currentDedicated,
			ReusedExisting: true,
		}
		c.mu.Unlock()
		return res, nil
	}
	if !c.lastCookieCloudAttempt.IsZero() && now.Sub(c.lastCookieCloudAttempt) < time.Minute {
		if c.cookieCloudLoaded {
			res := &cookieCloudRefreshResult{
				Generation:     c.generation,
				Fingerprint:    c.currentFingerprint,
				Dedicated:      c.currentDedicated,
				ReusedExisting: true,
			}
			c.mu.Unlock()
			return res, nil
		}
		lastErr := c.lastCookieCloudError
		expiredFP := c.lastExpiredFingerprint
		c.mu.Unlock()
		if errors.Is(lastErr, ErrCookieCloudCookiesExpired) {
			return &cookieCloudRefreshResult{
				Dedicated:          true,
				ExpiredFingerprint: expiredFP,
			}, lastErr
		}
		return nil, lastErr
	}
	c.mu.Unlock()

	res, err := c.forceCookieCloudRefresh(ctx, cookieCloudRefreshOpts{
		bypassCooldown: false,
		timeout:        c.cookieCloudTimeout,
	})
	if err != nil {
		c.mu.Lock()
		loaded := c.cookieCloudLoaded
		gen := c.generation
		fp := c.currentFingerprint
		dedicated := c.currentDedicated
		c.mu.Unlock()
		// 正常延迟刷新失败时（非强制），若已有可用会话则保留沿用（全过期除外）。
		if loaded && !errors.Is(err, ErrCookieCloudCookiesExpired) {
			return &cookieCloudRefreshResult{
				Generation:     gen,
				Fingerprint:    fp,
				Dedicated:      dedicated,
				ReusedExisting: true,
			}, nil
		}
		return res, err
	}
	return res, nil
}

// forceCookieCloudRefresh 执行共享单飞 CookieCloud 强刷，并把有效快照广播到所有已注册目标。
func (c *SessionCoordinator) forceCookieCloudRefresh(ctx context.Context, opts cookieCloudRefreshOpts) (*cookieCloudRefreshResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := c.nowFn()

	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, ErrSessionCoordinatorClosed
		}
		binding, err := c.resolveBindingLocked(nil)
		if err != nil {
			c.mu.Unlock()
			return nil, err
		}
		if binding == nil {
			c.mu.Unlock()
			return nil, errors.New("CookieCloud is not configured")
		}

		// 非回调强刷：先检查是否已有其他并发请求发布了更新会话。
		if !opts.bypassCooldown {
			if (opts.baseGeneration > 0 && c.generation > opts.baseGeneration) ||
				(!opts.attemptStart.IsZero() && c.lastCookieCloudSuccess.After(opts.attemptStart)) {
				res := &cookieCloudRefreshResult{
					Generation:     c.generation,
					Fingerprint:    c.currentFingerprint,
					Dedicated:      c.currentDedicated,
					ReusedExisting: true,
				}
				c.mu.Unlock()
				return res, nil
			}
			// 5 秒 CookieCloud 失败缓存（允许 bypassCooldown / 已确认新事件突破）。
			if !c.lastCookieCloudFailure.IsZero() &&
				((!opts.attemptStart.IsZero() && c.lastCookieCloudFailure.After(opts.attemptStart)) ||
					now.Sub(c.lastCookieCloudFailure) < cooldownCookieCloudFailureDuration) {
				lastErr := c.lastCookieCloudError
				expiredFP := c.lastExpiredFingerprint
				if lastErr == nil {
					lastErr = fmt.Errorf("%w: CookieCloud refresh recently failed", ErrCookieCloudUnavailable)
				}
				c.mu.Unlock()
				if errors.Is(lastErr, ErrCookieCloudCookiesExpired) {
					return &cookieCloudRefreshResult{
						Dedicated:          true,
						ExpiredFingerprint: expiredFP,
					}, lastErr
				}
				return nil, lastErr
			}
		}

		// 若已有正在运行的 CookieCloud 单飞拉取：
		if c.ccFlight != nil {
			flight := c.ccFlight
			c.mu.Unlock()
			select {
			case <-flight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-c.closedCh:
				return nil, ErrSessionCoordinatorClosed
			}
			// 若本次是回调/兜底突破拉取，且刚结束的单飞不是突破拉取且指纹未达到预期，循环再发起一次最新拉取。
			if opts.bypassCooldown && !flight.bypass {
				if opts.expectedFingerprint == "" || flight.snapshot == nil || flight.snapshot.Fingerprint != opts.expectedFingerprint {
					now = c.nowFn()
					continue
				}
			}
			if flight.err != nil {
				if errors.Is(flight.err, ErrCookieCloudCookiesExpired) {
					return &cookieCloudRefreshResult{
						Dedicated:          true,
						ExpiredFingerprint: flight.expiredFP,
					}, flight.err
				}
				return nil, flight.err
			}
			c.mu.Lock()
			res := &cookieCloudRefreshResult{
				Generation:  c.generation,
				Fingerprint: c.currentFingerprint,
				Dedicated:   c.currentDedicated,
			}
			c.mu.Unlock()
			return res, nil
		}

		// 启动新的 CookieCloud 单飞拉取（使用独立后台上下文，单个等待者取消不影响共享拉取）。
		c.fetchSeq++
		seq := c.fetchSeq
		baseGen := c.generation
		baseEpoch := c.latestSessionEpoch
		c.lastCookieCloudAttempt = now

		flight := &cookieCloudFlight{
			done:   make(chan struct{}),
			bypass: opts.bypassCooldown,
			seq:    seq,
		}
		c.ccFlight = flight
		bindingCopy := *binding
		c.mu.Unlock()

		fetchTimeout := opts.timeout
		if fetchTimeout <= 0 {
			fetchTimeout = c.cookieCloudTimeout
		}

		go func() {
			fetchCtx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
			defer cancel()

			ccClient := &cookieCloudClient{
				host:            bindingCopy.Host,
				uuid:            bindingCopy.UUID,
				password:        bindingCopy.Password,
				refreshInterval: bindingCopy.RefreshInterval,
				httpClient:      bindingCopy.HTTPClient,
			}
			rawSnap, fetchErr := ccClient.fetchSnapshot(fetchCtx, bindingCopy.Origin)
			c.commitCookieCloudFetch(flight, seq, baseGen, baseEpoch, opts, rawSnap, fetchErr)
		}()

		select {
		case <-flight.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.closedCh:
			return nil, ErrSessionCoordinatorClosed
		}

		if flight.err != nil {
			if errors.Is(flight.err, ErrCookieCloudCookiesExpired) {
				return &cookieCloudRefreshResult{
					Dedicated:          true,
					ExpiredFingerprint: flight.expiredFP,
				}, flight.err
			}
			return nil, flight.err
		}
		c.mu.Lock()
		res := &cookieCloudRefreshResult{
			Generation:  c.generation,
			Fingerprint: c.currentFingerprint,
			Dedicated:   c.currentDedicated,
		}
		c.mu.Unlock()
		return res, nil
	}
}

func (c *SessionCoordinator) commitCookieCloudFetch(
	flight *cookieCloudFlight,
	seq uint64,
	baseGen uint64,
	baseEpoch int64,
	opts cookieCloudRefreshOpts,
	rawSnap *cookieCloudSnapshot,
	fetchErr error,
) {
	defer close(flight.done)

	now := c.nowFn()

	if fetchErr != nil {
		c.mu.Lock()
		if c.ccFlight == flight {
			c.ccFlight = nil
		}
		c.lastCookieCloudFailure = now
		c.lastCookieCloudError = fetchErr
		if errors.Is(fetchErr, ErrCookieCloudCookiesExpired) && rawSnap != nil && rawSnap.Fingerprint != "" {
			c.lastExpiredFingerprint = rawSnap.Fingerprint
			flight.expiredFP = rawSnap.Fingerprint
			flight.dedicated = true
		}
		flight.err = fetchErr
		c.mu.Unlock()
		return
	}

	if rawSnap == nil || len(rawSnap.Cookies) == 0 {
		err := fmt.Errorf("%w: CookieCloud contains no JavDB cookies", ErrCookieCloudUnavailable)
		c.mu.Lock()
		if c.ccFlight == flight {
			c.ccFlight = nil
		}
		c.lastCookieCloudFailure = now
		c.lastCookieCloudError = err
		flight.err = err
		c.mu.Unlock()
		return
	}

	// 检查代次/序号：避免早发晚到的 CookieCloud 读取覆盖已发布的更新会话。
	c.mu.Lock()
	staleRead := false
	if opts.fromCallback && opts.targetEpoch > 0 && opts.targetEpoch < c.latestSessionEpoch {
		staleRead = true
	} else if !opts.fromCallback && (c.generation > baseGen || c.latestSessionEpoch > baseEpoch || seq < c.lastCommittedFetchSeq) {
		staleRead = true
	}

	if staleRead {
		if c.ccFlight == flight {
			c.ccFlight = nil
		}
		flight.snapshot = c.latestSnapshot
		flight.dedicated = c.currentDedicated
		c.mu.Unlock()
		return
	}

	nextGen := c.generation + 1
	nextEpoch := c.latestSessionEpoch
	if opts.targetEpoch > nextEpoch {
		nextEpoch = opts.targetEpoch
	}

	snapshot := SessionSnapshot{
		Origin:       rawSnap.Origin,
		Fingerprint:  rawSnap.Fingerprint,
		Generation:   nextGen,
		SessionEpoch: nextEpoch,
		Dedicated:    rawSnap.Dedicated,
		Cookies:      rawSnap.Cookies,
		HostOnly:     rawSnap.HostOnly,
		FetchedAt:    now,
	}

	targets := append([]SessionTarget(nil), c.targets...)
	c.mu.Unlock()

	// 向所有已注册目标同步写入 CookieJar 并清理消失 Cookie。
	var applyErr error
	for _, target := range targets {
		if err := target.ApplySessionSnapshot(snapshot); err != nil && applyErr == nil {
			applyErr = err
		}
	}

	c.mu.Lock()
	if c.ccFlight == flight {
		c.ccFlight = nil
	}
	if applyErr != nil {
		c.lastCookieCloudFailure = now
		c.lastCookieCloudError = fmt.Errorf("apply CookieCloud cookies: %w", applyErr)
		flight.err = c.lastCookieCloudError
		c.mu.Unlock()
		return
	}

	// 再次检查在解锁应用期间是否已被更新代次超越。
	if snapshot.Generation > c.generation {
		c.generation = snapshot.Generation
		if snapshot.SessionEpoch > c.latestSessionEpoch {
			c.latestSessionEpoch = snapshot.SessionEpoch
		}
		c.currentFingerprint = snapshot.Fingerprint
		c.currentDedicated = snapshot.Dedicated
		c.lastCommittedFetchSeq = seq
		c.cookieCloudLoaded = true
		c.lastCookieCloudSuccess = now
		c.lastCookieCloudFailure = time.Time{}
		c.lastCookieCloudError = nil
		c.lastExpiredFingerprint = ""
		snapCopy := snapshot
		c.latestSnapshot = &snapCopy
	}
	flight.snapshot = c.latestSnapshot
	flight.dedicated = c.currentDedicated
	c.mu.Unlock()
}

// recoverSession 编排远程 AutoFilm 重登通知单飞、按契约公式等待回调，以及等待截止前的最后一次 CookieCloud 兜底。
func (c *SessionCoordinator) recoverSession(
	ctx context.Context,
	requestDeadline time.Time,
	failedFingerprint string,
	baseGeneration uint64,
	reason string,
) (bool, error) {
	if c == nil || !c.enabled {
		return false, ErrSessionSyncDisabled
	}
	if !isLowerHex(failedFingerprint, cookieFingerprintHexLength) {
		return false, fmt.Errorf("%w: invalid failed cookie fingerprint", ErrCookieCloudOwnershipInvalid)
	}
	switch reason {
	case "login_required", "forbidden", "cookies_expired":
	default:
		return false, fmt.Errorf("%w: unsupported recovery reason", ErrInvalidSessionEvent)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := c.nowFn()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, ErrSessionCoordinatorClosed
	}

	// 校验所有已注册目标的绑定一致性。
	if binding, err := c.resolveBindingLocked(nil); err != nil || binding == nil {
		c.mu.Unlock()
		if err != nil {
			return false, err
		}
		return false, ErrSessionSyncDisabled
	}

	// 如果期间已经有其他并发请求或后台通知发布了更新的有效会话，直接复用！
	if c.generation > baseGeneration && c.currentDedicated &&
		c.currentFingerprint != "" && c.currentFingerprint != failedFingerprint {
		c.mu.Unlock()
		return true, nil
	}

	// 检查熔断与冷却状态。
	if now.Before(c.challengeUntil) {
		c.mu.Unlock()
		return false, ErrSessionInteractiveChallenge
	}
	if now.Before(c.rateLimitUntil) {
		c.mu.Unlock()
		return false, ErrSessionRateLimited
	}

	var flight *remoteRefreshFlight
	if c.activeFlight != nil {
		flight = c.activeFlight
		flight.addWaiter()
		c.mu.Unlock()
	} else {
		if now.Before(c.remoteCooldownUntil) {
			reasonCopy := c.remoteCooldownReason
			c.mu.Unlock()
			return false, fmt.Errorf("%w: %s", ErrSessionCooldown, reasonCopy)
		}

		reqID, err := generateRequestID()
		if err != nil {
			c.mu.Unlock()
			return false, err
		}
		flight = &remoteRefreshFlight{
			requestID:         reqID,
			reason:            reason,
			failedFingerprint: failedFingerprint,
			baseGeneration:    baseGeneration,
			startedAt:         now,
			ackCh:             make(chan struct{}),
			done:              make(chan struct{}),
			mergedWaiters:     1,
		}
		// 契约 1.6：发起前先登记 request_id 与等待通道，防止回调早于 202 响应到达而丢失。
		c.activeFlight = flight
		c.flightsByReqID[reqID] = flight
		c.mu.Unlock()

		c.workerWG.Add(1)
		go c.runRemoteRefreshFlight(flight)
	}

	// 等待 AutoFilm 受理响应（或直接终态），计算 wait_deadline = min(ack_time + 75s, request_deadline - 11s)。
	reserve := c.fallbackReserve
	if reserve < 0 {
		reserve = 0
	}
	maxWaitCutoff := requestDeadline.Add(-reserve)

	select {
	case <-flight.done:
		succeeded, _, _, err := flight.result()
		return succeeded, err
	case <-flight.ackCh:
	case <-ctx.Done():
		return false, ctx.Err()
	case <-c.closedCh:
		return false, ErrSessionCoordinatorClosed
	}

	// 再次检查是否已经完成（例如 200 终态响应或回调先于 202 到达）。
	select {
	case <-flight.done:
		succeeded, _, _, err := flight.result()
		return succeeded, err
	default:
	}

	flight.mu.Lock()
	ackTime := flight.ackTime
	flight.mu.Unlock()
	if ackTime.IsZero() {
		ackTime = c.nowFn()
	}

	waitDeadline := ackTime.Add(c.recoveryWait)
	if maxWaitCutoff.Before(waitDeadline) {
		waitDeadline = maxWaitCutoff
	}

	remainingWait := waitDeadline.Sub(c.nowFn())
	if remainingWait > 0 {
		timer := time.NewTimer(remainingWait)
		defer timer.Stop()
		select {
		case <-flight.done:
			succeeded, _, _, err := flight.result()
			return succeeded, err
		case <-timer.C:
			// 等待超时，进入最终 CookieCloud 强刷兜底。
		case <-ctx.Done():
			return false, ctx.Err()
		case <-c.closedCh:
			return false, ErrSessionCoordinatorClosed
		}
	}

	// 契约 1.9：未收到回调时，在等待截止前执行最后一次 CookieCloud 强刷兜底（3s 独立限时）。
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	fallbackBudget := c.cookieCloudTimeout
	if rem := requestDeadline.Sub(c.nowFn()); rem < fallbackBudget {
		fallbackBudget = rem
	}
	if fallbackBudget <= 0 {
		return false, context.DeadlineExceeded
	}

	fallbackCtx, fallbackCancel := context.WithTimeout(ctx, fallbackBudget)
	defer fallbackCancel()

	fallbackRes, fallbackErr := c.forceCookieCloudRefresh(fallbackCtx, cookieCloudRefreshOpts{
		bypassCooldown: true,
		timeout:        fallbackBudget,
	})
	if fallbackErr == nil && fallbackRes != nil && fallbackRes.Dedicated &&
		fallbackRes.Fingerprint != "" && fallbackRes.Fingerprint != failedFingerprint {
		// 兜底发现有效新会话：同时唤醒共享单飞并设置成功冷却。
		c.mu.Lock()
		c.setCooldownLocked(c.nowFn(), cooldownSuccessDuration, "fallback_refreshed")
		if c.activeFlight == flight {
			c.clearFlightLocked(flight)
		}
		flight.finish(true, fallbackRes.Generation, fallbackRes.Fingerprint, nil)
		c.mu.Unlock()
		log.Printf("JavDB session fallback CookieCloud succeeded fp=%s",
			shortFingerprint(fallbackRes.Fingerprint))
		return true, nil
	}

	if fallbackErr != nil && !errors.Is(fallbackErr, ErrCookieCloudCookiesExpired) {
		return false, fallbackErr
	}
	return false, context.DeadlineExceeded
}

func (c *SessionCoordinator) runRemoteRefreshFlight(flight *remoteRefreshFlight) {
	defer c.workerWG.Done()

	submitStarted := c.nowFn()
	submitDeadline := submitStarted.Add(c.submitTimeout)

	statusCode, respBody, respHeaders, err := c.submitRefreshWithRetry(flight, submitDeadline)
	if err != nil {
		if flight.finish(false, flight.baseGeneration, flight.failedFingerprint, fmt.Errorf("%w: submit failed", ErrSessionCooldown)) {
			c.mu.Lock()
			c.setCooldownLocked(c.nowFn(), cooldownFailureDuration, "submit_failed")
			c.clearFlightLocked(flight)
			c.mu.Unlock()
			log.Printf("JavDB session refresh submit failed reason=%s fp=%s elapsed=%s",
				flight.reason, shortFingerprint(flight.failedFingerprint), c.nowFn().Sub(submitStarted).Round(time.Millisecond))
		}
		return
	}

	switch statusCode {
	case http.StatusAccepted:
		var ack autoFilmAckResponse
		if jsonErr := decodeStrictJSON(respBody, &ack); jsonErr != nil ||
			ack.RequestID != flight.requestID ||
			(ack.Status != "accepted" && ack.Status != "joined") {
			c.mu.Lock()
			c.setCooldownLocked(c.nowFn(), cooldownFailureDuration, "invalid_ack")
			c.clearFlightLocked(flight)
			c.mu.Unlock()
			flight.finish(false, flight.baseGeneration, flight.failedFingerprint, ErrInvalidSessionEvent)
			return
		}
		flight.markAck(c.nowFn())
		log.Printf("JavDB session refresh accepted status=%s reason=%s fp=%s",
			ack.Status, flight.reason, shortFingerprint(flight.failedFingerprint))

		// 保底生命周期定时器，避免远端丢失回调导致 activeFlight 永久驻留。
		lifetime := c.flightMaxLifetime
		if lifetime <= 0 {
			lifetime = defaultFlightMaxLifetime
		}
		timer := time.NewTimer(lifetime)
		defer timer.Stop()
		select {
		case <-flight.done:
		case <-c.closedCh:
			flight.finish(false, flight.baseGeneration, flight.failedFingerprint, ErrSessionCoordinatorClosed)
		case <-timer.C:
			c.mu.Lock()
			c.clearFlightLocked(flight)
			c.mu.Unlock()
			flight.finish(false, flight.baseGeneration, flight.failedFingerprint, context.DeadlineExceeded)
		}

	case http.StatusOK:
		// AutoFilm 同步返回终态 JSON（同 SessionEvent 格式）。
		var event SessionEvent
		if jsonErr := decodeStrictJSON(respBody, &event); jsonErr != nil {
			c.mu.Lock()
			c.setCooldownLocked(c.nowFn(), cooldownFailureDuration, "invalid_terminal")
			c.clearFlightLocked(flight)
			c.mu.Unlock()
			flight.finish(false, flight.baseGeneration, flight.failedFingerprint, ErrInvalidSessionEvent)
			return
		}
		if err := ValidateSessionEvent(event); err != nil {
			c.mu.Lock()
			c.setCooldownLocked(c.nowFn(), cooldownFailureDuration, "invalid_terminal")
			c.clearFlightLocked(flight)
			c.mu.Unlock()
			flight.finish(false, flight.baseGeneration, flight.failedFingerprint, err)
			return
		}
		c.processSessionEvent(event)
		select {
		case <-flight.done:
		default:
			flight.markAck(c.nowFn())
		}

	case http.StatusTooManyRequests:
		var rej autoFilmAckResponse
		_ = decodeStrictJSON(respBody, &rej)
		retryAfter := parseRetryAfterHeader(respHeaders.Get("Retry-After"), c.nowFn())
		c.mu.Lock()
		now := c.nowFn()
		var retErr error
		switch rej.Reason {
		case "challenge":
			dur := cooldownInteractiveChallenge
			if retryAfter > dur {
				dur = retryAfter
			}
			c.setChallengeCooldownLocked(now, dur)
			retErr = ErrSessionInteractiveChallenge
		case "cooldown":
			dur := cooldownSuccessDuration
			if retryAfter > 0 {
				dur = retryAfter
				if dur < time.Second {
					dur = time.Second
				}
			}
			c.setCooldownLocked(now, dur, "cooldown")
			retErr = fmt.Errorf("%w: cooldown", ErrSessionCooldown)
		default:
			dur := cooldownRateLimitMinDuration
			if retryAfter > dur {
				dur = retryAfter
			}
			c.setRateLimitCooldownLocked(now, dur)
			retErr = ErrSessionRateLimited
		}
		c.clearFlightLocked(flight)
		c.mu.Unlock()
		flight.finish(false, flight.baseGeneration, flight.failedFingerprint, retErr)
		log.Printf("JavDB session refresh throttled reason=%s fp=%s",
			rej.Reason, shortFingerprint(flight.failedFingerprint))

	default:
		var rej autoFilmAckResponse
		_ = decodeStrictJSON(respBody, &rej)
		c.mu.Lock()
		c.setCooldownLocked(c.nowFn(), cooldownFailureDuration, fmt.Sprintf("http_%d", statusCode))
		c.clearFlightLocked(flight)
		c.mu.Unlock()
		flight.finish(false, flight.baseGeneration, flight.failedFingerprint, fmt.Errorf("%w: autofilm rejected (%d)", ErrSessionCooldown, statusCode))
		log.Printf("JavDB session refresh rejected http_status=%d reason=%s fp=%s",
			statusCode, rej.Reason, shortFingerprint(flight.failedFingerprint))
	}
}

func (c *SessionCoordinator) submitRefreshWithRetry(
	flight *remoteRefreshFlight,
	submitDeadline time.Time,
) (int, []byte, http.Header, error) {
	payload, err := json.Marshal(autoFilmRefreshRequest{
		RequestID:         flight.requestID,
		Reason:            flight.reason,
		CookieFingerprint: flight.failedFingerprint,
	})
	if err != nil {
		return 0, nil, nil, err
	}
	endpoint := c.autoFilmBaseURL + autoFilmRefreshPath

	var lastErr error
	// 契约 2.1：MetaTube 向 AutoFilm 提交总预算 3s，响应丢失可在总提交预算内用相同 request_id 重试 1 次。
	for attempt := 0; attempt < 2; attempt++ {
		remaining := submitDeadline.Sub(c.nowFn())
		if remaining <= 0 {
			if lastErr != nil {
				return 0, nil, nil, lastErr
			}
			return 0, nil, nil, context.DeadlineExceeded
		}

		reqCtx, cancel := context.WithTimeout(context.Background(), remaining)
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if reqErr != nil {
			cancel()
			return 0, nil, nil, reqErr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+c.autoFilmRefreshToken)

		resp, doErr := c.httpClient.Do(req)
		if doErr != nil {
			cancel()
			lastErr = doErr
			// 若回调已经提前完成，直接停止重试。
			select {
			case <-flight.done:
				return 0, nil, nil, doErr
			case <-c.closedCh:
				return 0, nil, nil, ErrSessionCoordinatorClosed
			default:
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxInternalRespBytes+1))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if len(body) > maxInternalRespBytes {
			return resp.StatusCode, nil, resp.Header, errors.New("internal response exceeded size limit")
		}
		return resp.StatusCode, body, resp.Header, nil
	}
	if lastErr != nil {
		return 0, nil, nil, lastErr
	}
	return 0, nil, nil, context.DeadlineExceeded
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// 拒绝尾随 JSON / 额外数据。
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func generateRequestID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func parseRetryAfterHeader(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(value); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second
		}
		return 0
	}
	if ts, err := http.ParseTime(value); err == nil {
		if diff := ts.Sub(now); diff > 0 {
			return diff
		}
	}
	return 0
}
