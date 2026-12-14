package javdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

const (
	testRefreshToken  = "refresh-token-0123456789abcdef0123456789"
	testCallbackToken = "callback-token-fedcba9876543210fedcba987"
	testCCUUID        = "dedicated-uuid-1"
	testCCPass        = "dedicated-pass-1"
)

func buildDedicatedCookieCloudPayload(t *testing.T, cookies []cookieCloudCookie) (string, string) {
	t.Helper()
	payload := cookieCloudPayload{
		Autofilm: cookieCloudAutofilmMarker,
		CookieData: map[string][]cookieCloudCookie{
			"javdb.com": cookies,
		},
	}
	plain, err := json.Marshal(payload)
	require.NoError(t, err)
	fp, err := CookieFingerprintV1FromMap(payload.CookieData, "https://javdb.com")
	require.NoError(t, err)
	enc := encryptCookieCloudFixedForTest(t, plain, testCCUUID, testCCPass)
	return enc, fp
}

// mockActorTarget 模拟 AGY-D 的 JavDBActor 注册到同一个 SessionCoordinator。
type mockActorTarget struct {
	name      string
	binding   CookieCloudBinding
	hasBind   bool
	mu        sync.Mutex
	gen       uint64
	snapshots []SessionSnapshot
	applied   map[string]string
	managed   managedCookieJarState
}

func (m *mockActorTarget) Name() string { return m.name }

func (m *mockActorTarget) CookieCloudBinding() (CookieCloudBinding, bool) {
	return m.binding, m.hasBind
}

func (m *mockActorTarget) ApplySessionSnapshot(snapshot SessionSnapshot) error {
	m.mu.Lock()
	if m.applied == nil {
		m.applied = make(map[string]string)
	}
	m.mu.Unlock()

	err := m.managed.ApplySnapshot(func(_ string, cookies []*http.Cookie) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, ck := range cookies {
			if ck.MaxAge < 0 {
				delete(m.applied, ck.Name+"|"+ck.Domain+"|"+ck.Path)
			} else {
				m.applied[ck.Name+"|"+ck.Domain+"|"+ck.Path] = ck.Value
			}
		}
		return nil
	}, snapshot)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.gen = m.managed.Generation()
	m.snapshots = append(m.snapshots, snapshot)
	m.mu.Unlock()
	return nil
}

func (m *mockActorTarget) SessionGeneration() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

func (m *mockActorTarget) activeCookies() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.applied))
	for k, v := range m.applied {
		out[k] = v
	}
	return out
}

func TestSessionCoordinatorConfigValidationAndInternalHTTPClient(t *testing.T) {
	// 全空 -> 静默关闭且不报错。
	coord, err := NewSessionCoordinator(SessionRecoveryConfig{})
	require.NoError(t, err)
	defer coord.Close()
	assert.False(t, coord.Enabled())
	assert.Equal(t, 75*time.Second, coord.RecoveryWait())
	assert.Equal(t, 92*time.Second, coord.RecoveryBudget())

	// 默认内部客户端必须禁用代理与重定向。
	tr, ok := coord.httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, tr.Proxy)
	require.NotNil(t, coord.httpClient.CheckRedirect)
	assert.Error(t, coord.httpClient.CheckRedirect(nil, nil))

	badCases := []struct {
		name string
		cfg  SessionRecoveryConfig
	}{
		{
			name: "missing_callback_token",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://127.0.0.1:7070",
				AutoFilmRefreshToken: testRefreshToken,
			},
		},
		{
			name: "identical_tokens",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://127.0.0.1:7070",
				AutoFilmRefreshToken: testRefreshToken,
				CallbackToken:        testRefreshToken,
			},
		},
		{
			name: "short_token",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://127.0.0.1:7070",
				AutoFilmRefreshToken: "short",
				CallbackToken:        testCallbackToken,
			},
		},
		{
			name: "unsafe_token_chars",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://127.0.0.1:7070",
				AutoFilmRefreshToken: strings.Repeat("a", 31) + " ",
				CallbackToken:        testCallbackToken,
			},
		},
		{
			name: "url_with_userinfo",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://user:pass@127.0.0.1:7070",
				AutoFilmRefreshToken: testRefreshToken,
				CallbackToken:        testCallbackToken,
			},
		},
		{
			name: "url_with_path",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://127.0.0.1:7070/nested",
				AutoFilmRefreshToken: testRefreshToken,
				CallbackToken:        testCallbackToken,
			},
		},
		{
			name: "url_with_query",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://127.0.0.1:7070?a=1",
				AutoFilmRefreshToken: testRefreshToken,
				CallbackToken:        testCallbackToken,
			},
		},
		{
			name: "unsupported_scheme",
			cfg: SessionRecoveryConfig{
				AutoFilmBaseURL:      "ftp://127.0.0.1:7070",
				AutoFilmRefreshToken: testRefreshToken,
				CallbackToken:        testCallbackToken,
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewSessionCoordinator(tc.cfg)
			assert.Nil(t, c)
			require.ErrorIs(t, err, ErrSessionConfigInvalid)
		})
	}
}

func TestSessionCoordinatorRegisterConsistencyAndCookieCleanupAcrossTargets(t *testing.T) {
	var snapshotNum atomic.Int32
	hostTrue := true
	hostFalse := false

	enc1, _ := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", HostOnly: &hostFalse, Value: "sess_v1", ExpirationDate: 1999999999},
		{Domain: "javdb.com", Path: "/", Name: "stale_token", HostOnly: &hostTrue, Value: "old_val", ExpirationDate: 1999999999},
	})
	enc2, _ := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", HostOnly: &hostFalse, Value: "sess_v2", ExpirationDate: 1999999999},
	})

	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := enc1
		if snapshotNum.Load() >= 2 {
			enc = enc2
		}
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{
			Encrypted:  enc,
			CryptoType: "aes-128-cbc-fixed",
		})
	}))
	t.Cleanup(ccServer.Close)

	jdb := New()
	cfg := envconfig.NewConfig()
	cfg.Set("cookiecloud_host", ccServer.URL)
	cfg.Set("cookiecloud_uuid", testCCUUID)
	cfg.Set("cookiecloud_password", testCCPass)
	require.NoError(t, jdb.SetConfig(cfg))
	jdb.cookieCloudHTTPClient = ccServer.Client()

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{})
	require.NoError(t, err)
	defer coord.Close()
	require.NoError(t, coord.Register(jdb))

	// 注册配置不一致的目标必须被拒绝。
	mismatchActor := &mockActorTarget{
		name:    "JavDBActorMismatch",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:     ccServer.URL,
			UUID:     "other-uuid",
			Password: testCCPass,
			Origin:   "https://javdb.com",
		},
	}
	require.ErrorIs(t, coord.Register(mismatchActor), ErrSessionBindingMismatch)

	mismatchOrigin := &mockActorTarget{
		name:    "JavDBActorOriginMismatch",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:     ccServer.URL,
			UUID:     testCCUUID,
			Password: testCCPass,
			Origin:   "https://javdb522.com",
		},
	}
	require.ErrorIs(t, coord.Register(mismatchOrigin), ErrSessionBindingMismatch)

	// 注册配置一致的演员目标。
	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))

	// 第一次快照：同时写入 _jdb_session 和 stale_token 到 JavDB(Scraper+Fetcher) 与 Actor。
	snapshotNum.Store(1)
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)
	assert.Equal(t, uint64(1), jdb.SessionGeneration())
	assert.Equal(t, uint64(1), actor.SessionGeneration())
	assert.Equal(t, "old_val", actor.activeCookies()["stale_token||/"])
	assert.Equal(t, "sess_v1", actor.activeCookies()["_jdb_session|.javdb.com|/"])

	// 验证 JavDB 自身 Scraper 与 Fetcher 的 Jar 均含旧 Cookie。
	assertCookieHeaderContains := func(header string, want, forbid []string) {
		for _, w := range want {
			assert.Contains(t, header, w)
		}
		for _, f := range forbid {
			assert.NotContains(t, header, f)
		}
	}

	// 通过解析 jar 对 https://javdb.com/ 实际会发送的 Cookie 验证 Scraper 与 Fetcher 一致性。
	probeJarCookies := func() (string, string) {
		var scraperCookie, fetcherCookie string
		c := jdb.ClonedCollector()
		c.WithTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			scraperCookie = req.Header.Get("Cookie")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}))
		_ = c.Visit("https://javdb.com/")

		jdb.Fetcher.SetTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fetcherCookie = req.Header.Get("Cookie")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}))
		resp, err := jdb.Fetcher.Get("https://javdb.com/")
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
		return scraperCookie, fetcherCookie
	}

	s1, f1 := probeJarCookies()
	assertCookieHeaderContains(s1, []string{"_jdb_session=sess_v1", "stale_token=old_val", "locale=zh-CN"}, nil)
	assertCookieHeaderContains(f1, []string{"_jdb_session=sess_v1", "stale_token=old_val"}, nil)

	// 第二次快照：stale_token 消失，_jdb_session 更新为 sess_v2。
	snapshotNum.Store(2)
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), jdb.SessionGeneration())
	assert.Equal(t, uint64(2), actor.SessionGeneration())
	assert.NotContains(t, actor.activeCookies(), "stale_token||/")
	assert.Equal(t, "sess_v2", actor.activeCookies()["_jdb_session|.javdb.com|/"])

	s2, f2 := probeJarCookies()
	assertCookieHeaderContains(s2, []string{"_jdb_session=sess_v2", "locale=zh-CN"}, []string{"stale_token"})
	assertCookieHeaderContains(f2, []string{"_jdb_session=sess_v2"}, []string{"stale_token"})
}

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSessionCoordinatorNotifyValidationDedupConflictAndIgnore(t *testing.T) {
	fakeNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	enc, fp := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "fresh", ExpirationDate: 1999999999},
	})
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
	}))
	t.Cleanup(ccServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      "http://127.0.0.1:7070",
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
	})
	require.NoError(t, err)
	defer coord.Close()
	coord.nowFn = getNow

	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))
	assert.True(t, coord.VerifyCallbackToken(testCallbackToken))
	assert.False(t, coord.VerifyCallbackToken(testRefreshToken))

	// 字段非法校验。
	invalidEvents := []SessionEvent{
		{RequestID: "short", Status: "refreshed", Reason: "login_required", CookieFingerprint: fp, SessionEpoch: 1},
		{RequestID: strings.Repeat("A", 32), Status: "refreshed", Reason: "login_required", CookieFingerprint: fp, SessionEpoch: 1},
		{RequestID: strings.Repeat("a", 32), Status: "refreshed", Reason: "login_required", CookieFingerprint: "short", SessionEpoch: 1},
		{RequestID: strings.Repeat("a", 32), Status: "refreshed", Reason: "login_required", CookieFingerprint: fp, SessionEpoch: 0},
		{RequestID: strings.Repeat("a", 32), Status: "already_fresh", Reason: "login_required", CookieFingerprint: fp, SessionEpoch: 1},
		{RequestID: strings.Repeat("a", 32), Status: "failed", Reason: "background_login", CookieFingerprint: fp, SessionEpoch: 0},
		{RequestID: strings.Repeat("a", 32), Status: "failed", Reason: "timeout", CookieFingerprint: fp, SessionEpoch: maxJSSafeInteger + 1},
	}
	for _, ev := range invalidEvents {
		_, err := coord.Notify(ev)
		require.ErrorIs(t, err, ErrInvalidSessionEvent)
	}

	// 首次合法入队 -> accepted。
	ev1 := SessionEvent{
		RequestID:         "11111111111111111111111111111111",
		Status:            "refreshed",
		Reason:            "background_login",
		CookieFingerprint: fp,
		SessionEpoch:      200,
	}
	status, err := coord.Notify(ev1)
	require.NoError(t, err)
	assert.Equal(t, "accepted", status)

	// 等待异步 worker 处理完成。
	require.Eventually(t, func() bool {
		return actor.SessionGeneration() >= 1
	}, 2*time.Second, 10*time.Millisecond)

	// 相同内容重复 -> duplicate。
	status, err = coord.Notify(ev1)
	require.NoError(t, err)
	assert.Equal(t, "duplicate", status)

	// 同 request_id 不同内容 -> conflict (409)。
	conflictEv := ev1
	conflictEv.Reason = "login_required"
	_, err = coord.Notify(conflictEv)
	require.ErrorIs(t, err, ErrSessionEventConflict)

	// 过时 epoch -> ignored。
	staleEv := SessionEvent{
		RequestID:         "22222222222222222222222222222222",
		Status:            "refreshed",
		Reason:            "background_login",
		CookieFingerprint: fp,
		SessionEpoch:      100,
	}
	status, err = coord.Notify(staleEv)
	require.NoError(t, err)
	assert.Equal(t, "ignored", status)

	// 超过 15 分钟后原 request_id 缓存过期，可再次进入判断。
	advance(16 * time.Minute)
	status, err = coord.Notify(ev1)
	require.NoError(t, err)
	assert.Equal(t, "ignored", status) // 已有同 epoch+同指纹且无活跃等待者

	// 256 条上限测试：写入 260 条后缓存不超过 256。
	for i := 0; i < 260; i++ {
		id := strings.Repeat("0", 28) + string([]byte{
			"0123456789abcdef"[(i>>12)&0xf],
			"0123456789abcdef"[(i>>8)&0xf],
			"0123456789abcdef"[(i>>4)&0xf],
			"0123456789abcdef"[i&0xf],
		})
		_, err := coord.Notify(SessionEvent{
			RequestID:         id,
			Status:            "failed",
			Reason:            "timeout",
			CookieFingerprint: fp,
			SessionEpoch:      10, // < 200 -> ignored，仍计入缓存
		})
		require.NoError(t, err)
	}
	coord.mu.Lock()
	assert.LessOrEqual(t, len(coord.notifyCache), notifyDedupMaxEntries)
	coord.mu.Unlock()
}

func TestSessionCoordinatorEarlyCallbackBefore202AndSingleflightIsolation(t *testing.T) {
	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "old_sess", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "new_sess", ExpirationDate: 1999999999},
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
	var coordRef *SessionCoordinator
	release202 := make(chan struct{})
	callbackSent := make(chan struct{})

	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, autoFilmRefreshPath, r.URL.Path)
		assert.Equal(t, "Bearer "+testRefreshToken, r.Header.Get("Authorization"))
		autoFilmCalls.Add(1)

		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, fp1, req.CookieFingerprint)
		assert.Equal(t, "login_required", req.Reason)

		// 故意在写回 202 响应之前就推送回调！验证“先登记等待者后发请求”不会丢回调。
		ccPhase.Store(2)
		status, err := coordRef.Notify(SessionEvent{
			RequestID:         req.RequestID,
			Status:            "refreshed",
			Reason:            req.Reason,
			CookieFingerprint: fp2,
			SessionEpoch:      500,
		})
		require.NoError(t, err)
		assert.Equal(t, "accepted", status)
		close(callbackSent)

		<-release202
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(autoFilmAckResponse{
			RequestID: req.RequestID,
			Status:    "accepted",
		})
	}))
	t.Cleanup(autoFilmServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()
	coordRef = coord

	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))

	// 先拉取一次旧会话。
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)
	baseGen := actor.SessionGeneration()

	// 2 个并发等待者同时发起恢复，其中等待者 1 提前取消，等待者 2 在 202 响应返回前就被早到回调唤醒成功！
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	deadline := time.Now().Add(30 * time.Second)
	res1Ch := make(chan error, 1)
	res2Ch := make(chan error, 1)

	go func() {
		_, err := coord.recoverSession(ctx1, deadline, fp1, baseGen, "login_required")
		res1Ch <- err
	}()
	go func() {
		ok, err := coord.recoverSession(context.Background(), deadline, fp1, baseGen, "login_required")
		if err != nil {
			res2Ch <- err
			return
		}
		if !ok {
			res2Ch <- errors.New("expected recovery success")
			return
		}
		res2Ch <- nil
	}()

	<-callbackSent
	cancel1()
	require.NoError(t, <-res2Ch)
	_ = <-res1Ch // 等待者 1 可能是 canceled 或恰好抢先成功，但不影响等待者 2。
	close(release202)

	assert.Equal(t, int32(1), autoFilmCalls.Load(), "concurrent callers must merge into one AutoFilm flight")
	assert.Equal(t, "new_sess", actor.activeCookies()["_jdb_session|.javdb.com|/"])
}

func TestSessionCoordinatorFallbackCookieCloudWhenCallbackMissing(t *testing.T) {
	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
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

	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		// AutoFilm 受理后悄悄导出到 CookieCloud，但不发送回调！
		ccPhase.Store(2)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(autoFilmAckResponse{RequestID: req.RequestID, Status: "accepted"})
	}))
	t.Cleanup(autoFilmServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		RecoveryWait:         60 * time.Millisecond,
		RecoveryBudget:       500 * time.Millisecond,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()
	coord.fallbackReserve = 120 * time.Millisecond
	coord.cookieCloudTimeout = 200 * time.Millisecond

	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)

	deadline := time.Now().Add(500 * time.Millisecond)
	recovered, err := coord.recoverSession(context.Background(), deadline, fp1, actor.SessionGeneration(), "forbidden")
	require.NoError(t, err)
	assert.True(t, recovered)
	assert.Equal(t, fp2, coord.currentState().Fingerprint)
	assert.Equal(t, "v2", actor.activeCookies()["_jdb_session|.javdb.com|/"])
}

func TestSessionCoordinatorCooldownsAndStaleReadProtection(t *testing.T) {
	fakeNow := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s1", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s2", ExpirationDate: 1999999999},
	})

	var ccFail atomic.Bool
	var ccPhase atomic.Int32
	ccPhase.Store(1)
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ccFail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		enc := enc1
		if ccPhase.Load() >= 2 {
			enc = enc2
		}
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
	}))
	t.Cleanup(ccServer.Close)

	var autoFilmMode atomic.Int32 // 1=429 retry-after 600s, 2=200 failed/session_still_valid, 3=200 refreshed
	var autoFilmCalls atomic.Int32
	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		autoFilmCalls.Add(1)
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch autoFilmMode.Load() {
		case 1:
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(autoFilmAckResponse{Status: "rejected", Reason: "rate_limited"})
		case 2:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(SessionEvent{
				RequestID:         req.RequestID,
				Status:            "failed",
				Reason:            "session_still_valid",
				CookieFingerprint: fp1,
				SessionEpoch:      0,
			})
		case 3:
			ccPhase.Store(2)
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(SessionEvent{
				RequestID:         req.RequestID,
				Status:            "refreshed",
				Reason:            "login_required",
				CookieFingerprint: fp2,
				SessionEpoch:      999,
			})
		}
	}))
	t.Cleanup(autoFilmServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()
	coord.nowFn = getNow

	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)

	// 1) CookieCloud 单独失败 5s 缓存，但回调事件可突破！
	ccFail.Store(true)
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{attemptStart: getNow()})
	require.ErrorIs(t, err, ErrCookieCloudUnavailable)
	// 5s 内再次普通强刷直接复用失败缓存，即使恢复也不立即请求。
	ccFail.Store(false)
	ccPhase.Store(2)
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{attemptStart: getNow()})
	require.ErrorIs(t, err, ErrCookieCloudUnavailable)
	// 回调驱动的强刷绕过 5s 失败缓存，直接拉取新会话！
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{
		bypassCooldown: true,
		fromCallback:   true,
		targetEpoch:    10,
	})
	require.NoError(t, err)
	assert.Equal(t, fp2, coord.currentState().Fingerprint)

	// 2) 防止早发晚到的旧 CookieCloud 读取覆盖新会话。
	ccPhase.Store(1)
	oldFlight := &cookieCloudFlight{done: make(chan struct{})}
	coord.commitCookieCloudFetch(oldFlight, 1, 0, 0, cookieCloudRefreshOpts{}, &cookieCloudSnapshot{
		Origin:      "https://javdb.com",
		Fingerprint: fp1,
		Dedicated:   true,
		Cookies:     []*http.Cookie{{Name: "_jdb_session", Value: "s1", Domain: ".javdb.com", Path: "/"}},
		HostOnly:    []bool{false},
	}, nil)
	assert.Equal(t, fp2, coord.currentState().Fingerprint, "stale read must not overwrite newer session")

	// 重置为 fp1 测试各类远程冷却。
	ccPhase.Store(1)
	coord.mu.Lock()
	coord.currentFingerprint = fp1
	coord.latestSessionEpoch = 0
	coord.remoteCooldownUntil = time.Time{}
	coord.mu.Unlock()

	// 3) 429 + Retry-After: 600 -> 至少 600s 冷却。
	autoFilmMode.Store(1)
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "forbidden")
	require.ErrorIs(t, err, ErrSessionRateLimited)
	calls := autoFilmCalls.Load()
	advance(599 * time.Second)
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "forbidden")
	require.ErrorIs(t, err, ErrSessionRateLimited)
	assert.Equal(t, calls, autoFilmCalls.Load(), "must respect 600s Retry-After cooldown")
	advance(2 * time.Second)

	// 4) 200 failed/session_still_valid -> 300s 冷却。
	autoFilmMode.Store(2)
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "forbidden")
	require.ErrorIs(t, err, ErrSessionCooldown)
	calls = autoFilmCalls.Load()
	advance(299 * time.Second)
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "forbidden")
	require.ErrorIs(t, err, ErrSessionCooldown)
	assert.Equal(t, calls, autoFilmCalls.Load(), "must respect 300s failure cooldown")
	advance(2 * time.Second)

	// 5) 200 refreshed -> 120s 成功冷却。
	autoFilmMode.Store(3)
	ok, err := coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "login_required")
	require.NoError(t, err)
	assert.True(t, ok)
	calls = autoFilmCalls.Load()
	advance(119 * time.Second)
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp2, actor.SessionGeneration(), "login_required")
	require.ErrorIs(t, err, ErrSessionCooldown)
	assert.Equal(t, calls, autoFilmCalls.Load(), "must respect 120s success cooldown")

	// 6) 交互式挑战 -> 1800s 熔断。
	advance(2 * time.Second)
	coord.recordOriginChallenge()
	advance(1799 * time.Second)
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp2, actor.SessionGeneration(), "login_required")
	require.ErrorIs(t, err, ErrSessionInteractiveChallenge)
	assert.Equal(t, calls, autoFilmCalls.Load(), "must respect 1800s interactive challenge circuit breaker")
}

func TestSessionCoordinatorSubmitRetriesOnceWithSameRequestID(t *testing.T) {
	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s1", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s2", ExpirationDate: 1999999999},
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

	var seenMu sync.Mutex
	var seenIDs []string
	var attempt atomic.Int32

	customClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body autoFilmRefreshRequest
			require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
			seenMu.Lock()
			seenIDs = append(seenIDs, body.RequestID)
			seenMu.Unlock()

			if attempt.Add(1) == 1 {
				return nil, errors.New("connection reset by peer")
			}
			ccPhase.Store(2)
			respJSON, _ := json.Marshal(SessionEvent{
				RequestID:         body.RequestID,
				Status:            "refreshed",
				Reason:            body.Reason,
				CookieFingerprint: fp2,
				SessionEpoch:      777,
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       newReadCloser(respJSON),
				Request:    req,
			}, nil
		}),
	}

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      "http://127.0.0.1:7070",
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           customClient,
	})
	require.NoError(t, err)
	defer coord.Close()

	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)

	ok, err := coord.recoverSession(context.Background(), time.Now().Add(30*time.Second), fp1, actor.SessionGeneration(), "login_required")
	require.NoError(t, err)
	assert.True(t, ok)

	seenMu.Lock()
	require.Len(t, seenIDs, 2)
	assert.Equal(t, seenIDs[0], seenIDs[1], "retry on lost response must reuse identical request_id")
	seenMu.Unlock()
}

func TestSessionCoordinatorCallbackCookieCloudTransientUnavailableAllowsFallback(t *testing.T) {
	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "v1", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "v2", ExpirationDate: 1999999999},
	})

	runSubcase := func(t *testing.T, failResponsesAfterPhase2 int32) {
		t.Helper()
		var ccPhase atomic.Int32
		var ccErrCount atomic.Int32
		ccPhase.Store(1)

		ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ccPhase.Load() == 2 {
				n := ccErrCount.Add(1)
				if n <= failResponsesAfterPhase2 {
					http.Error(w, "temporary unavailable", http.StatusServiceUnavailable)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			enc := enc1
			if ccPhase.Load() >= 2 {
				enc = enc2
			}
			_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc, CryptoType: "aes-128-cbc-fixed"})
		}))
		t.Cleanup(ccServer.Close)

		var coordRef *SessionCoordinator
		autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req autoFilmRefreshRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			ccPhase.Store(2)

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(autoFilmAckResponse{RequestID: req.RequestID, Status: "accepted"})

			// 立即异步投递成功回调：此时 CookieCloud 暂不可读。
			go func(id, reason string) {
				status, err := coordRef.Notify(SessionEvent{
					RequestID:         id,
					Status:            "refreshed",
					Reason:            reason,
					CookieFingerprint: fp2,
					SessionEpoch:      600,
				})
				assert.NoError(t, err)
				assert.Equal(t, "accepted", status)
			}(req.RequestID, req.Reason)
		}))
		t.Cleanup(autoFilmServer.Close)

		coord, err := NewSessionCoordinator(SessionRecoveryConfig{
			AutoFilmBaseURL:      autoFilmServer.URL,
			AutoFilmRefreshToken: testRefreshToken,
			CallbackToken:        testCallbackToken,
			RecoveryWait:         80 * time.Millisecond,
			RecoveryBudget:       600 * time.Millisecond,
			HTTPClient:           autoFilmServer.Client(),
		})
		require.NoError(t, err)
		defer coord.Close()
		coord.callbackCCRetryDelay = 15 * time.Millisecond
		coord.fallbackReserve = 120 * time.Millisecond
		coord.cookieCloudTimeout = 200 * time.Millisecond
		coordRef = coord

		actor := &mockActorTarget{
			name:    "JavDBActor",
			hasBind: true,
			binding: CookieCloudBinding{
				Host:       ccServer.URL,
				UUID:       testCCUUID,
				Password:   testCCPass,
				Origin:     "https://javdb.com",
				HTTPClient: ccServer.Client(),
			},
		}
		require.NoError(t, coord.Register(actor))
		_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
		require.NoError(t, err)
		assert.Equal(t, fp1, coord.currentState().Fingerprint)

		ok, err := coord.recoverSession(context.Background(), time.Now().Add(600*time.Millisecond), fp1, actor.SessionGeneration(), "login_required")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, fp2, coord.currentState().Fingerprint)
		assert.Equal(t, "v2", actor.activeCookies()["_jdb_session|.javdb.com|/"])
	}

	t.Run("bounded_retry_recovers", func(t *testing.T) {
		// 第 1 次回调读失败，15ms 后第 2 次读恢复成功。
		runSubcase(t, 1)
	})

	t.Run("both_callback_reads_fail_then_fallback_recovers", func(t *testing.T) {
		// 回调初始读取 + 1 次重试均失败 (503)，协调器不提前杀死 flight，等待者走最终兜底强刷恢复成功。
		runSubcase(t, 2)
	})
}

func TestSessionCoordinatorAutoFilm429CooldownHonorsRetryAfter(t *testing.T) {
	fakeNow := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s1", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s2", ExpirationDate: 1999999999},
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
		call := autoFilmCalls.Add(1)
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		if call == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(autoFilmAckResponse{Status: "rejected", Reason: "cooldown"})
			return
		}
		ccPhase.Store(2)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(SessionEvent{
			RequestID:         req.RequestID,
			Status:            "refreshed",
			Reason:            req.Reason,
			CookieFingerprint: fp2,
			SessionEpoch:      888,
		})
	}))
	t.Cleanup(autoFilmServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()
	coord.nowFn = getNow

	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)

	// 首次请求被 AutoFilm 返回 429 cooldown + Retry-After: 30 -> ErrSessionCooldown，且不得写入 300s rateLimitUntil。
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "login_required")
	require.ErrorIs(t, err, ErrSessionCooldown)
	assert.NotErrorIs(t, err, ErrSessionRateLimited)
	assert.Equal(t, int32(1), autoFilmCalls.Load())

	// 推进 29s 仍处于 30s cooldown 内。
	advance(29 * time.Second)
	_, err = coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "login_required")
	require.ErrorIs(t, err, ErrSessionCooldown)
	assert.Equal(t, int32(1), autoFilmCalls.Load())

	// 再推进 2s（累计 31s < 300s）后应已过 30s 冷却并恢复成功。
	advance(2 * time.Second)
	ok, err := coord.recoverSession(context.Background(), getNow().Add(92*time.Second), fp1, actor.SessionGeneration(), "login_required")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int32(2), autoFilmCalls.Load())
	assert.Equal(t, fp2, coord.currentState().Fingerprint)
}

func TestSessionCoordinatorStaleFailedCallbackDoesNotPolluteActiveFlight(t *testing.T) {
	enc1, fp1 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s1", ExpirationDate: 1999999999},
	})
	enc2, fp2 := buildDedicatedCookieCloudPayload(t, []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "s2", ExpirationDate: 1999999999},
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

	reqCh := make(chan autoFilmRefreshRequest, 1)
	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		reqCh <- req
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(autoFilmAckResponse{RequestID: req.RequestID, Status: "accepted"})
	}))
	t.Cleanup(autoFilmServer.Close)

	coord, err := NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		RecoveryWait:         2 * time.Second,
		RecoveryBudget:       5 * time.Second,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()

	actor := &mockActorTarget{
		name:    "JavDBActor",
		hasBind: true,
		binding: CookieCloudBinding{
			Host:       ccServer.URL,
			UUID:       testCCUUID,
			Password:   testCCPass,
			Origin:     "https://javdb.com",
			HTTPClient: ccServer.Client(),
		},
	}
	require.NoError(t, coord.Register(actor))
	_, err = coord.forceCookieCloudRefresh(context.Background(), cookieCloudRefreshOpts{bypassCooldown: true})
	require.NoError(t, err)

	// 场景 1：存在活跃单飞（此时 latestSessionEpoch 为 0）时，旧请求迟到的 failed 回调不得终止新单飞，也不得污染冷却。
	resCh := make(chan error, 1)
	go func() {
		ok, recErr := coord.recoverSession(context.Background(), time.Now().Add(5*time.Second), fp1, actor.SessionGeneration(), "login_required")
		if recErr != nil {
			resCh <- recErr
			return
		}
		if !ok {
			resCh <- errors.New("expected success")
			return
		}
		resCh <- nil
	}()

	activeReq := <-reqCh
	status, err := coord.Notify(SessionEvent{
		RequestID:         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Status:            "failed",
		Reason:            "login_failed",
		CookieFingerprint: fp1,
		SessionEpoch:      0,
	})
	require.NoError(t, err)
	assert.Equal(t, "accepted", status)

	// 等待事件 worker 处理完迟到 failed 回调后验证：未触发冷却且 activeFlight 仍在正常等待。
	require.Eventually(t, func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return coord.activeFlight != nil &&
			coord.activeFlight.requestID == activeReq.RequestID &&
			coord.remoteCooldownUntil.IsZero() &&
			coord.rateLimitUntil.IsZero()
	}, 2*time.Second, 10*time.Millisecond)

	// 向活跃单飞投递成功回调，验证正常完成。
	ccPhase.Store(2)
	status, err = coord.Notify(SessionEvent{
		RequestID:         activeReq.RequestID,
		Status:            "refreshed",
		Reason:            activeReq.Reason,
		CookieFingerprint: fp2,
		SessionEpoch:      500,
	})
	require.NoError(t, err)
	assert.Equal(t, "accepted", status)
	require.NoError(t, <-resCh)

	// 场景 2：在 activeFlight 非空时，若 failed 事件的 SessionEpoch < latestSessionEpoch，Notify 直接返回 ignored。
	coord.mu.Lock()
	coord.activeFlight = &remoteRefreshFlight{requestID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", done: make(chan struct{}), ackCh: make(chan struct{})}
	coord.flightsByReqID["bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"] = coord.activeFlight
	coord.mu.Unlock()
	t.Cleanup(func() {
		coord.mu.Lock()
		coord.activeFlight = nil
		delete(coord.flightsByReqID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		coord.mu.Unlock()
	})

	status, err = coord.Notify(SessionEvent{
		RequestID:         "cccccccccccccccccccccccccccccccc",
		Status:            "failed",
		Reason:            "timeout",
		CookieFingerprint: fp1,
		SessionEpoch:      100, // < 500
	})
	require.NoError(t, err)
	assert.Equal(t, "ignored", status)
}

func newReadCloser(data []byte) io.ReadCloser { return io.NopCloser(bytes.NewReader(data)) }
