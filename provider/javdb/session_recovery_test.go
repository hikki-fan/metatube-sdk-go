package javdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/internal/envconfig"
)

const javDBRecoveryMovieHTML = `
<!DOCTYPE html>
<html><body>
  <div class="video-detail"><h2 class="title">
    <strong>ABP-123</strong><strong class="current-title">Recovered Movie</strong>
  </h2></div>
  <div class="column-video-cover"><img class="video-cover" src="https://images.example/recovered.jpg"></div>
  <nav class="movie-panel-info"><div class="panel-block">
    <strong>番號:</strong><span class="value">ABP-123</span>
  </div></nav>
</body></html>`

const javDBRecoverySearchHTML = `
<!DOCTYPE html>
<html><body><div class="movie-list"><div class="item">
  <a class="box" href="/v/RecoveredID" title="Recovered Search Movie">
    <div class="cover"><img src="https://images.example/search.jpg"></div>
    <div class="video-title"><strong>ABP-123</strong></div>
    <div class="meta">2024-01-02</div>
  </a>
</div></div></body></html>`

const javDBExplicitLoginFormHTML = `<form action="/login" method="post">
  <input type="text" name="username">
  <input type="password" name="password">
</form>`

const javDBExplicitLoginPageHTML = `<!DOCTYPE html><html><body>` + javDBExplicitLoginFormHTML + `</body></html>`

func javDBRecoveryPageWithLoginModal(page string) string {
	return strings.Replace(page, "</body>", javDBExplicitLoginFormHTML+"</body>", 1)
}

func newJavDBRecoveryCookieCloud(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Bool) {
	t.Helper()

	var requests atomic.Int32
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if fail.Load() {
			http.Error(w, "CookieCloud unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: cookieCloudLegacyFixture})
	}))
	t.Cleanup(server.Close)
	return server, &requests, &fail
}

func newJavDBRecoveryClient(
	t *testing.T,
	mirrorURL string,
	cookieCloudServer *httptest.Server,
	cookieCloudRequests *atomic.Int32,
) *JavDB {
	t.Helper()

	config := envconfig.NewConfig()
	config.Set("mirror_enabled", "true")
	config.Set("mirror_base_url", mirrorURL+"/api")
	config.Set("mirror_timeout", "1s")
	config.Set("mirror_mode", mirrorModeFallback)
	config.Set("cookiecloud_host", cookieCloudServer.URL)
	config.Set("cookiecloud_uuid", "test-uuid")
	config.Set("cookiecloud_password", "test-password")
	jdb := New()
	require.NoError(t, jdb.SetConfig(config))
	jdb.cookieCloudHTTPClient = cookieCloudServer.Client()
	require.NoError(t, jdb.ensureCookieCloudCookies())
	cookieCloudRequests.Store(0)
	return jdb
}

func newJavDBUnavailableMirror(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "mirror unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func TestJavDBMovieLoginRedirectRefreshRetriesOnce(t *testing.T) {
	mirrorServer, mirrorRequests := newJavDBUnavailableMirror(t)
	cookieCloudServer, cookieCloudRequests, _ := newJavDBRecoveryCookieCloud(t)
	var movieRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/MixedID":
			if movieRequests.Add(1) == 1 {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoveryMovieHTML)))
		case "/login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(javDBExplicitLoginPageHTML))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(originServer.Close)

	jdb := newJavDBRecoveryClient(t, mirrorServer.URL, cookieCloudServer, cookieCloudRequests)
	info, err := jdb.GetMovieInfoByURL(fmt.Sprintf("%s/v/MixedID", originServer.URL))
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "ABP-123", info.Number)
	assert.Equal(t, int32(2), movieRequests.Load())
	assert.Equal(t, int32(1), cookieCloudRequests.Load())
	assert.Equal(t, int32(1), mirrorRequests.Load())
}

func TestJavDBSearchLoginFormRefreshRetriesOnce(t *testing.T) {
	mirrorServer, mirrorRequests := newJavDBUnavailableMirror(t)
	cookieCloudServer, cookieCloudRequests, _ := newJavDBRecoveryCookieCloud(t)
	var searchRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if searchRequests.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(javDBExplicitLoginFormHTML))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoverySearchHTML)))
	}))
	t.Cleanup(originServer.Close)

	jdb := newJavDBRecoveryClient(t, mirrorServer.URL, cookieCloudServer, cookieCloudRequests)
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"
	results, err := jdb.SearchMovie("ABP-123")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "RecoveredID", results[0].ID)
	assert.Equal(t, int32(2), searchRequests.Load())
	assert.Equal(t, int32(1), cookieCloudRequests.Load())
	assert.Equal(t, int32(1), mirrorRequests.Load())
}

func TestJavDBLoginRefreshFailureReturnsLoginError(t *testing.T) {
	mirrorServer, mirrorRequests := newJavDBUnavailableMirror(t)
	cookieCloudServer, cookieCloudRequests, failCookieCloud := newJavDBRecoveryCookieCloud(t)
	var movieRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v/MixedID" {
			movieRequests.Add(1)
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(javDBExplicitLoginPageHTML))
	}))
	t.Cleanup(originServer.Close)

	jdb := newJavDBRecoveryClient(t, mirrorServer.URL, cookieCloudServer, cookieCloudRequests)
	failCookieCloud.Store(true)
	info, err := jdb.GetMovieInfoByURL(fmt.Sprintf("%s/v/MixedID", originServer.URL))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLoginRequired)
	assert.Nil(t, info)
	assert.Equal(t, int32(1), movieRequests.Load(), "failed session refresh must not retry the source")
	assert.Equal(t, int32(1), cookieCloudRequests.Load())
	assert.Equal(t, int32(1), mirrorRequests.Load())
}

func TestJavDBMirrorFallbackPreservesForbiddenRecovery(t *testing.T) {
	mirrorServer, mirrorRequests := newJavDBUnavailableMirror(t)
	cookieCloudServer, cookieCloudRequests, _ := newJavDBRecoveryCookieCloud(t)
	var movieRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if movieRequests.Add(1) == 1 {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(javDBRecoveryMovieHTML))
	}))
	t.Cleanup(originServer.Close)

	jdb := newJavDBRecoveryClient(t, mirrorServer.URL, cookieCloudServer, cookieCloudRequests)
	info, err := jdb.GetMovieInfoByURL(fmt.Sprintf("%s/v/MixedID", originServer.URL))
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "ABP-123", info.Number)
	assert.Equal(t, int32(2), movieRequests.Load())
	assert.Equal(t, int32(1), cookieCloudRequests.Load())
	assert.Equal(t, int32(1), mirrorRequests.Load())
}

func TestJavDBLoginModalDoesNotHideValidMovieContent(t *testing.T) {
	var movieRequests atomic.Int32
	var searchRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/v/MixedID":
			movieRequests.Add(1)
			_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoveryMovieHTML)))
		case "/search":
			searchRequests.Add(1)
			_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoverySearchHTML)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(originServer.Close)

	jdb := New()
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"
	info, err := jdb.GetMovieInfoByURL(fmt.Sprintf("%s/v/MixedID", originServer.URL))
	require.NoError(t, err)
	assert.Equal(t, "ABP-123", info.Number)
	results, err := jdb.SearchMovie("ABP-123")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "RecoveredID", results[0].ID)
	assert.Equal(t, int32(1), movieRequests.Load())
	assert.Equal(t, int32(1), searchRequests.Load())
}

func TestJavDBLoginRedirectWithoutFormIsDetected(t *testing.T) {
	var movieRequests atomic.Int32
	var loginRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/MixedID":
			movieRequests.Add(1)
			http.Redirect(w, r, "/login", http.StatusFound)
		case "/login":
			loginRequests.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><html><body>Sign in to continue</body></html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(originServer.Close)

	info, err := New().GetMovieInfoByURL(fmt.Sprintf("%s/v/MixedID", originServer.URL))
	require.ErrorIs(t, err, ErrLoginRequired)
	assert.Nil(t, info)
	assert.Equal(t, int32(1), movieRequests.Load())
	assert.Equal(t, int32(1), loginRequests.Load())
}

func TestJavDBConcurrentFailedCookieCloudRefreshIsDeduplicated(t *testing.T) {
	mirrorServer, _ := newJavDBUnavailableMirror(t)
	cookieCloudServer, cookieCloudRequests, failCookieCloud := newJavDBRecoveryCookieCloud(t)
	jdb := newJavDBRecoveryClient(t, mirrorServer.URL, cookieCloudServer, cookieCloudRequests)
	failCookieCloud.Store(true)

	const workers = 12
	start := make(chan struct{})
	ready := make(chan struct{}, workers)
	errs := make(chan error, workers)
	attemptStart := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			errs <- jdb.forceCookieCloudRefresh(attemptStart)
		}()
	}
	for i := 0; i < workers; i++ {
		<-ready
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		assert.Error(t, err)
	}
	assert.Equal(t, int32(1), cookieCloudRequests.Load(), "concurrent callers should share the failed refresh result")
}

func TestJavDBEndToEndRemoteRecoveryMovieSearchAndImageFallback(t *testing.T) {
	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "expired_sess", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "fresh_sess", ExpirationDate: 1999999999},
	})

	var ccPhase atomic.Int32
	var ccCalls atomic.Int32
	ccPhase.Store(1)
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ccCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		enc := enc1
		if ccPhase.Load() >= 2 {
			enc = enc2
		}
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
	}))
	t.Cleanup(ccServer.Close)

	var coordRef *SessionCoordinator
	var autoFilmCalls atomic.Int32
	var lastRefreshReq autoFilmRefreshRequest
	var reqMu sync.Mutex

	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		autoFilmCalls.Add(1)
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		reqMu.Lock()
		lastRefreshReq = req
		reqMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(autoFilmAckResponse{RequestID: req.RequestID, Status: "accepted"})

		// 异步模拟 AutoFilm 完成登录导出并回调 MetaTube。
		go func(rid, reason string) {
			time.Sleep(15 * time.Millisecond)
			ccPhase.Store(2)
			_, _ = coordRef.Notify(SessionEvent{
				RequestID:         rid,
				Status:            "refreshed",
				Reason:            reason,
				CookieFingerprint: fp2,
				SessionEpoch:      1001,
			})
		}(req.RequestID, req.Reason)
	}))
	t.Cleanup(autoFilmServer.Close)

	var originCalls atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := originCalls.Add(1)
		if n <= 2 {
			// 第 1 次（首次原站）和第 2 次（CookieCloud 强刷后重试）均返回登录页。
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(javDBExplicitLoginPageHTML))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if strings.HasPrefix(r.URL.Path, "/search") {
			_, _ = w.Write([]byte(javDBRecoverySearchHTML))
			return
		}
		_, _ = w.Write([]byte(javDBRecoveryMovieHTML))
	}))
	t.Cleanup(originServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()
	coordRef = coord

	jdb := New()
	cfg := envconfig.NewConfig()
	cfg.Set("cookiecloud_host", ccServer.URL)
	cfg.Set("cookiecloud_uuid", testCCUUID)
	cfg.Set("cookiecloud_password", testCCPass)
	require.NoError(t, jdb.SetConfig(cfg))
	jdb.cookieCloudHTTPClient = ccServer.Client()
	jdb.SetSessionCoordinator(coord)

	// 1) GetMovieInfoByURLContext 完整 3 次原站尝试 + 1 次 AutoFilm 恢复成功。
	info, err := jdb.GetMovieInfoByURLContext(context.Background(), originServer.URL+"/v/MixedID")
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "ABP-123", info.Number)
	assert.Equal(t, int32(3), originCalls.Load(), "must make at most 3 origin attempts")
	assert.Equal(t, int32(1), autoFilmCalls.Load(), "must trigger AutoFilm once")
	reqMu.Lock()
	assert.Equal(t, fp1, lastRefreshReq.CookieFingerprint)
	assert.Equal(t, "login_required", lastRefreshReq.Reason)
	reqMu.Unlock()

	// 2) 恢复后的新会话直接服务后续搜索与图片回退（且图片回退保持最终 URL/ID 一致性校验）。
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"
	results, err := jdb.SearchMovieContext(context.Background(), "ABP-123")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "RecoveredID", results[0].ID)

	jdb.movieURL = originServer.URL + "/v/%s"
	imgs, err := jdb.GetMovieImageFallbackURLsByID("MixedID")
	require.NoError(t, err)
	assert.Equal(t, []string{"https://images.example/recovered.jpg"}, imgs)
}

func TestJavDBCookiesExpiredTriggersSingleRecovery(t *testing.T) {
	encExpired, fpExpired := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "old_exp", ExpirationDate: 1},
	})
	encFresh, fpFresh := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "fresh_ok", ExpirationDate: 1999999999},
	})

	var ccPhase atomic.Int32
	ccPhase.Store(1)
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := encExpired
		if ccPhase.Load() >= 2 {
			enc = encFresh
		}
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
	}))
	t.Cleanup(ccServer.Close)

	var coordRef *SessionCoordinator
	var gotReason, gotFP string
	var mu sync.Mutex
	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		gotReason = req.Reason
		gotFP = req.CookieFingerprint
		mu.Unlock()

		ccPhase.Store(2)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(SessionEvent{
			RequestID:         req.RequestID,
			Status:            "refreshed",
			Reason:            req.Reason,
			CookieFingerprint: fpFresh,
			SessionEpoch:      2002,
		})
	}))
	t.Cleanup(autoFilmServer.Close)

	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(javDBRecoveryMovieHTML))
	}))
	t.Cleanup(originServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()
	coordRef = coord
	_ = coordRef

	jdb := New()
	cfg := envconfig.NewConfig()
	cfg.Set("cookiecloud_host", ccServer.URL)
	cfg.Set("cookiecloud_uuid", testCCUUID)
	cfg.Set("cookiecloud_password", testCCPass)
	require.NoError(t, jdb.SetConfig(cfg))
	jdb.cookieCloudHTTPClient = ccServer.Client()
	jdb.SetSessionCoordinator(coord)

	info, err := jdb.GetMovieInfoByURLContext(context.Background(), originServer.URL+"/v/MixedID")
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "ABP-123", info.Number)
	mu.Lock()
	assert.Equal(t, "cookies_expired", gotReason)
	assert.Equal(t, fpExpired, gotFP)
	mu.Unlock()
}

func TestJavDBInteractiveChallengeAnd429AndFake403NeverTriggerRemoteLogin(t *testing.T) {
	enc, _ := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "v1", ExpirationDate: 1999999999},
	})
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
	}))
	t.Cleanup(ccServer.Close)

	var autoFilmCalls atomic.Int32
	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		autoFilmCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(autoFilmServer.Close)

	cases := []struct {
		name    string
		handler http.HandlerFunc
		wantErr error
	}{
		{
			name: "403_cloudflare_turnstile_challenge",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<html><body><div class="cf-turnstile"></div>Just a moment...</body></html>`))
			},
			wantErr: ErrSessionInteractiveChallenge,
		},
		{
			name: "200_hcaptcha_challenge",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><body><div class="h-captcha"></div></body></html>`))
			},
			wantErr: ErrSessionInteractiveChallenge,
		},
		{
			name: "200_age_gate",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><body><form action="/over18"><button>已滿18歲</button></form></body></html>`))
			},
			wantErr: ErrSessionInteractiveChallenge,
		},
		{
			name: "200_two_factor",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><body><input name="otp_attempt"> Two-Factor Authentication</body></html>`))
			},
			wantErr: ErrSessionInteractiveChallenge,
		},
		{
			name: "429_rate_limited",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "450")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("Too Many Requests"))
			},
			wantErr: ErrSessionRateLimited,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			originServer := httptest.NewServer(tc.handler)
			t.Cleanup(originServer.Close)

			coord, err := NewSessionCoordinator(SessionRecoveryConfig{
				AutoFilmBaseURL:      autoFilmServer.URL,
				AutoFilmRefreshToken: testRefreshToken,
				CallbackToken:        testCallbackToken,
				HTTPClient:           autoFilmServer.Client(),
			})
			require.NoError(t, err)
			defer coord.Close()

			jdb := New()
			cfg := envconfig.NewConfig()
			cfg.Set("cookiecloud_host", ccServer.URL)
			cfg.Set("cookiecloud_uuid", testCCUUID)
			cfg.Set("cookiecloud_password", testCCPass)
			require.NoError(t, jdb.SetConfig(cfg))
			jdb.cookieCloudHTTPClient = ccServer.Client()
			jdb.SetSessionCoordinator(coord)

			_, err = jdb.GetMovieInfoByURLContext(context.Background(), originServer.URL+"/v/MixedID")
			require.ErrorIs(t, err, tc.wantErr)
			assert.Zero(t, autoFilmCalls.Load(), "challenge/429 must never trigger AutoFilm remote login")
		})
	}

	// 严禁仅凭底层错误字符串含 "403" 或 "forbidden" 触发重登或 CookieCloud 强刷！
	t.Run("fake_403_string_error_never_triggers_recovery", func(t *testing.T) {
		var ccCalls atomic.Int32
		ccServerLocal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ccCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
		}))
		t.Cleanup(ccServerLocal.Close)

		coord, err := NewSessionCoordinator(SessionRecoveryConfig{
			AutoFilmBaseURL:      autoFilmServer.URL,
			AutoFilmRefreshToken: testRefreshToken,
			CallbackToken:        testCallbackToken,
			HTTPClient:           autoFilmServer.Client(),
		})
		require.NoError(t, err)
		defer coord.Close()

		jdb := New()
		cfg := envconfig.NewConfig()
		cfg.Set("cookiecloud_host", ccServerLocal.URL)
		cfg.Set("cookiecloud_uuid", testCCUUID)
		cfg.Set("cookiecloud_password", testCCPass)
		require.NoError(t, jdb.SetConfig(cfg))
		jdb.cookieCloudHTTPClient = ccServerLocal.Client()
		jdb.SetSessionCoordinator(coord)
		jdb.Scraper.SetTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("proxy dial failed: 403 forbidden by local firewall")
		}))

		_, err = jdb.GetMovieInfoByURLContext(context.Background(), "https://javdb.com/v/MixedID")
		require.Error(t, err)
		assert.Equal(t, int32(1), ccCalls.Load(), "only initial ensureCookieCloud should run, no forced refresh")
		assert.Zero(t, autoFilmCalls.Load(), "string-only 403 error must never trigger AutoFilm login")
	})
}

func TestJavDBFinalRetryStillFailedEnters300sCooldownWithoutRecursion(t *testing.T) {
	enc1, _ := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "v1", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "v2", ExpirationDate: 1999999999},
	})

	var ccPhase atomic.Int32
	ccPhase.Store(1)
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := enc1
		if ccPhase.Load() >= 2 {
			enc = enc2
		}
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
	}))
	t.Cleanup(ccServer.Close)

	var autoFilmCalls atomic.Int32
	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		autoFilmCalls.Add(1)
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		ccPhase.Store(2)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(SessionEvent{
			RequestID:         req.RequestID,
			Status:            "refreshed",
			Reason:            req.Reason,
			CookieFingerprint: fp2,
			SessionEpoch:      3003,
		})
	}))
	t.Cleanup(autoFilmServer.Close)

	var originCalls atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		http.Error(w, "Forbidden", http.StatusForbidden)
	}))
	t.Cleanup(originServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()

	jdb := New()
	cfg := envconfig.NewConfig()
	cfg.Set("cookiecloud_host", ccServer.URL)
	cfg.Set("cookiecloud_uuid", testCCUUID)
	cfg.Set("cookiecloud_password", testCCPass)
	require.NoError(t, jdb.SetConfig(cfg))
	jdb.cookieCloudHTTPClient = ccServer.Client()
	jdb.SetSessionCoordinator(coord)

	_, err = jdb.GetMovieInfoByURLContext(context.Background(), originServer.URL+"/v/MixedID")
	require.Error(t, err)
	assert.Equal(t, int32(3), originCalls.Load(), "must stop after 3 origin attempts without recursion")
	assert.Equal(t, int32(1), autoFilmCalls.Load(), "must trigger AutoFilm at most once")

	// 验证协调器已进入 300s 失败冷却。
	coord.mu.Lock()
	cooldownRemaining := coord.remoteCooldownUntil.Sub(coord.nowFn())
	coord.mu.Unlock()
	assert.Greater(t, cooldownRemaining, 290*time.Second)
}

func TestJavDBSearchMovieContextSharesDeadlineAcrossWesternLimiter(t *testing.T) {
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// 首次返回空列表，迫使触发欧美年份替代查询；替代查询会再次经过限速器。
		_, _ = w.Write([]byte(`<html><body><div class="movie-list"></div></body></html>`))
	}))
	t.Cleanup(originServer.Close)

	jdb := New()
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"
	jdb.SetWesternSearchInterval(500 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := jdb.SearchMovieContext(ctx, "BrazzersExxtras.24.01.15")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 300*time.Millisecond)
}

func TestJavDBOwnershipFailureNeverTriggersAutoFilm(t *testing.T) {
	// 非专用记录（autofilm 为空）即使原站连续登录失效，也绝不触发 AutoFilm 远程重登！
	ccServer, _, _ := newJavDBRecoveryCookieCloud(t)
	var autoFilmCalls atomic.Int32
	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		autoFilmCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(autoFilmServer.Close)

	var originCalls atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(javDBExplicitLoginPageHTML))
	}))
	t.Cleanup(originServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()

	jdb := New()
	cfg := envconfig.NewConfig()
	cfg.Set("cookiecloud_host", ccServer.URL)
	cfg.Set("cookiecloud_uuid", "test-uuid")
	cfg.Set("cookiecloud_password", "test-password")
	require.NoError(t, jdb.SetConfig(cfg))
	jdb.cookieCloudHTTPClient = ccServer.Client()
	jdb.SetSessionCoordinator(coord)

	_, err = jdb.GetMovieInfoByURLContext(context.Background(), originServer.URL+"/v/MixedID")
	require.ErrorIs(t, err, ErrLoginRequired)
	assert.Equal(t, int32(2), originCalls.Load(), "non-dedicated CookieCloud still allows 1 local refresh retry")
	assert.Zero(t, autoFilmCalls.Load(), "non-dedicated CookieCloud must never trigger AutoFilm remote login")
}
