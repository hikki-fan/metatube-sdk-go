package javdb

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gocolly/colly/v2"
	"golang.org/x/net/html"
	"golang.org/x/text/language"

	"github.com/metatube-community/metatube-sdk-go/common/chrometransport"
	"github.com/metatube-community/metatube-sdk-go/common/fetch"
	"github.com/metatube-community/metatube-sdk-go/common/parser"
	"github.com/metatube-community/metatube-sdk-go/model"
	"github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/internal/scraper"
)

var (
	_ provider.ActorProvider        = (*JavDBActor)(nil)
	_ provider.ActorSearcher        = (*JavDBActor)(nil)
	_ provider.Fetcher              = (*JavDBActor)(nil)
	_ provider.ProxySetter          = (*JavDBActor)(nil)
	_ provider.RequestTimeoutSetter = (*JavDBActor)(nil)
	_ provider.ConfigSetter         = (*JavDBActor)(nil)
	_ SessionTarget                 = (*JavDBActor)(nil)
	_ javDBLocalSessionOps          = (*JavDBActor)(nil)
)

const (
	ActorProviderName = "JavDBActor"
	ActorPriority     = 1000
	actorBaseURL      = "https://javdb.com/"
	actorPageURL      = "https://javdb.com/actors/%s"
	actorSearchURL    = "https://javdb.com/search?f=actor&q=%s"
)

type JavDBActor struct {
	*fetch.Fetcher
	*scraper.Scraper
	// searchEndpoint is kept overridable for fixture tests. Production uses
	// actorSearchURL and still builds the keyword through QueryEscape.
	searchEndpoint string
	pageEndpoint   string

	originBaseURL string

	mirrorMu         sync.Mutex
	mirrorEnabled    bool
	mirrorBaseURL    string
	mirrorProxy      string
	mirrorTimeout    time.Duration
	mirrorMode       string
	mirrorUsername   string
	mirrorPassword   string
	mirrorConfigured bool
	mirror           javDBActorMirror

	cookieCloudMu                 sync.Mutex
	cookieCloud                   *cookieCloudClient
	cookieCloudProxy              string
	cookieCloudHTTPClient         *http.Client
	cookieCloudTimeout            time.Duration
	cookieCloudLastAttempt        time.Time
	cookieCloudLastSuccess        time.Time
	cookieCloudLastFailure        time.Time
	cookieCloudLoaded             bool
	cookieCloudLastError          error
	cookieCloudFingerprint        string
	cookieCloudDedicated          bool
	cookieCloudExpiredFingerprint string

	sessionCoordinatorMu sync.RWMutex
	sessionCoordinator   *SessionCoordinator
	managedCookies       managedCookieJarState

	browserTransport *chrometransport.Transport
}

func NewActor() *JavDBActor {
	fetchCfg := &fetch.Config{
		UserAgent:     defaultJavDBUserAgent,
		Referer:       actorBaseURL,
		Headers:       javDBImageHeaders(actorBaseURL),
		EnableCookies: true,
	}
	scraperOpts := []scraper.Option{
		scraper.WithUserAgent(defaultJavDBUserAgent),
		scraper.WithHeaders(javDBDocumentHeaders(actorBaseURL)),
		scraper.WithCookies(actorBaseURL, []*http.Cookie{
			{Name: "locale", Value: "zh-CN"},
		}),
	}
	browserTransport, _ := chrometransport.New()
	if browserTransport != nil {
		fetchCfg.Transport = browserTransport
		scraperOpts = append(scraperOpts, scraper.WithTransport(browserTransport))
	}
	return &JavDBActor{
		Fetcher: fetch.Default(fetchCfg),
		Scraper: scraper.NewDefaultScraper(
			ActorProviderName, actorBaseURL, ActorPriority,
			language.Japanese,
			scraperOpts...),
		originBaseURL:    actorBaseURL,
		searchEndpoint:   actorSearchURL,
		pageEndpoint:     actorPageURL,
		mirrorEnabled:    defaultMirrorEnabled,
		mirrorBaseURL:    defaultMirrorBaseURL,
		mirrorTimeout:    defaultMirrorTimeout,
		mirrorMode:       defaultMirrorMode,
		browserTransport: browserTransport,
	}
}

func (jdb *JavDBActor) shouldUseMirror(targetOriginURL string) bool {
	jdb.mirrorMu.Lock()
	enabled := jdb.mirrorEnabled
	configured := jdb.mirrorConfigured || jdb.mirror != nil
	jdb.mirrorMu.Unlock()
	if !enabled {
		return false
	}
	return configured || isJavDBOriginURL(targetOriginURL)
}

func (jdb *JavDBActor) isMirrorOnly(targetOriginURL string) bool {
	jdb.mirrorMu.Lock()
	enabled := jdb.mirrorEnabled
	configured := jdb.mirrorConfigured || jdb.mirror != nil
	mode := jdb.mirrorMode
	jdb.mirrorMu.Unlock()
	return enabled && mode == mirrorModeOnly && (configured || isJavDBOriginURL(targetOriginURL))
}

func (jdb *JavDBActor) getMirrorClient() (javDBActorMirror, error) {
	jdb.mirrorMu.Lock()
	defer jdb.mirrorMu.Unlock()
	if !jdb.mirrorEnabled {
		return nil, nil
	}
	if jdb.mirror != nil {
		return jdb.mirror, nil
	}
	base := strings.TrimSpace(jdb.mirrorBaseURL)
	if base == "" {
		base = defaultMirrorBaseURL
	}
	timeout := jdb.mirrorTimeout
	if timeout <= 0 {
		timeout = defaultMirrorTimeout
	}
	client, err := newMirrorClientWithCredentials(base, jdb.mirrorProxy, timeout, jdb.mirrorUsername, jdb.mirrorPassword)
	if err != nil {
		return nil, err
	}
	jdb.mirror = client
	return client, nil
}

// SetProxy applies the provider proxy to JavDBActor page/image requests and
// CookieCloud. Chrome TLS impersonation is updated in place so colly does not
// replace the transport with a plain Go client.
func (jdb *JavDBActor) SetProxy(proxyURL string) error {
	if jdb.browserTransport != nil {
		if err := jdb.browserTransport.SetProxy(proxyURL); err != nil {
			return err
		}
	} else if err := jdb.Scraper.SetProxy(proxyURL); err != nil {
		return err
	}
	jdb.cookieCloudMu.Lock()
	jdb.cookieCloudProxy = proxyURL
	jdb.cookieCloudHTTPClient = nil
	jdb.cookieCloudMu.Unlock()
	jdb.mirrorMu.Lock()
	jdb.mirrorProxy = proxyURL
	jdb.mirror = nil
	jdb.mirrorMu.Unlock()
	return nil
}

// SetRequestTimeout sets timeout for scraper, Chrome TLS client, and CookieCloud.
func (jdb *JavDBActor) SetRequestTimeout(timeout time.Duration) {
	jdb.Scraper.SetRequestTimeout(timeout)
	if jdb.browserTransport != nil {
		_ = jdb.browserTransport.SetTimeout(timeout)
	}
	jdb.cookieCloudMu.Lock()
	jdb.cookieCloudTimeout = timeout
	jdb.cookieCloudHTTPClient = nil
	jdb.cookieCloudMu.Unlock()
}

// SetSessionCoordinator 绑定共享会话协调器；若协调器非空，同时将其注册为同步目标。
func (jdb *JavDBActor) SetSessionCoordinator(c *SessionCoordinator) {
	jdb.sessionCoordinatorMu.Lock()
	jdb.sessionCoordinator = c
	jdb.sessionCoordinatorMu.Unlock()
	if c != nil {
		if err := c.Register(jdb); err != nil {
			log.Printf("JavDBActor session coordinator register warning: %v", err)
		}
	}
}

func (jdb *JavDBActor) getSessionCoordinator() *SessionCoordinator {
	jdb.sessionCoordinatorMu.RLock()
	defer jdb.sessionCoordinatorMu.RUnlock()
	return jdb.sessionCoordinator
}

// CookieCloudBinding 实现 SessionTarget，返回当前标准化的 CookieCloud 与原站绑定信息。
func (jdb *JavDBActor) CookieCloudBinding() (CookieCloudBinding, bool) {
	jdb.cookieCloudMu.Lock()
	defer jdb.cookieCloudMu.Unlock()
	if jdb.cookieCloud == nil {
		return CookieCloudBinding{}, false
	}
	origin := jdb.originBaseURL
	if origin == "" {
		origin = actorBaseURL
	}
	normalizedOrigin, err := normalizeOriginURL(origin)
	if err != nil {
		normalizedOrigin = "https://javdb.com"
	}
	return CookieCloudBinding{
		Host:            jdb.cookieCloud.host,
		UUID:            jdb.cookieCloud.uuid,
		Password:        jdb.cookieCloud.password,
		Origin:          normalizedOrigin,
		RefreshInterval: jdb.cookieCloud.refreshInterval,
		HTTPClient:      jdb.cookieCloudHTTPClientLocked(),
	}, true
}

// ApplySessionSnapshot 实现 SessionTarget，将验证后的 Cookie 快照同步写入 Scraper 与 Fetcher Jar，
// 并对上次存在而本次消失的受管 Cookie 写入过期删除条目。
func (jdb *JavDBActor) ApplySessionSnapshot(snapshot SessionSnapshot) error {
	if err := jdb.managedCookies.ApplySnapshot(jdb.SetCookies, snapshot); err != nil {
		return err
	}
	jdb.cookieCloudMu.Lock()
	jdb.cookieCloudLoaded = true
	jdb.cookieCloudLastSuccess = snapshot.FetchedAt
	if jdb.cookieCloudLastSuccess.IsZero() {
		jdb.cookieCloudLastSuccess = time.Now()
	}
	jdb.cookieCloudLastFailure = time.Time{}
	jdb.cookieCloudLastError = nil
	jdb.cookieCloudFingerprint = snapshot.Fingerprint
	jdb.cookieCloudDedicated = snapshot.Dedicated
	jdb.cookieCloudExpiredFingerprint = ""
	jdb.cookieCloudMu.Unlock()
	return nil
}

// SessionGeneration 实现 SessionTarget，返回当前已应用的本地会话代次。
func (jdb *JavDBActor) SessionGeneration() uint64 {
	return jdb.managedCookies.Generation()
}

// SetCookies applies cookies to both scraper and fetcher.
func (jdb *JavDBActor) SetCookies(rawURL string, cookies []*http.Cookie) error {
	if err := jdb.Scraper.SetCookies(rawURL, cookies); err != nil {
		return err
	}
	return jdb.Fetcher.SetCookies(rawURL, cookies)
}

// SetConfig enables optional CookieCloud session synchronization for JavDBActor.
// Environment variables:
//
//	MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_HOST
//	MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_UUID
//	MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_PASSWORD
//	MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_REFRESH_INTERVAL (optional)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_USER_AGENT (optional; TLS fingerprint stays Chrome 150)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__BASE_URL (optional, defaults to https://javdb.com/)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__MIRROR_ENABLED (optional, defaults to false)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__MIRROR_BASE_URL (optional, defaults to https://jdforrepam.com/api)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__MIRROR_TIMEOUT (optional, defaults to 8s)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__MIRROR_MODE (optional, defaults to mirror-only)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__MIRROR_USERNAME (optional; requires MIRROR_PASSWORD)
//	MT_ACTOR_PROVIDER_JAVDBACTOR__MIRROR_PASSWORD (optional; requires MIRROR_USERNAME)
func (jdb *JavDBActor) SetConfig(config provider.Config) error {
	if config == nil {
		return nil
	}
	var mirrorEnabled *bool
	if value, ok := configValue(config, "mirror_enabled", "javdb_mirror_enabled"); ok && value != "" {
		enabled, err := parseMirrorBool(value)
		if err != nil {
			return fmt.Errorf("invalid JavDBActor mirror enabled setting")
		}
		mirrorEnabled = &enabled
	}
	var mirrorBase string
	var mirrorBaseConfigured bool
	if value, ok := configValue(config, "mirror_base_url", "javdb_mirror_base_url"); ok && value != "" {
		var err error
		mirrorBase, err = normalizeMirrorBaseURL(value)
		if err != nil {
			return err
		}
		mirrorBaseConfigured = true
	}
	var mirrorMode string
	var mirrorModeConfigured bool
	if value, ok := configValue(config, "mirror_mode", "javdb_mirror_mode", "source_mode"); ok && value != "" {
		var err error
		mirrorMode, err = parseMirrorMode(value)
		if err != nil {
			return fmt.Errorf("invalid JavDBActor mirror mode")
		}
		mirrorModeConfigured = true
	}
	var mirrorTimeout time.Duration
	if value, ok := configValue(config, "mirror_timeout", "javdb_mirror_timeout"); ok && value != "" {
		var err error
		mirrorTimeout, err = time.ParseDuration(value)
		if err != nil || mirrorTimeout <= 0 {
			return fmt.Errorf("invalid JavDBActor mirror timeout")
		}
	}
	mirrorUsername, mirrorPassword, mirrorCredentialsSet, err := parseMirrorCredentials(config)
	if err != nil {
		return err
	}
	if mirrorEnabled != nil || mirrorBaseConfigured || mirrorModeConfigured || mirrorTimeout > 0 || mirrorCredentialsSet {
		jdb.mirrorMu.Lock()
		if mirrorEnabled != nil {
			jdb.mirrorEnabled = *mirrorEnabled
		}
		if mirrorBaseConfigured {
			jdb.mirrorBaseURL = mirrorBase
			jdb.mirrorConfigured = true
		}
		if mirrorModeConfigured {
			jdb.mirrorMode = mirrorMode
		}
		if mirrorTimeout > 0 {
			jdb.mirrorTimeout = mirrorTimeout
		}
		if mirrorCredentialsSet {
			jdb.mirrorUsername = mirrorUsername
			jdb.mirrorPassword = mirrorPassword
		}
		jdb.mirror = nil
		jdb.mirrorMu.Unlock()
	}
	baseUpdated := false
	if value, ok := configValue(config, "base_url", "javdb_base_url"); ok && value != "" {
		base, err := normalizeJavDBBaseURL(value)
		if err != nil {
			return err
		}
		jdb.cookieCloudMu.Lock()
		jdb.originBaseURL = base
		jdb.cookieCloudMu.Unlock()
		jdb.pageEndpoint = base + "actors/%s"
		jdb.searchEndpoint = base + "search?f=actor&q=%s"
		jdb.Scraper.SetHeaders(javDBDocumentHeaders(base))
		jdb.Scraper.SetReferer(base)
		jdb.Fetcher.SetHeaders(javDBImageHeaders(base))
		jdb.Fetcher.SetReferer(base)
		baseUpdated = true
	}
	host, hostSet := configValue(config, "cookiecloud_host", "cookie_cloud_host")
	uuid, uuidSet := configValue(config, "cookiecloud_uuid", "cookie_cloud_uuid")
	password, passwordSet := configValue(config, "cookiecloud_password", "cookie_cloud_password")
	if !hostSet && !uuidSet && !passwordSet {
		if baseUpdated {
			if coord := jdb.getSessionCoordinator(); coord != nil {
				if err := coord.Register(jdb); err != nil {
					log.Printf("JavDBActor session coordinator re-register warning: %v", err)
				}
			}
		}
		return nil
	}
	if host == "" || uuid == "" || password == "" {
		return fmt.Errorf("JavDBActor CookieCloud requires host, uuid and password")
	}
	parsedHost, err := url.Parse(host)
	if err != nil || parsedHost.Host == "" ||
		(parsedHost.Scheme != "http" && parsedHost.Scheme != "https") {
		return fmt.Errorf("invalid JavDBActor CookieCloud host")
	}
	refreshInterval := defaultCookieCloudRefreshInterval
	if value, ok := configValue(config, "cookiecloud_refresh_interval", "cookie_cloud_refresh_interval"); ok && value != "" {
		refreshInterval, err = time.ParseDuration(value)
		if err != nil || refreshInterval < time.Second {
			return fmt.Errorf("invalid JavDBActor CookieCloud refresh interval")
		}
	}
	if value, ok := configValue(config, "cookiecloud_user_agent", "cookie_cloud_user_agent"); ok && value != "" {
		jdb.Scraper.SetUserAgent(value)
		jdb.Fetcher.SetUserAgent(value)
	}

	jdb.cookieCloudMu.Lock()
	jdb.cookieCloud = &cookieCloudClient{
		host:            strings.TrimRight(host, "/"),
		uuid:            uuid,
		password:        password,
		refreshInterval: refreshInterval,
	}
	jdb.cookieCloudLastAttempt = time.Time{}
	jdb.cookieCloudLastSuccess = time.Time{}
	jdb.cookieCloudLastFailure = time.Time{}
	jdb.cookieCloudLoaded = false
	jdb.cookieCloudLastError = nil
	jdb.cookieCloudHTTPClient = nil
	jdb.cookieCloudFingerprint = ""
	jdb.cookieCloudDedicated = false
	jdb.cookieCloudExpiredFingerprint = ""
	jdb.cookieCloudMu.Unlock()
	jdb.managedCookies.Reset()

	if coord := jdb.getSessionCoordinator(); coord != nil {
		if err := coord.Register(jdb); err != nil {
			log.Printf("JavDBActor session coordinator re-register warning: %v", err)
		}
	}
	return nil
}

func (jdb *JavDBActor) cookieCloudHTTPClientLocked() *http.Client {
	if jdb.cookieCloudHTTPClient != nil {
		return jdb.cookieCloudHTTPClient
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		transport = transport.Clone()
	} else {
		transport = &http.Transport{}
	}
	if jdb.cookieCloudProxy != "" {
		if proxyURL, err := url.Parse(jdb.cookieCloudProxy); err == nil {
			transport.Proxy = http.ProxyURL(proxyURL)
		}
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}
	timeout := jdb.cookieCloudTimeout
	if timeout < time.Second {
		timeout = time.Minute
	}
	jdb.cookieCloudHTTPClient = &http.Client{Transport: transport, Timeout: timeout}
	return jdb.cookieCloudHTTPClient
}

func (jdb *JavDBActor) refreshCookieCloudLocked(ctx context.Context, now time.Time, force bool) (*cookieCloudRefreshResult, error) {
	jdb.cookieCloudLastAttempt = now
	jdb.cookieCloud.httpClient = jdb.cookieCloudHTTPClientLocked()
	origin := jdb.originBaseURL
	if origin == "" {
		origin = actorBaseURL
	}
	snapshot, err := jdb.cookieCloud.fetchSnapshot(ctx, origin)
	if err != nil {
		err = jdb.recordCookieCloudRefreshFailure(err)
		if errors.Is(err, ErrCookieCloudCookiesExpired) && snapshot != nil && snapshot.Fingerprint != "" {
			jdb.cookieCloudExpiredFingerprint = snapshot.Fingerprint
			return &cookieCloudRefreshResult{
				Generation:         jdb.managedCookies.Generation(),
				Dedicated:          true,
				ExpiredFingerprint: snapshot.Fingerprint,
			}, err
		}
		if !force && jdb.cookieCloudLoaded {
			return &cookieCloudRefreshResult{
				Generation:     jdb.managedCookies.Generation(),
				Fingerprint:    jdb.cookieCloudFingerprint,
				Dedicated:      jdb.cookieCloudDedicated,
				ReusedExisting: true,
			}, nil
		}
		return nil, err
	}
	if snapshot == nil || len(snapshot.Cookies) == 0 {
		err = jdb.recordCookieCloudRefreshFailure(fmt.Errorf("%w: CookieCloud contains no JavDB cookies", ErrCookieCloudUnavailable))
		if !force && jdb.cookieCloudLoaded {
			return &cookieCloudRefreshResult{
				Generation:     jdb.managedCookies.Generation(),
				Fingerprint:    jdb.cookieCloudFingerprint,
				Dedicated:      jdb.cookieCloudDedicated,
				ReusedExisting: true,
			}, nil
		}
		return nil, err
	}
	nextGen := jdb.managedCookies.Generation() + 1
	sessionSnap := SessionSnapshot{
		Origin:      snapshot.Origin,
		Fingerprint: snapshot.Fingerprint,
		Generation:  nextGen,
		Dedicated:   snapshot.Dedicated,
		Cookies:     snapshot.Cookies,
		HostOnly:    snapshot.HostOnly,
		FetchedAt:   now,
	}
	if err = jdb.managedCookies.ApplySnapshot(jdb.SetCookies, sessionSnap); err != nil {
		err = jdb.recordCookieCloudRefreshFailure(fmt.Errorf("apply CookieCloud cookies: %w", err))
		if !force && jdb.cookieCloudLoaded {
			return &cookieCloudRefreshResult{
				Generation:     jdb.managedCookies.Generation(),
				Fingerprint:    jdb.cookieCloudFingerprint,
				Dedicated:      jdb.cookieCloudDedicated,
				ReusedExisting: true,
			}, nil
		}
		return nil, err
	}
	jdb.cookieCloudLoaded = true
	jdb.cookieCloudLastSuccess = now
	jdb.cookieCloudLastFailure = time.Time{}
	jdb.cookieCloudLastError = nil
	jdb.cookieCloudFingerprint = snapshot.Fingerprint
	jdb.cookieCloudDedicated = snapshot.Dedicated
	jdb.cookieCloudExpiredFingerprint = ""
	return &cookieCloudRefreshResult{
		Generation:  jdb.managedCookies.Generation(),
		Fingerprint: snapshot.Fingerprint,
		Dedicated:   snapshot.Dedicated,
	}, nil
}

func (jdb *JavDBActor) recordCookieCloudRefreshFailure(err error) error {
	jdb.cookieCloudLastFailure = time.Now()
	jdb.cookieCloudLastError = err
	return err
}

func (jdb *JavDBActor) ensureCookieCloudCookies() error {
	if coord := jdb.getSessionCoordinator(); coord != nil {
		_, err := coord.ensureCookieCloudCookies(context.Background())
		return err
	}
	_, err := jdb.ensureLocalCookieCloud(context.Background())
	return err
}

func (jdb *JavDBActor) isCookieCloudConfigured() bool {
	jdb.cookieCloudMu.Lock()
	defer jdb.cookieCloudMu.Unlock()
	return jdb.cookieCloud != nil
}

func (jdb *JavDBActor) ensureLocalCookieCloud(ctx context.Context) (*cookieCloudRefreshResult, error) {
	jdb.cookieCloudMu.Lock()
	defer jdb.cookieCloudMu.Unlock()
	if jdb.cookieCloud == nil {
		return &cookieCloudRefreshResult{}, nil
	}
	now := time.Now()
	if jdb.cookieCloudLoaded && now.Sub(jdb.cookieCloudLastSuccess) < jdb.cookieCloud.refreshInterval {
		return &cookieCloudRefreshResult{
			Generation:     jdb.managedCookies.Generation(),
			Fingerprint:    jdb.cookieCloudFingerprint,
			Dedicated:      jdb.cookieCloudDedicated,
			ReusedExisting: true,
		}, nil
	}
	if !jdb.cookieCloudLastAttempt.IsZero() && now.Sub(jdb.cookieCloudLastAttempt) < time.Minute {
		if jdb.cookieCloudLoaded {
			return &cookieCloudRefreshResult{
				Generation:     jdb.managedCookies.Generation(),
				Fingerprint:    jdb.cookieCloudFingerprint,
				Dedicated:      jdb.cookieCloudDedicated,
				ReusedExisting: true,
			}, nil
		}
		if errors.Is(jdb.cookieCloudLastError, ErrCookieCloudCookiesExpired) {
			return &cookieCloudRefreshResult{
				Generation:         jdb.managedCookies.Generation(),
				Dedicated:          true,
				ExpiredFingerprint: jdb.cookieCloudExpiredFingerprint,
			}, jdb.cookieCloudLastError
		}
		return nil, jdb.cookieCloudLastError
	}
	return jdb.refreshCookieCloudLocked(ctx, now, false)
}

func (jdb *JavDBActor) forceLocalCookieCloud(ctx context.Context, attemptStart time.Time) (*cookieCloudRefreshResult, error) {
	jdb.cookieCloudMu.Lock()
	defer jdb.cookieCloudMu.Unlock()
	if jdb.cookieCloud == nil {
		return nil, errors.New("CookieCloud is not configured")
	}
	if !attemptStart.IsZero() && jdb.cookieCloudLastSuccess.After(attemptStart) {
		return &cookieCloudRefreshResult{
			Generation:     jdb.managedCookies.Generation(),
			Fingerprint:    jdb.cookieCloudFingerprint,
			Dedicated:      jdb.cookieCloudDedicated,
			ReusedExisting: true,
		}, nil
	}
	if !jdb.cookieCloudLastFailure.IsZero() &&
		((!attemptStart.IsZero() && jdb.cookieCloudLastFailure.After(attemptStart)) || time.Since(jdb.cookieCloudLastFailure) < 5*time.Second) {
		if jdb.cookieCloudLastError != nil {
			if errors.Is(jdb.cookieCloudLastError, ErrCookieCloudCookiesExpired) {
				return &cookieCloudRefreshResult{
					Generation:         jdb.managedCookies.Generation(),
					Dedicated:          true,
					ExpiredFingerprint: jdb.cookieCloudExpiredFingerprint,
				}, jdb.cookieCloudLastError
			}
			return nil, jdb.cookieCloudLastError
		}
		return nil, errors.New("CookieCloud refresh recently failed")
	}
	return jdb.refreshCookieCloudLocked(ctx, time.Now(), true)
}

func (jdb *JavDBActor) NormalizeActorID(id string) string {
	return strings.TrimSpace(id)
}

func (jdb *JavDBActor) ParseActorIDFromURL(rawURL string) (string, error) {
	homepage, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	pathClean := strings.TrimRight(homepage.Path, "/")
	if !strings.HasPrefix(pathClean, "/actors/") {
		return "", provider.ErrInvalidURL
	}
	id := path.Base(pathClean)
	if id == "" || id == "/" || id == "actors" {
		return "", provider.ErrInvalidURL
	}
	return jdb.NormalizeActorID(id), nil
}

func (jdb *JavDBActor) GetActorInfoByID(id string) (*model.ActorInfo, error) {
	return jdb.GetActorInfoByIDContext(context.Background(), id)
}

// GetActorInfoByIDContext 带上下文与总预算上限按演员 ID 获取详情，并接入共享会话恢复。
func (jdb *JavDBActor) GetActorInfoByIDContext(ctx context.Context, id string) (*model.ActorInfo, error) {
	endpoint := jdb.pageEndpoint
	if endpoint == "" {
		endpoint = actorPageURL
	}
	return jdb.GetActorInfoByURLContext(ctx, fmt.Sprintf(endpoint, id))
}

func (jdb *JavDBActor) GetActorInfoByURL(rawURL string) (*model.ActorInfo, error) {
	return jdb.GetActorInfoByURLContext(context.Background(), rawURL)
}

// GetActorInfoByURLContext 带上下文与总预算上限获取演员详情，并接入共享会话恢复。
func (jdb *JavDBActor) GetActorInfoByURLContext(ctx context.Context, rawURL string) (*model.ActorInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id, err := jdb.ParseActorIDFromURL(rawURL)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if jdb.shouldUseMirror(rawURL) {
		mirror, mirrorErr := jdb.getMirrorClient()
		if mirrorErr == nil && mirror != nil {
			info, lookupErr := mirror.GetActorInfoByID(id)
			if lookupErr == nil && info != nil && info.ID == id && info.IsValid() {
				return info, nil
			}
			if lookupErr == nil {
				if info != nil && info.ID != id {
					lookupErr = ErrMirrorActorMismatch
				} else {
					lookupErr = ErrMirrorInvalidResponse
				}
			}
			mirrorErr = lookupErr
		}
		if jdb.isMirrorOnly(rawURL) {
			if mirrorErr != nil {
				return nil, fmt.Errorf("JavDB mirror actor lookup failed: %w", mirrorErr)
			}
			return nil, ErrMirrorActorNoResult
		}
	}
	return executeJavDBWithRecovery(ctx, jdb.getSessionCoordinator(), jdb, func(attemptCtx context.Context) (*model.ActorInfo, javDBAttemptOutcome) {
		return jdb.getActorInfoByURLOnceContext(attemptCtx, id, rawURL)
	})
}

func (jdb *JavDBActor) getActorInfoByURLOnceContext(ctx context.Context, id, rawURL string) (*model.ActorInfo, javDBAttemptOutcome) {
	info := &model.ActorInfo{
		ID:       id,
		Provider: jdb.Name(),
		Homepage: rawURL,
		Aliases:  []string{},
		Images:   []string{},
	}

	c := jdb.ClonedCollector()
	// 严禁在克隆 Collector 上调用 SetRequestTimeout（colly v2.3.0 共享 backend，会导致并发竞争）。
	// 统一通过请求级 Collector.Context 控制超时与取消。
	if ctx != nil {
		c.Context = ctx
	}

	var inspection javDBResponseInspection
	c.OnResponse(func(r *colly.Response) {
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBActorContent))
	})
	c.OnError(func(r *colly.Response, err error) {
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBActorContent))
	})

	// Extract Actor Name
	c.OnXML(`//div[contains(@class,"actor-header")]//h2 | //div[contains(@class,"actor-section")]//h2 | //div[contains(@class,"article-header")]//h2 | //h2[contains(@class,"actor-name")] | //h2[contains(@class,"title")]`, func(e *colly.XMLElement) {
		if info.Name != "" {
			return
		}
		if domNode, ok := e.DOM.(*html.Node); ok {
			if name := cleanActorSearchName(extractActorName(domNode)); name != "" {
				info.Name = name
			}
		}
	})
	c.OnXML(`//span[contains(@class,"actor-section-name")] | //span[contains(@class,"section-name")]`, func(e *colly.XMLElement) {
		if info.Name == "" {
			if domNode, ok := e.DOM.(*html.Node); ok {
				info.Name = cleanActorSearchName(extractActorName(domNode))
			}
		}
	})

	// Extract Profile Image
	c.OnXML(`//div[contains(@class,"avatar")] | //span[contains(@class,"avatar")] | //div[contains(@class,"actor-avatar")] | //div[contains(@class,"column-avatar")] | //div[contains(@class,"actor-section")]`, func(e *colly.XMLElement) {
		if len(info.Images) > 0 {
			return
		}
		if avatar := extractActorImageSrc(e); avatar != "" {
			info.Images = append(info.Images, avatar)
		}
	})

	// JavDB currently exposes aliases as section metadata immediately after
	// the actor name. Ignore the movie-count metadata and keep this parser
	// tolerant of locale-specific separators.
	c.OnXML(`//span[contains(@class,"actor-section-name")]/following-sibling::span[contains(@class,"section-meta")]`, func(e *colly.XMLElement) {
		meta := strings.TrimSpace(e.Text)
		if meta == "" || strings.Contains(meta, "部影片") || strings.Contains(meta, "videos") {
			return
		}
		for _, alias := range splitActorAliases(meta) {
			if alias != "" && normalizeActorText(alias) != normalizeActorText(info.Name) {
				info.Aliases = appendActorAlias(info.Aliases, alias)
			}
		}
	})

	// Fallback Profile Image
	c.OnXML(`//meta[@property="og:image"]`, func(e *colly.XMLElement) {
		if len(info.Images) == 0 {
			if content := strings.TrimSpace(e.Attr("content")); content != "" {
				info.Images = append(info.Images, e.Request.AbsoluteURL(content))
			}
		}
	})

	// Extract Bio / Summary from dedicated container if present
	c.OnXML(`//div[contains(@class,"actor-intro")] | //div[contains(@class,"bio")] | //div[contains(@class,"actor-summary")] | //div[contains(@class,"description")]`, func(e *colly.XMLElement) {
		if info.Summary == "" {
			if text := strings.TrimSpace(e.Text); text != "" {
				info.Summary = text
			}
		}
	})

	// Extract Profile Details from panel blocks
	c.OnXML(`//nav[contains(@class,"panel-info") or contains(@class,"panel")]/div[contains(@class,"panel-block")] | //div[contains(@class,"actor-section")]//div[contains(@class,"panel-block")] | //div[contains(@class,"panel-block")]`, func(e *colly.XMLElement) {
		label := strings.TrimSpace(e.ChildText(`.//strong[1]`))
		value := strings.TrimSpace(e.ChildText(`.//span[contains(@class,"value")]`))
		if value == "" {
			fullText := strings.TrimSpace(e.Text)
			if label != "" {
				value = strings.TrimSpace(strings.TrimPrefix(fullText, label))
			}
		}
		labelClean := strings.TrimSuffix(label, ":")
		labelClean = strings.TrimSuffix(labelClean, "：")
		labelClean = strings.TrimSpace(labelClean)

		switch labelClean {
		case "別名", "别名", "曾用名", "藝名", "艺名", "Aliases", "Other Names":
			for _, alias := range strings.FieldsFunc(value, func(r rune) bool {
				return r == ',' || r == '、' || r == '/' || r == '|' || r == ';'
			}) {
				if alias = strings.TrimSpace(alias); alias != "" {
					info.Aliases = append(info.Aliases, alias)
				}
			}
		case "生日", "生年月日", "Birthday", "DOB", "Date of Birth":
			info.Birthday = parser.ParseDate(value)
		case "身高", "身長", "Height":
			info.Height = parser.ParseInt(strings.TrimRight(value, "cm"))
		case "罩杯", "Cup", "Cup Size":
			if match := regexp.MustCompile(`[A-Za-z]`).FindString(value); match != "" {
				info.CupSize = strings.ToUpper(match)
			}
		case "三圍", "三围", "3サイズ", "Measurements":
			info.Measurements, info.CupSize = parseActorMeasurements(value, info.CupSize)
		case "簡介", "简介", "介绍", "紹介", "Bio", "Summary", "Profile":
			if info.Summary == "" {
				info.Summary = strings.TrimSpace(value)
			}
		case "出道", "出道日期", "デビュー", "Debut":
			info.DebutDate = parser.ParseDate(value)
		case "血型", "血液型", "Blood Type", "Blood":
			info.BloodType = strings.TrimSpace(strings.TrimRight(value, "型"))
		case "籍貫", "籍贯", "出身", "地区", "地區", "Nationality", "Origin":
			info.Nationality = strings.TrimSpace(value)
		case "愛好", "爱好", "趣味", "特長", "特长", "Hobby", "Hobbies":
			info.Hobby = strings.TrimSpace(value)
		}
	})

	err := c.Visit(info.Homepage)
	outcome := classifyJavDBAttemptError(inspection, err)
	if outcome.Kind != javDBFailureNone || outcome.Err != nil {
		return nil, outcome
	}
	return info, outcome
}

func (jdb *JavDBActor) SearchActor(keyword string) ([]*model.ActorSearchResult, error) {
	return jdb.SearchActorContext(context.Background(), keyword)
}

// SearchActorContext 带上下文与总预算上限搜索演员，并接入共享会话恢复。
func (jdb *JavDBActor) SearchActorContext(ctx context.Context, keyword string) ([]*model.ActorSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if jdb.shouldUseMirror(jdb.searchEndpoint) {
		mirror, mirrorErr := jdb.getMirrorClient()
		if mirrorErr == nil && mirror != nil {
			results, lookupErr := mirror.SearchActor(keyword)
			if lookupErr == nil {
				return results, nil
			}
			mirrorErr = lookupErr
		}
		if jdb.isMirrorOnly(jdb.searchEndpoint) {
			if mirrorErr != nil {
				return nil, fmt.Errorf("JavDB mirror actor search failed: %w", mirrorErr)
			}
			return nil, nil
		}
	}
	return executeJavDBWithRecovery(ctx, jdb.getSessionCoordinator(), jdb, func(attemptCtx context.Context) ([]*model.ActorSearchResult, javDBAttemptOutcome) {
		return jdb.searchActorOnceContext(attemptCtx, keyword)
	})
}

func (jdb *JavDBActor) searchActorOnceContext(ctx context.Context, keyword string) ([]*model.ActorSearchResult, javDBAttemptOutcome) {
	c := jdb.ClonedCollector()
	if ctx != nil {
		c.Context = ctx
	}

	var inspection javDBResponseInspection
	c.OnResponse(func(r *colly.Response) {
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBActorContent))
	})
	c.OnError(func(r *colly.Response, err error) {
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBActorContent))
	})

	results := make([]*model.ActorSearchResult, 0)

	c.OnXML(`//div[contains(@class,"actors")]//div[contains(@class,"box")] | //div[contains(@class,"actor-item")] | //div[contains(@class,"movie-list")]//div[contains(@class,"item")]/a[contains(@class,"box")] | //div[contains(@class,"grid")]//a[contains(@href,"/actors/")] | //a[contains(@href,"/actors/")]`, func(e *colly.XMLElement) {
		if domNode, ok := e.DOM.(*html.Node); ok && isMaleActorNode(domNode) {
			return
		}
		href := e.Attr("href")
		if href == "" {
			href = e.ChildAttr(`.//a[contains(@href,"/actors/")][1]`, "href")
		}
		if href == "" {
			return
		}
		homepage := e.Request.AbsoluteURL(href)
		id, parseErr := jdb.ParseActorIDFromURL(homepage)
		if parseErr != nil || id == "" {
			return
		}

		for _, r := range results {
			if r.ID == id {
				return
			}
		}

		avatar := extractImageSrc(e, `.//img[1]`)

		var name string
		if domNode, ok := e.DOM.(*html.Node); ok {
			name = cleanActorSearchName(extractActorName(domNode))
		}
		if name == "" {
			name = strings.TrimSpace(e.ChildText(`.//strong[contains(@class,"name")] | .//span[contains(@class,"name")] | .//strong[1]`))
		}
		name = cleanActorSearchName(name)
		if name == "" {
			return
		}

		res := &model.ActorSearchResult{
			ID:       id,
			Name:     name,
			Provider: jdb.Name(),
			Homepage: homepage,
			Images:   []string{},
			Aliases:  []string{},
		}
		if avatar != "" {
			res.Images = append(res.Images, avatar)
		}
		// Some JavDB layouts put aliases in the actor card title, e.g.
		// "Primary Name, Former Name".
		title := strings.TrimSpace(e.Attr("title"))
		if title == "" {
			title = strings.TrimSpace(e.ChildAttr(`.//a[1]`, "title"))
		}
		if title != "" {
			for _, alias := range splitActorAliases(title) {
				if alias != "" && normalizeActorText(alias) != normalizeActorText(res.Name) {
					res.Aliases = appendActorAlias(res.Aliases, alias)
				}
			}
		}

		if meta := strings.TrimSpace(e.ChildText(`.//span[contains(@class,"meta")] | .//div[contains(@class,"meta")] | .//small`)); meta != "" {
			meta = strings.TrimPrefix(meta, "别名:")
			meta = strings.TrimPrefix(meta, "別名:")
			meta = strings.TrimPrefix(meta, "Aliases:")
			for _, alias := range strings.FieldsFunc(meta, func(r rune) bool {
				return r == ',' || r == '、' || r == '/' || r == '|'
			}) {
				if alias = strings.TrimSpace(alias); alias != "" {
					res.Aliases = append(res.Aliases, alias)
				}
			}
		}

		results = append(results, res)
	})

	endpoint := jdb.searchEndpoint
	if endpoint == "" {
		endpoint = actorSearchURL
	}
	err := c.Visit(fmt.Sprintf(endpoint, url.QueryEscape(keyword)))
	outcome := classifyJavDBAttemptError(inspection, err)
	if outcome.Kind != javDBFailureNone || outcome.Err != nil {
		return nil, outcome
	}
	return results, outcome
}

var (
	measurementsBWHRe   = regexp.MustCompile(`(?i)B:?\s*(\d+)(?:[（(]([A-Za-z])[）)])?\s*[/,\s]\s*W:?\s*(\d+)\s*[/,\s]\s*H:?\s*(\d+)`)
	measurementsPlainRe = regexp.MustCompile(`^(\d{2,3})[\s\-/,\.]+([0-9]{2,3})[\s\-/,\.]+([0-9]{2,3})$`)
)

func parseActorMeasurements(s string, existingCup string) (measurements string, cup string) {
	cup = existingCup
	s = strings.TrimSpace(s)
	if s == "" {
		return "", cup
	}

	if match := measurementsBWHRe.FindStringSubmatch(s); len(match) == 5 {
		b := parser.ParseInt(match[1])
		if match[2] != "" && cup == "" {
			cup = strings.ToUpper(match[2])
		}
		w := parser.ParseInt(match[3])
		h := parser.ParseInt(match[4])
		if b > 0 && w > 0 && h > 0 {
			measurements = fmt.Sprintf("B:%d / W:%d / H:%d", b, w, h)
			return measurements, cup
		}
	}

	if match := measurementsPlainRe.FindStringSubmatch(s); len(match) == 4 {
		b := parser.ParseInt(match[1])
		w := parser.ParseInt(match[2])
		h := parser.ParseInt(match[3])
		if b > 0 && w > 0 && h > 0 {
			measurements = fmt.Sprintf("B:%d / W:%d / H:%d", b, w, h)
			return measurements, cup
		}
	}

	var b, w, h int
	for _, item := range strings.FieldsFunc(s, func(r rune) bool {
		return r == '/' || r == ',' || r == ' ' || r == '、'
	}) {
		item = strings.TrimSpace(item)
		if strings.HasPrefix(strings.ToUpper(item), "B:") || strings.HasPrefix(strings.ToUpper(item), "B") {
			raw := strings.TrimPrefix(strings.TrimPrefix(item, "B:"), "B")
			raw = strings.TrimPrefix(raw, ":")
			if sub := regexp.MustCompile(`(\d+)(?:[（(]([A-Za-z])[）)])?`).FindStringSubmatch(raw); len(sub) >= 2 {
				b = parser.ParseInt(sub[1])
				if len(sub) == 3 && sub[2] != "" && cup == "" {
					cup = strings.ToUpper(sub[2])
				}
			}
		} else if strings.HasPrefix(strings.ToUpper(item), "W:") || strings.HasPrefix(strings.ToUpper(item), "W") {
			raw := strings.TrimPrefix(strings.TrimPrefix(item, "W:"), "W")
			raw = strings.TrimPrefix(raw, ":")
			w = parser.ParseInt(raw)
		} else if strings.HasPrefix(strings.ToUpper(item), "H:") || strings.HasPrefix(strings.ToUpper(item), "H") {
			raw := strings.TrimPrefix(strings.TrimPrefix(item, "H:"), "H")
			raw = strings.TrimPrefix(raw, ":")
			h = parser.ParseInt(raw)
		} else if strings.HasPrefix(strings.ToUpper(item), "CUP:") || strings.HasPrefix(strings.ToUpper(item), "CUP") {
			raw := strings.TrimPrefix(strings.TrimPrefix(item, "Cup:"), "Cup")
			raw = strings.TrimPrefix(raw, ":")
			if cupMatch := regexp.MustCompile(`[A-Za-z]`).FindString(raw); cupMatch != "" && cup == "" {
				cup = strings.ToUpper(cupMatch)
			}
		}
	}
	if b > 0 && w > 0 && h > 0 {
		measurements = fmt.Sprintf("B:%d / W:%d / H:%d", b, w, h)
	}
	return measurements, cup
}

func cleanActorSearchName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, " \t\n\r,♀♂")
	for {
		cleaned := actorMovieCountSuffixRE.ReplaceAllString(s, "")
		if cleaned == s {
			break
		}
		s = strings.TrimSpace(cleaned)
	}
	return strings.TrimSpace(s)
}

var actorImageURLRE = regexp.MustCompile(`(?i)url\(\s*["']?([^"')]+)["']?\s*\)`)
var actorMovieCountSuffixRE = regexp.MustCompile(`(?i)\s*\d+\s*(?:部影片|部片|部作品|videos?)\s*$`)

func extractActorImageSrc(e *colly.XMLElement) string {
	if image := extractImageSrc(e, `.//img[1]`); image != "" {
		return image
	}
	styles := []string{e.Attr("style"), e.ChildAttr(`.//img[1]`, "style")}
	for _, style := range styles {
		if match := actorImageURLRE.FindStringSubmatch(style); len(match) == 2 {
			return e.Request.AbsoluteURL(strings.TrimSpace(match[1]))
		}
	}
	return ""
}

func splitActorAliases(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == '，' || r == '、' || r == '/' || r == '|' || r == ';' || r == '；'
	})
}

func normalizeActorText(value string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, strings.TrimSpace(value))
}

func appendActorAlias(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if normalizeActorText(existing) == normalizeActorText(value) {
			return values
		}
	}
	return append(values, value)
}

func init() {
	provider.Register(ActorProviderName, NewActor)
}
