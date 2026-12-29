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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/antchfx/htmlquery"
	"github.com/gocolly/colly/v2"
	"github.com/longbridgeapp/opencc"
	"golang.org/x/net/html"
	"golang.org/x/text/language"

	"github.com/metatube-community/metatube-sdk-go/common/chrometransport"
	"github.com/metatube-community/metatube-sdk-go/common/fetch"
	"github.com/metatube-community/metatube-sdk-go/common/number"
	"github.com/metatube-community/metatube-sdk-go/common/parser"
	"github.com/metatube-community/metatube-sdk-go/model"
	"github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/internal/scraper"
)

var (
	_ provider.MovieProvider              = (*JavDB)(nil)
	_ provider.MovieImageFallbackProvider = (*JavDB)(nil)
	_ provider.MovieSearcher              = (*JavDB)(nil)
	_ provider.Fetcher                    = (*JavDB)(nil)
	_ provider.ProxySetter                = (*JavDB)(nil)
	_ provider.RequestTimeoutSetter       = (*JavDB)(nil)
	_ SessionTarget                       = (*JavDB)(nil)
)

const (
	Name = "JavDB"
	// Prefer JavDB when it returns an exact match. Fuzzy matches from other
	// providers are still ranked by the match score, so they remain fallbacks.
	Priority = 1010
)

var javDBMirrorHostPattern = regexp.MustCompile(`^javdb(?:\d+)?\.com$`)

func normalizeJavDBBaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("invalid JavDB base URL")
	}
	host := strings.ToLower(parsed.Hostname())
	if !javDBMirrorHostPattern.MatchString(host) || parsed.Port() != "" {
		return "", fmt.Errorf("invalid JavDB base URL")
	}
	return "https://" + host + "/", nil
}

const (
	baseURL   = "https://javdb.com/"
	movieURL  = "https://javdb.com/v/%s"
	searchURL = "https://javdb.com/search?f=all&q=%s"

	defaultMirrorEnabled = false
	defaultMirrorBaseURL = "https://jdforrepam.com/api"
	defaultMirrorTimeout = 8 * time.Second
	defaultMirrorMode    = mirrorModeOnly
)

const (
	mirrorModeOnly     = "mirror-only"
	mirrorModeFallback = "mirror-fallback"
)

// ErrLoginRequired is returned when JavDB redirects a request to a login page
// or responds with an explicit login form instead of movie/search content.
var ErrLoginRequired = errors.New("javdb: login required")

type javDBMirror interface {
	SearchMovie(keyword string) ([]*model.MovieSearchResult, error)
	GetMovieInfoByID(id string) (*model.MovieInfo, error)
}

type javDBActorMirror interface {
	SearchActor(keyword string) ([]*model.ActorSearchResult, error)
	GetActorInfoByID(id string) (*model.ActorInfo, error)
}

func isJavDBOriginURL(raw string) bool {
	parsed, err := url.Parse(strings.ReplaceAll(strings.TrimSpace(raw), "%s", "fixture"))
	if err != nil || parsed.Host == "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return javDBMirrorHostPattern.MatchString(host) || strings.HasSuffix(host, ".javdb.com")
}

func normalizeMirrorBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", fmt.Errorf("invalid JavDB mirror base URL")
	}
	return strings.TrimRight(trimmed, "/"), nil
}

func parseMirrorBool(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on", "y":
		return true, nil
	case "0", "false", "no", "off", "n":
		return false, nil
	default:
		return strconv.ParseBool(strings.TrimSpace(value))
	}
}

func parseMirrorMode(value string) (string, error) {
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), "_", "-")) {
	case mirrorModeOnly, "only":
		return mirrorModeOnly, nil
	case mirrorModeFallback, "fallback":
		return mirrorModeFallback, nil
	default:
		return "", fmt.Errorf("invalid JavDB mirror mode")
	}
}

func parseWesternSearchInterval(value string) (time.Duration, time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, fmt.Errorf("empty interval")
	}

	parts := strings.SplitN(value, "-", 2)
	if len(parts) == 1 {
		interval, err := time.ParseDuration(strings.TrimSpace(parts[0]))
		if err != nil || interval < 0 {
			return 0, 0, fmt.Errorf("invalid interval")
		}
		return interval, interval, nil
	}

	minInterval, err := time.ParseDuration(strings.TrimSpace(parts[0]))
	if err != nil || minInterval < 0 {
		return 0, 0, fmt.Errorf("invalid minimum interval")
	}
	maxInterval, err := time.ParseDuration(strings.TrimSpace(parts[1]))
	if err != nil || maxInterval < minInterval {
		return 0, 0, fmt.Errorf("invalid maximum interval")
	}
	return minInterval, maxInterval, nil
}

var (
	scorePattern = regexp.MustCompile(`\d+(?:\.\d+)?`)

	// JavDB's Chinese locale currently returns Traditional Chinese genres even
	// when zh-CN is requested. Convert only genres to Simplified Chinese here;
	// titles, actor names and other Japanese metadata must remain untouched.
	genreConverter = func() *opencc.OpenCC {
		converter, err := opencc.New("tw2sp")
		if err != nil {
			panic(fmt.Sprintf("initialize JavDB genre converter: %v", err))
		}
		return converter
	}()
)

func simplifyGenre(genre string) string {
	simplified, err := genreConverter.Convert(genre)
	if err != nil {
		return genre
	}
	// OpenCC simplifies 企畫 to 企画; use the Mainland Chinese catalogue term.
	return strings.ReplaceAll(simplified, "企画", "企划")
}

type JavDB struct {
	*fetch.Fetcher
	*scraper.Scraper

	originBaseURL string
	movieURL      string
	searchURL     string

	westernLimiterMu     sync.Mutex
	westernSearchLimiter *WesternSearchLimiter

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

	mirrorMu         sync.Mutex
	mirrorEnabled    bool
	mirrorBaseURL    string
	mirrorProxy      string
	mirrorTimeout    time.Duration
	mirrorMode       string
	mirrorUsername   string
	mirrorPassword   string
	mirrorConfigured bool
	mirror           javDBMirror

	imageFallbackMu    sync.Mutex
	imageFallbackCache map[string]javDBImageFallbackCacheEntry
	imageFallbackCalls map[string]*javDBImageFallbackCall

	browserTransport *chrometransport.Transport
}

func New() *JavDB {
	fetchCfg := &fetch.Config{
		UserAgent:     defaultJavDBUserAgent,
		Referer:       baseURL,
		Headers:       javDBImageHeaders(baseURL),
		EnableCookies: true,
	}
	scraperOpts := []scraper.Option{
		scraper.WithUserAgent(defaultJavDBUserAgent),
		scraper.WithHeaders(javDBDocumentHeaders(baseURL)),
		scraper.WithCookies(baseURL, []*http.Cookie{
			{Name: "locale", Value: "zh-CN"},
		}),
	}
	browserTransport, _ := chrometransport.New()
	if browserTransport != nil {
		fetchCfg.Transport = browserTransport
		scraperOpts = append(scraperOpts, scraper.WithTransport(browserTransport))
	}
	return &JavDB{
		Fetcher: fetch.Default(fetchCfg),
		Scraper: scraper.NewDefaultScraper(
			Name, baseURL, Priority,
			language.Japanese,
			scraperOpts...),
		westernSearchLimiter: NewRandomWesternSearchLimiter(
			DefaultWesternSearchMinInterval,
			DefaultWesternSearchMaxInterval,
		),
		originBaseURL:      baseURL,
		movieURL:           movieURL,
		searchURL:          searchURL,
		mirrorEnabled:      defaultMirrorEnabled,
		mirrorBaseURL:      defaultMirrorBaseURL,
		mirrorTimeout:      defaultMirrorTimeout,
		mirrorMode:         defaultMirrorMode,
		imageFallbackCache: make(map[string]javDBImageFallbackCacheEntry),
		imageFallbackCalls: make(map[string]*javDBImageFallbackCall),
		browserTransport:   browserTransport,
	}
}

// SetMirrorEnabled configures whether the public mirror is queried before
// falling back to the JavDB origin scraper.
func (jdb *JavDB) SetMirrorEnabled(enabled bool) {
	jdb.mirrorMu.Lock()
	jdb.mirrorEnabled = enabled
	jdb.mirrorConfigured = true
	if !enabled {
		jdb.mirror = nil
	}
	jdb.mirrorMu.Unlock()
}

func (jdb *JavDB) setMirrorClient(m javDBMirror) {
	jdb.mirrorMu.Lock()
	jdb.mirror = m
	jdb.mirrorEnabled = m != nil
	jdb.mirrorConfigured = true
	jdb.mirrorMu.Unlock()
}

func (jdb *JavDB) shouldUseMirror(targetOriginURL string) bool {
	jdb.mirrorMu.Lock()
	enabled := jdb.mirrorEnabled
	configured := jdb.mirrorConfigured || jdb.mirror != nil
	jdb.mirrorMu.Unlock()
	if !enabled {
		return false
	}
	if configured {
		return true
	}
	return isJavDBOriginURL(targetOriginURL)
}

func (jdb *JavDB) isMirrorOnly(targetOriginURL string) bool {
	jdb.mirrorMu.Lock()
	enabled := jdb.mirrorEnabled
	configured := jdb.mirrorConfigured || jdb.mirror != nil
	mode := jdb.mirrorMode
	jdb.mirrorMu.Unlock()
	return enabled && mode == mirrorModeOnly && (configured || isJavDBOriginURL(targetOriginURL))
}

func (jdb *JavDB) getMirrorClient() (javDBMirror, error) {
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

func (jdb *JavDB) getWesternLimiter() *WesternSearchLimiter {
	jdb.westernLimiterMu.Lock()
	defer jdb.westernLimiterMu.Unlock()
	if jdb.westernSearchLimiter == nil {
		jdb.westernSearchLimiter = NewRandomWesternSearchLimiter(
			DefaultWesternSearchMinInterval,
			DefaultWesternSearchMaxInterval,
		)
	}
	return jdb.westernSearchLimiter
}

// SetWesternSearchLimiter replaces the Western scene search limiter.
func (jdb *JavDB) SetWesternSearchLimiter(limiter *WesternSearchLimiter) {
	jdb.westernLimiterMu.Lock()
	defer jdb.westernLimiterMu.Unlock()
	jdb.westernSearchLimiter = limiter
}

// SetWesternSearchInterval configures the interval between Western scene searches.
func (jdb *JavDB) SetWesternSearchInterval(interval time.Duration) {
	jdb.getWesternLimiter().SetInterval(interval)
}

// SetProxy applies the provider proxy to JavDB page/image requests and
// remembers it for the CookieCloud client. CookieCloud must use the same
// egress as JavDB so browser session cookies remain valid. When the Chrome
// TLS transport is installed, proxy updates go there instead of colly.SetProxy,
// which would replace the impersonating RoundTripper.
func (jdb *JavDB) SetProxy(proxyURL string) error {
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

// SetRequestTimeout keeps CookieCloud refreshes from outliving the provider's
// request timeout.
func (jdb *JavDB) SetRequestTimeout(timeout time.Duration) {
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
func (jdb *JavDB) SetSessionCoordinator(c *SessionCoordinator) {
	jdb.sessionCoordinatorMu.Lock()
	jdb.sessionCoordinator = c
	jdb.sessionCoordinatorMu.Unlock()
	if c != nil {
		if err := c.Register(jdb); err != nil {
			log.Printf("JavDB session coordinator register warning: %v", err)
		}
	}
}

func (jdb *JavDB) getSessionCoordinator() *SessionCoordinator {
	jdb.sessionCoordinatorMu.RLock()
	defer jdb.sessionCoordinatorMu.RUnlock()
	return jdb.sessionCoordinator
}

// CookieCloudBinding 实现 SessionTarget，返回当前标准化的 CookieCloud 与原站绑定信息。
func (jdb *JavDB) CookieCloudBinding() (CookieCloudBinding, bool) {
	jdb.cookieCloudMu.Lock()
	defer jdb.cookieCloudMu.Unlock()
	if jdb.cookieCloud == nil {
		return CookieCloudBinding{}, false
	}
	origin := jdb.originBaseURL
	if origin == "" {
		origin = baseURL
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
func (jdb *JavDB) ApplySessionSnapshot(snapshot SessionSnapshot) error {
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
func (jdb *JavDB) SessionGeneration() uint64 {
	return jdb.managedCookies.Generation()
}

// SetCookies applies a synchronized session to both page scraping and resource
// fetching. The explicit method also resolves the two embedded helper methods
// with the same name for callers that need to add cookies manually.
func (jdb *JavDB) SetCookies(rawURL string, cookies []*http.Cookie) error {
	if err := jdb.Scraper.SetCookies(rawURL, cookies); err != nil {
		return err
	}
	return jdb.Fetcher.SetCookies(rawURL, cookies)
}

// SetConfig enables optional CookieCloud browser-session synchronization.
// Environment variables are exposed through the standard provider config:
//
//	MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_HOST
//	MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_UUID
//	MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_PASSWORD
//	MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_REFRESH_INTERVAL (optional)
//	MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_USER_AGENT (optional; TLS fingerprint stays Chrome 150)
//	MT_MOVIE_PROVIDER_JAVDB__BASE_URL (optional, defaults to https://javdb.com/)
//	MT_MOVIE_PROVIDER_JAVDB__MIRROR_ENABLED (optional, defaults to false)
//	MT_MOVIE_PROVIDER_JAVDB__MIRROR_BASE_URL (optional, defaults to https://jdforrepam.com/api)
//	MT_MOVIE_PROVIDER_JAVDB__MIRROR_TIMEOUT (optional, defaults to 8s)
//	MT_MOVIE_PROVIDER_JAVDB__MIRROR_MODE (optional, defaults to mirror-only; mirror-fallback enables origin scraping)
//	MT_MOVIE_PROVIDER_JAVDB__MIRROR_USERNAME (optional; requires MIRROR_PASSWORD)
//	MT_MOVIE_PROVIDER_JAVDB__MIRROR_PASSWORD (optional; requires MIRROR_USERNAME)
//	MT_MOVIE_PROVIDER_JAVDB__WESTERN_SEARCH_INTERVAL (optional, a duration or
//		a range such as 10s-20s; default 10s-20s)
//
// The cookie refresh is lazy and cached for ten minutes by default, so service
// startup does not depend on CookieCloud availability.
func (jdb *JavDB) SetConfig(config provider.Config) error {
	if config == nil {
		return nil
	}
	var mirrorEnabled *bool
	if value, ok := configValue(config, "mirror_enabled", "javdb_mirror_enabled"); ok && value != "" {
		enabled, err := parseMirrorBool(value)
		if err != nil {
			return fmt.Errorf("invalid JavDB mirror enabled setting")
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
			return err
		}
		mirrorModeConfigured = true
	}
	var mirrorTimeout time.Duration
	if value, ok := configValue(config, "mirror_timeout", "javdb_mirror_timeout"); ok && value != "" {
		var err error
		mirrorTimeout, err = time.ParseDuration(value)
		if err != nil || mirrorTimeout <= 0 {
			return fmt.Errorf("invalid JavDB mirror timeout")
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
	if value, ok := configValue(config, "javdb_western_search_interval", "western_search_interval"); ok && value != "" {
		minInterval, maxInterval, err := parseWesternSearchInterval(value)
		if err != nil {
			return fmt.Errorf("invalid JavDB Western search interval")
		}
		jdb.getWesternLimiter().SetIntervalRange(minInterval, maxInterval)
	}
	if value, ok := configValue(config, "base_url", "javdb_base_url"); ok && value != "" {
		base, err := normalizeJavDBBaseURL(value)
		if err != nil {
			return err
		}
		jdb.cookieCloudMu.Lock()
		jdb.originBaseURL = base
		jdb.cookieCloudMu.Unlock()
		jdb.movieURL = base + "v/%s"
		jdb.searchURL = base + "search?f=all&q=%s"
		jdb.Scraper.SetHeaders(javDBDocumentHeaders(base))
		jdb.Scraper.SetReferer(base)
		jdb.Fetcher.SetHeaders(javDBImageHeaders(base))
		jdb.Fetcher.SetReferer(base)
	}
	host, hostSet := configValue(config, "cookiecloud_host", "cookie_cloud_host")
	uuid, uuidSet := configValue(config, "cookiecloud_uuid", "cookie_cloud_uuid")
	password, passwordSet := configValue(config, "cookiecloud_password", "cookie_cloud_password")
	if !hostSet && !uuidSet && !passwordSet {
		return nil
	}
	if host == "" || uuid == "" || password == "" {
		return fmt.Errorf("JavDB CookieCloud requires host, uuid and password")
	}
	parsedHost, err := url.Parse(host)
	if err != nil || parsedHost.Host == "" ||
		(parsedHost.Scheme != "http" && parsedHost.Scheme != "https") {
		return fmt.Errorf("invalid JavDB CookieCloud host")
	}
	refreshInterval := defaultCookieCloudRefreshInterval
	if value, ok := configValue(config, "cookiecloud_refresh_interval", "cookie_cloud_refresh_interval"); ok && value != "" {
		refreshInterval, err = time.ParseDuration(value)
		if err != nil || refreshInterval < time.Second {
			return fmt.Errorf("invalid JavDB CookieCloud refresh interval")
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
			log.Printf("JavDB session coordinator re-register warning: %v", err)
		}
	}
	return nil
}

func configValue(config provider.Config, keys ...string) (string, bool) {
	for _, key := range keys {
		if !config.Has(key) {
			continue
		}
		value, err := config.GetString(key)
		if err != nil {
			return "", true
		}
		return strings.TrimSpace(value), true
	}
	return "", false
}

func (jdb *JavDB) cookieCloudHTTPClientLocked() *http.Client {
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

func (jdb *JavDB) refreshCookieCloudLocked(ctx context.Context, now time.Time, force bool) (*cookieCloudRefreshResult, error) {
	jdb.cookieCloudLastAttempt = now
	jdb.cookieCloud.httpClient = jdb.cookieCloudHTTPClientLocked()
	origin := jdb.originBaseURL
	if origin == "" {
		origin = baseURL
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

func (jdb *JavDB) recordCookieCloudRefreshFailure(err error) error {
	jdb.cookieCloudLastFailure = time.Now()
	jdb.cookieCloudLastError = err
	return err
}

// ensureCookieCloudCookies refreshes the CookieCloud session lazily. A
// previously loaded session is retained when a later refresh temporarily
// fails, avoiding an unnecessary fallback to anonymous JavDB requests.
func (jdb *JavDB) ensureCookieCloudCookies() error {
	if coord := jdb.getSessionCoordinator(); coord != nil {
		_, err := coord.ensureCookieCloudCookies(context.Background())
		return err
	}
	_, err := jdb.ensureLocalCookieCloud(context.Background())
	return err
}

func (jdb *JavDB) ensureLocalCookieCloud(ctx context.Context) (*cookieCloudRefreshResult, error) {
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

func (jdb *JavDB) isCookieCloudConfigured() bool {
	jdb.cookieCloudMu.Lock()
	defer jdb.cookieCloudMu.Unlock()
	return jdb.cookieCloud != nil
}

func (jdb *JavDB) forceCookieCloudRefresh(attemptStart time.Time) error {
	if coord := jdb.getSessionCoordinator(); coord != nil {
		_, err := coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{
			attemptStart:   attemptStart,
			bypassCooldown: false,
		})
		return err
	}
	_, err := jdb.forceLocalCookieCloud(context.Background(), attemptStart)
	return err
}

func (jdb *JavDB) forceLocalCookieCloud(ctx context.Context, attemptStart time.Time) (*cookieCloudRefreshResult, error) {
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

func isJavDBLoginURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch path.Clean(strings.ToLower(parsed.Path)) {
	case "/login", "/signin", "/sign_in", "/users/login", "/users/sign_in", "/accounts/login":
		return true
	default:
		return false
	}
}

func htmlAttribute(node *html.Node, name string) string {
	if node == nil {
		return ""
	}
	for _, attr := range node.Attr {
		if strings.EqualFold(attr.Key, name) {
			return attr.Val
		}
	}
	return ""
}

func loginFormContainsCredentials(form *html.Node) bool {
	action := strings.ToLower(htmlAttribute(form, "action"))
	formID := strings.ToLower(htmlAttribute(form, "id"))
	formClass := strings.ToLower(htmlAttribute(form, "class"))
	loginMarker := strings.Contains(action, "login") || strings.Contains(formID, "login") || strings.Contains(formClass, "login")
	hasPassword, hasIdentity := false, false
	var visit func(*html.Node)
	visit = func(node *html.Node) {
		if node.Type == html.ElementNode && strings.EqualFold(node.Data, "input") {
			inputType := strings.ToLower(htmlAttribute(node, "type"))
			name := strings.ToLower(htmlAttribute(node, "name"))
			autocomplete := strings.ToLower(htmlAttribute(node, "autocomplete"))
			if inputType == "password" {
				hasPassword = true
			}
			if inputType == "email" || strings.Contains(autocomplete, "username") ||
				name == "username" || name == "user" || name == "account" ||
				name == "email" || name == "login" {
				hasIdentity = true
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(form)
	return hasPassword && (hasIdentity || loginMarker)
}

func containsJavDBLoginForm(node *html.Node) bool {
	if node == nil {
		return false
	}
	if node.Type == html.ElementNode && strings.EqualFold(node.Data, "form") && loginFormContainsCredentials(node) {
		return true
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if containsJavDBLoginForm(child) {
			return true
		}
	}
	return false
}

func isJavDBLoginResponse(response *colly.Response) bool {
	return inspectJavDBResponse(response, hasJavDBMovieContent).Kind == javDBFailureLoginRequired
}

func hasJavDBMovieContent(document *html.Node) bool {
	if document == nil {
		return false
	}
	if len(htmlquery.Find(document, `//div[contains(@class,"video-detail")]//h2[contains(@class,"title")]//strong[1]`)) > 0 &&
		len(htmlquery.Find(document, `//div[contains(@class,"column-video-cover")]//img[1]`)) > 0 {
		return true
	}
	return len(htmlquery.Find(document, `//div[contains(@class,"movie-list")]//div[contains(@class,"item")]/a[contains(@class,"box")]`)) > 0
}

// JavDB uses a case-sensitive opaque ID in /v/<id> URLs.
func (jdb *JavDB) NormalizeMovieID(id string) string {
	return strings.TrimSpace(id)
}

func (jdb *JavDB) ParseMovieIDFromURL(rawURL string) (string, error) {
	homepage, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(homepage.Path, "/v/") {
		return "", provider.ErrInvalidURL
	}
	return jdb.NormalizeMovieID(path.Base(homepage.Path)), nil
}

func (jdb *JavDB) GetMovieInfoByID(id string) (*model.MovieInfo, error) {
	endpoint := jdb.movieURL
	if endpoint == "" {
		endpoint = movieURL
	}
	return jdb.GetMovieInfoByURL(fmt.Sprintf(endpoint, id))
}

func (jdb *JavDB) getMovieInfoByURL(rawURL string) (*model.MovieInfo, int, error) {
	info, out := jdb.getMovieInfoByURLWithFinalURLContext(context.Background(), rawURL, nil)
	return info, out.StatusCode, out.Err
}

func (jdb *JavDB) getMovieInfoByURLWithFinalURLContext(ctx context.Context, rawURL string, finalURL *string) (*model.MovieInfo, javDBAttemptOutcome) {
	if finalURL != nil {
		*finalURL = ""
	}
	id, err := jdb.ParseMovieIDFromURL(rawURL)
	if err != nil {
		return nil, javDBAttemptOutcome{Err: err}
	}

	info := &model.MovieInfo{
		ID:            id,
		Provider:      jdb.Name(),
		Homepage:      rawURL,
		Actors:        []string{},
		PreviewImages: []string{},
		Genres:        []string{},
	}

	c := jdb.ClonedCollector()
	// 严禁在克隆 Collector 上调用 SetRequestTimeout（colly v2.3.0 共享 backend，会导致并发竞争）。
	// 统一通过请求级 Collector.Context 控制超时与取消。
	if ctx != nil {
		c.Context = ctx
	}

	var inspection javDBResponseInspection
	c.OnResponse(func(r *colly.Response) {
		if finalURL != nil && r != nil && r.Request != nil && r.Request.URL != nil {
			*finalURL = r.Request.URL.String()
		}
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBMovieContent))
	})
	c.OnError(func(r *colly.Response, err error) {
		if finalURL != nil && r != nil && r.Request != nil && r.Request.URL != nil {
			*finalURL = r.Request.URL.String()
		}
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBMovieContent))
	})

	c.OnXML(`//div[contains(@class,"video-detail")]//h2[contains(@class,"title")]`, func(e *colly.XMLElement) {
		info.Number = strings.TrimSpace(e.ChildText(`.//strong[1]`))
		info.Title = strings.TrimSpace(e.ChildText(`.//strong[contains(@class,"current-title")]`))
	})

	c.OnXML(`//div[contains(@class,"column-video-cover")]`, func(e *colly.XMLElement) {
		if cover := extractImageSrc(e, `.//img[1]`); cover != "" {
			info.CoverURL = cover
			info.ThumbURL = cover
		}
	})

	c.OnXML(`//nav[contains(@class,"movie-panel-info")]/div[contains(@class,"panel-block")]`, func(e *colly.XMLElement) {
		label := strings.TrimSpace(e.ChildText(`.//strong[1]`))
		value := strings.TrimSpace(e.ChildText(`.//span[contains(@class,"value")]`))
		switch strings.TrimSuffix(label, ":") {
		case "番號", "番号", "ID":
			if value != "" {
				info.Number = strings.ReplaceAll(value, " ", "")
			}
		case "日期", "発売日", "Date":
			info.ReleaseDate = parser.ParseDate(value)
		case "時長", "时长", "収録時間", "Duration":
			info.Runtime = parser.ParseRuntime(value)
		case "導演", "导演", "監督", "Director":
			info.Director = strings.TrimSpace(e.ChildText(`.//span[contains(@class,"value")]//a[1]`))
		case "片商", "メーカー", "Maker":
			info.Maker = strings.TrimSpace(e.ChildText(`.//span[contains(@class,"value")]//a[1]`))
		case "發行", "发行", "発行", "Publisher":
			info.Label = strings.TrimSpace(e.ChildText(`.//span[contains(@class,"value")]//a[1]`))
		case "系列", "シリーズ", "Series":
			info.Series = strings.TrimSpace(e.ChildText(`.//span[contains(@class,"value")]//a[1]`))
		case "評分", "评分", "評価", "Rating":
			if score := scorePattern.FindString(value); score != "" {
				info.Score = parser.ParseScore(score)
			}
		case "類別", "类别", "カテゴリ", "Tags":
			for _, genre := range e.ChildTexts(`.//span[contains(@class,"value")]//a`) {
				if genre = strings.TrimSpace(genre); genre != "" {
					info.Genres = append(info.Genres, simplifyGenre(genre))
				}
			}
		case "演員", "演员", "出演者", "Actors":
			for _, aNode := range htmlquery.Find(e.DOM.(*html.Node), `.//span[contains(@class,"value")]//a`) {
				// JavDB movie actor lists are female-only by policy. Do not
				// guess from an unmarked name: keep only explicit female markers.
				if !isFemaleActorNode(aNode) {
					continue
				}
				if actor := extractActorName(aNode); actor != "" {
					info.Actors = append(info.Actors, actor)
					href := htmlquery.SelectAttr(aNode, "href")
					if id := castActorID(href); id != "" {
						info.ActorRefs = append(info.ActorRefs, model.ActorRef{Provider: ActorProviderName, ID: id, Name: actor})
					}
				}
			}
		}
	})

	c.OnXML(`//div[contains(@class,"preview-images")]//a[@data-fancybox]`, func(e *colly.XMLElement) {
		if imageURL := e.Request.AbsoluteURL(e.Attr("href")); imageURL != "" {
			info.PreviewImages = append(info.PreviewImages, imageURL)
		}
	})

	err = c.Visit(info.Homepage)
	outcome := classifyJavDBAttemptError(inspection, err)
	if outcome.Kind != javDBFailureNone || outcome.Err != nil {
		return nil, outcome
	}
	return info, outcome
}

func (jdb *JavDB) GetMovieInfoByURL(rawURL string) (*model.MovieInfo, error) {
	return jdb.GetMovieInfoByURLContext(context.Background(), rawURL)
}

// GetMovieInfoByURLContext 带上下文与总预算上限获取影片详情，并接入共享会话恢复。
func (jdb *JavDB) GetMovieInfoByURLContext(ctx context.Context, rawURL string) (*model.MovieInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id, err := jdb.ParseMovieIDFromURL(rawURL)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if jdb.shouldUseMirror(rawURL) {
		mirror, mirrorErr := jdb.getMirrorClient()
		if mirrorErr == nil && mirror != nil {
			info, lookupErr := mirror.GetMovieInfoByID(id)
			if lookupErr == nil && info != nil && info.ID == id && info.IsValid() {
				log.Printf("JavDB mirror detail lookup hit")
				return info, nil
			}
			if lookupErr == nil {
				if info != nil && info.ID != id {
					lookupErr = ErrMirrorMismatch
				} else {
					lookupErr = ErrMirrorInvalidResponse
				}
			}
			mirrorErr = lookupErr
		}
		if jdb.isMirrorOnly(rawURL) {
			if mirrorErr != nil {
				return nil, fmt.Errorf("JavDB mirror detail lookup failed: %w", mirrorErr)
			}
			return nil, ErrMirrorNoResult
		}
		log.Printf("JavDB mirror detail lookup missed; using origin")
	}
	return jdb.getMovieInfoByURLWithRecoveryAndFinalURLContext(ctx, rawURL, nil)
}

func (jdb *JavDB) getMovieInfoByURLWithRecovery(rawURL string) (*model.MovieInfo, error) {
	return jdb.getMovieInfoByURLWithRecoveryAndFinalURLContext(context.Background(), rawURL, nil)
}

func (jdb *JavDB) getMovieInfoByURLWithRecoveryAndFinalURL(rawURL string, finalURL *string) (*model.MovieInfo, error) {
	return jdb.getMovieInfoByURLWithRecoveryAndFinalURLContext(context.Background(), rawURL, finalURL)
}

func (jdb *JavDB) getMovieInfoByURLWithRecoveryAndFinalURLContext(ctx context.Context, rawURL string, finalURL *string) (*model.MovieInfo, error) {
	if finalURL != nil {
		*finalURL = ""
	}
	return executeJavDBWithRecovery(ctx, jdb.getSessionCoordinator(), jdb, func(attemptCtx context.Context) (*model.MovieInfo, javDBAttemptOutcome) {
		return jdb.getMovieInfoByURLWithFinalURLContext(attemptCtx, rawURL, finalURL)
	})
}

func (jdb *JavDB) NormalizeMovieKeyword(keyword string) string {
	return strings.ToUpper(strings.TrimSpace(keyword))
}

func (jdb *JavDB) searchMovie(keyword string) ([]*model.MovieSearchResult, int, error) {
	results, out := jdb.searchMovieContext(context.Background(), keyword)
	return results, out.StatusCode, out.Err
}

func (jdb *JavDB) searchMovieContext(ctx context.Context, keyword string) ([]*model.MovieSearchResult, javDBAttemptOutcome) {
	var results []*model.MovieSearchResult
	c := jdb.ClonedCollector()
	if ctx != nil {
		c.Context = ctx
	}

	var inspection javDBResponseInspection
	c.OnResponse(func(r *colly.Response) {
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBMovieContent))
	})
	c.OnError(func(r *colly.Response, err error) {
		inspection = mergeJavDBInspection(inspection, inspectJavDBResponse(r, hasJavDBMovieContent))
	})

	c.OnXML(`//div[contains(@class,"movie-list")]//div[contains(@class,"item")]/a[contains(@class,"box")]`, func(e *colly.XMLElement) {
		homepage := e.Request.AbsoluteURL(e.Attr("href"))
		id, parseErr := jdb.ParseMovieIDFromURL(homepage)
		if parseErr != nil {
			return
		}
		cover := extractImageSrc(e, `.//div[contains(@class,"cover")]//img[1]`)
		results = append(results, &model.MovieSearchResult{
			ID:          id,
			Number:      strings.TrimSpace(e.ChildText(`.//div[contains(@class,"video-title")]/strong[1]`)),
			Title:       strings.TrimSpace(e.Attr("title")),
			Provider:    jdb.Name(),
			Homepage:    homepage,
			ThumbURL:    cover,
			CoverURL:    cover,
			ReleaseDate: parser.ParseDate(strings.TrimSpace(e.ChildText(`.//div[contains(@class,"meta")]`))),
		})
	})

	endpoint := jdb.searchURL
	if endpoint == "" {
		endpoint = searchURL
	}
	err := c.Visit(fmt.Sprintf(endpoint, url.QueryEscape(keyword)))
	outcome := classifyJavDBAttemptError(inspection, err)
	if outcome.Kind != javDBFailureNone || outcome.Err != nil {
		return nil, outcome
	}
	return results, outcome
}

func (jdb *JavDB) searchMovieOriginContext(ctx context.Context, keyword string) ([]*model.MovieSearchResult, error) {
	westernWaited := false
	isWestern := number.IsWestern(keyword)
	return executeJavDBWithRecovery(ctx, jdb.getSessionCoordinator(), jdb, func(attemptCtx context.Context) ([]*model.MovieSearchResult, javDBAttemptOutcome) {
		if isWestern && !westernWaited {
			westernWaited = true
			if err := jdb.getWesternLimiter().WaitContext(attemptCtx); err != nil {
				return nil, javDBAttemptOutcome{Err: err}
			}
		}
		return jdb.searchMovieContext(attemptCtx, keyword)
	})
}

func hasWesternEquivalentResult(keyword string, results []*model.MovieSearchResult) bool {
	for _, r := range results {
		if r != nil && number.WesternEquivalent(keyword, r.Number) {
			return true
		}
	}
	return false
}

func mergeWesternSearchResults(keyword string, primary, secondary []*model.MovieSearchResult) []*model.MovieSearchResult {
	exact := make([]*model.MovieSearchResult, 0, len(primary)+len(secondary))
	other := make([]*model.MovieSearchResult, 0, len(primary)+len(secondary))
	seen := make(map[string]struct{}, len(primary)+len(secondary))
	appendUnique := func(list []*model.MovieSearchResult) {
		for _, r := range list {
			if r == nil {
				continue
			}
			key := r.Provider + ":" + r.ID
			if r.ID == "" {
				key = r.Provider + ":" + r.Homepage + ":" + r.Number
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			if number.WesternEquivalent(keyword, r.Number) {
				exact = append(exact, r)
			} else {
				other = append(other, r)
			}
		}
	}
	appendUnique(primary)
	appendUnique(secondary)
	return append(exact, other...)
}

// SearchCastCandidatesContext discovers works by name without relaxing exact-number searches.
func (jdb *JavDB) SearchCastCandidatesContext(ctx context.Context, name string) ([]*model.MovieSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, provider.ErrInvalidKeyword
	}
	if jdb.shouldUseMirror(jdb.searchURL) {
		mirror, err := jdb.getMirrorClient()
		if err == nil {
			if finder, ok := mirror.(interface {
				SearchCastCandidates(string) ([]*model.MovieSearchResult, error)
			}); ok {
				hits, lookupErr := finder.SearchCastCandidates(name)
				if (lookupErr == nil && len(hits) > 0) || jdb.isMirrorOnly(jdb.searchURL) {
					return hits, lookupErr
				}
			}
		}
		if jdb.isMirrorOnly(jdb.searchURL) {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return jdb.searchMovieOriginContext(ctx, name)
}

func (jdb *JavDB) SearchMovie(keyword string) ([]*model.MovieSearchResult, error) {
	return jdb.SearchMovieContext(context.Background(), keyword)
}

// SearchMovieContext 带上下文与总预算上限搜索影片，使欧美限速排队与年份替代查询共享同一 request_deadline。
func (jdb *JavDB) SearchMovieContext(ctx context.Context, keyword string) ([]*model.MovieSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if jdb.shouldUseMirror(jdb.searchURL) {
		mirror, mirrorErr := jdb.getMirrorClient()
		if mirrorErr == nil && mirror != nil {
			results, lookupErr := mirror.SearchMovie(keyword)
			if lookupErr == nil {
				if len(results) > 0 {
					log.Printf("JavDB mirror search hit")
					return results, nil
				}
				if jdb.isMirrorOnly(jdb.searchURL) {
					log.Printf("JavDB mirror search hit")
					return results, nil
				}
				log.Printf("JavDB mirror search returned no results; using origin")
			} else {
				mirrorErr = lookupErr
			}
		}
		if jdb.isMirrorOnly(jdb.searchURL) {
			if mirrorErr != nil {
				return nil, fmt.Errorf("JavDB mirror search failed: %w", mirrorErr)
			}
			return nil, nil
		}
		if mirrorErr != nil {
			log.Printf("JavDB mirror search missed; using origin")
		}
	}

	reqCtx, _, cancel := withJavDBRecoveryBudget(ctx, jdb.getSessionCoordinator())
	defer cancel()

	results, err := jdb.searchMovieOriginContext(reqCtx, keyword)
	if err != nil {
		return nil, err
	}
	if number.IsWestern(keyword) {
		if !hasWesternEquivalentResult(keyword, results) {
			if alt, ok := number.WesternYearAlternate(keyword); ok {
				if reqCtx.Err() == nil {
					altResults, altErr := jdb.searchMovieOriginContext(reqCtx, alt)
					if altErr != nil {
						if len(results) == 0 {
							return nil, altErr
						}
						log.Printf("JavDB western alternate search (%s) failed: %v", alt, altErr)
					} else if len(altResults) > 0 {
						results = mergeWesternSearchResults(keyword, results, altResults)
					}
				} else if len(results) == 0 {
					return nil, reqCtx.Err()
				}
			}
		} else if len(results) > 1 {
			// 原站首次查询虽已包含等价匹配，但可能被异日/异年条目压在后面（例如 bK3RAA 排首位、J0qg62 在后），
			// 此处统一将欧美等价精确匹配置顶，保证单源 provider=JavDB 检索结果首位准确。
			results = mergeWesternSearchResults(keyword, results, nil)
		}
	}
	return results, nil
}

func extractImageSrc(e *colly.XMLElement, xpath string) string {
	for _, attr := range []string{"data-src", "data-original", "data-lazy-src", "data-url", "src"} {
		if src := strings.TrimSpace(e.ChildAttr(xpath, attr)); src != "" {
			return e.Request.AbsoluteURL(src)
		}
	}
	return ""
}

var castActorPath = regexp.MustCompile(`^/actors/([A-Za-z0-9]+)/?$`)

func castActorID(href string) string {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil || u.User != nil || (u.Host != "" && !isJavDBOriginURL(href)) || (u.Host == "" && u.Scheme != "") {
		return ""
	}
	if match := castActorPath.FindStringSubmatch(u.EscapedPath()); len(match) == 2 {
		return match[1]
	}
	return ""
}

func isMaleActorNode(n *html.Node) bool {
	if isMaleElement(n) {
		return true
	}
	for sib := n.NextSibling; sib != nil; sib = sib.NextSibling {
		if sib.Type == html.ElementNode {
			if sib.Data == "a" {
				break
			}
			if isMaleElement(sib) {
				return true
			}
			break
		}
	}
	if containsMaleElement(n) {
		return true
	}
	return false
}

func isFemaleActorNode(n *html.Node) bool {
	if isFemaleElement(n) {
		return true
	}
	for sib := n.NextSibling; sib != nil; sib = sib.NextSibling {
		if sib.Type == html.ElementNode {
			if sib.Data == "a" {
				break
			}
			if isFemaleElement(sib) {
				return true
			}
			break
		}
	}
	return containsFemaleElement(n)
}

func isMaleElement(n *html.Node) bool {
	var class string
	for _, attr := range n.Attr {
		if strings.EqualFold(attr.Key, "class") {
			class = attr.Val
			break
		}
	}
	classLower := strings.ToLower(class)
	if strings.Contains(classLower, "male") && !strings.Contains(classLower, "female") {
		return true
	}
	text := getNodeText(n)
	if strings.Contains(text, "♂") && !strings.Contains(text, "♀") {
		return true
	}
	return false
}

func isFemaleElement(n *html.Node) bool {
	var class string
	for _, attr := range n.Attr {
		if strings.EqualFold(attr.Key, "class") {
			class = attr.Val
			break
		}
	}
	classLower := strings.ToLower(class)
	if strings.Contains(classLower, "female") {
		return true
	}
	text := getNodeText(n)
	return strings.Contains(text, "♀")
}

func containsMaleElement(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			if isMaleElement(c) || containsMaleElement(c) {
				return true
			}
		}
	}
	return false
}

func containsFemaleElement(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			if isFemaleElement(c) || containsFemaleElement(c) {
				return true
			}
		}
	}
	return false
}

func extractActorName(n *html.Node) string {
	var sb strings.Builder
	var collectText func(*html.Node)
	collectText = func(node *html.Node) {
		if node.Type == html.TextNode {
			sb.WriteString(node.Data)
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && (isMaleElement(c) || isFemaleElement(c)) {
				continue
			}
			collectText(c)
		}
	}
	collectText(n)
	name := strings.TrimSpace(sb.String())
	name = strings.Trim(name, " \t\n\r,♀♂")
	return strings.TrimSpace(name)
}

func getNodeText(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			sb.WriteString(node.Data)
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return sb.String()
}

func init() {
	provider.Register(Name, New)
}
