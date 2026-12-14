package javdb

import (
	"context"
	"encoding/json"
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

const javDBRecoveryActorDetailHTML = `
<!DOCTYPE html>
<html><body>
  <div class="actor-section">
    <span class="avatar" style="background-image: url('https://c0.jdbstatic.com/avatars/ev/EvkJ.jpg')"></span>
    <span class="actor-section-name">河北彩花 218 部影片</span>
    <span class="section-meta">河北樱花</span>
  </div>
</body></html>`

const javDBRecoveryActorSearchHTML = `
<!DOCTYPE html>
<html><body>
  <div id="actors" class="actors">
    <div class="box actor-box">
      <a href="/actors/EvkJ" title="河北彩花, 河北樱花">
        <figure class="image"><img class="avatar" src="https://c0.jdbstatic.com/avatars/ev/EvkJ.jpg"></figure>
        <strong>河北彩花</strong>
      </a>
    </div>
  </div>
</body></html>`

const javDBActorChallenge403HTML = `
<!DOCTYPE html>
<html><body>
  <title>Just a moment...</title>
  <div class="cf-turnstile">Checking your browser</div>
</body></html>`

func newJavDBActorRecoveryClient(
	t *testing.T,
	cookieCloudServer *httptest.Server,
	cookieCloudRequests *atomic.Int32,
) *JavDBActor {
	t.Helper()

	cfg := envconfig.NewConfig()
	cfg.Set("cookiecloud_host", cookieCloudServer.URL)
	cfg.Set("cookiecloud_uuid", "test-uuid")
	cfg.Set("cookiecloud_password", "test-password")

	actor := NewActor()
	require.NoError(t, actor.SetConfig(cfg))
	actor.cookieCloudHTTPClient = cookieCloudServer.Client()
	require.NoError(t, actor.ensureCookieCloudCookies())
	cookieCloudRequests.Store(0)
	return actor
}

func probeActorCookies(actor *JavDBActor) (string, string) {
	var scraperCookie, fetcherCookie string
	c := actor.ClonedCollector()
	c.WithTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		scraperCookie = req.Header.Get("Cookie")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    req,
		}, nil
	}))
	_ = c.Visit("https://javdb.com/actors/EvkJ")

	actor.Fetcher.SetTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		fetcherCookie = req.Header.Get("Cookie")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    req,
		}, nil
	}))
	if resp, err := actor.Fetcher.Get("https://javdb.com/actors/EvkJ"); err == nil && resp != nil {
		_ = resp.Body.Close()
	}
	return scraperCookie, fetcherCookie
}

func TestJavDBActor_FetcherCookieJarAndManagedCookieCleanup(t *testing.T) {
	actor := NewActor()

	// 验证构造时 Fetcher 的 CookieJar 已初始化，且 ApplySessionSnapshot 同步写入 Scraper 与 Fetcher，
	// 并在新快照中删除消失的受管 Cookie。
	snap1 := SessionSnapshot{
		Origin:      "https://javdb.com",
		Fingerprint: strings.Repeat("1", 64),
		Generation:  1,
		Dedicated:   true,
		Cookies: []*http.Cookie{
			{Name: "_jdb_session", Value: "old-sess", Domain: ".javdb.com", Path: "/"},
			{Name: "stale_tok", Value: "remove-me", Domain: "javdb.com", Path: "/"},
		},
		HostOnly:  []bool{false, true},
		FetchedAt: time.Now(),
	}
	require.NoError(t, actor.ApplySessionSnapshot(snap1))
	assert.Equal(t, uint64(1), actor.SessionGeneration())

	s1, f1 := probeActorCookies(actor)
	assert.Contains(t, s1, "_jdb_session=old-sess")
	assert.Contains(t, s1, "stale_tok=remove-me")
	assert.Contains(t, f1, "_jdb_session=old-sess")
	assert.Contains(t, f1, "stale_tok=remove-me")

	snap2 := SessionSnapshot{
		Origin:      "https://javdb.com",
		Fingerprint: strings.Repeat("2", 64),
		Generation:  2,
		Dedicated:   true,
		Cookies: []*http.Cookie{
			{Name: "_jdb_session", Value: "new-sess", Domain: ".javdb.com", Path: "/"},
		},
		HostOnly:  []bool{false},
		FetchedAt: time.Now(),
	}
	require.NoError(t, actor.ApplySessionSnapshot(snap2))
	assert.Equal(t, uint64(2), actor.SessionGeneration())

	s2, f2 := probeActorCookies(actor)
	assert.Contains(t, s2, "_jdb_session=new-sess")
	assert.NotContains(t, s2, "stale_tok")
	assert.Contains(t, f2, "_jdb_session=new-sess")
	assert.NotContains(t, f2, "stale_tok")
}

func TestJavDBActor_LocalCookieCloudRecovery_DetailAndSearch(t *testing.T) {
	t.Run("detail_login_redirect_recovers_locally", func(t *testing.T) {
		ccServer, ccRequests, _ := newJavDBRecoveryCookieCloud(t)
		var originReqs atomic.Int32
		originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/actors/EvkJ":
				if originReqs.Add(1) == 1 {
					http.Redirect(w, r, "/login", http.StatusFound)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoveryActorDetailHTML)))
			case "/login":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(javDBExplicitLoginPageHTML))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(originServer.Close)

		actor := newJavDBActorRecoveryClient(t, ccServer, ccRequests)
		info, err := actor.GetActorInfoByURLContext(context.Background(), fmt.Sprintf("%s/actors/EvkJ", originServer.URL))
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "河北彩花", info.Name)
		assert.Equal(t, int32(2), originReqs.Load())
		assert.Equal(t, int32(1), ccRequests.Load())
	})

	t.Run("search_403_recovers_locally", func(t *testing.T) {
		ccServer, ccRequests, _ := newJavDBRecoveryCookieCloud(t)
		var originReqs atomic.Int32
		originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if originReqs.Add(1) == 1 {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoveryActorSearchHTML)))
		}))
		t.Cleanup(originServer.Close)

		actor := newJavDBActorRecoveryClient(t, ccServer, ccRequests)
		actor.searchEndpoint = originServer.URL + "/search?f=actor&q=%s"
		results, err := actor.SearchActorContext(context.Background(), "河北彩花")
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "EvkJ", results[0].ID)
		assert.Equal(t, int32(2), originReqs.Load())
		assert.Equal(t, int32(1), ccRequests.Load())
	})
}

func TestJavDBActor_HiddenLoginModalDoesNotTriggerRecovery(t *testing.T) {
	ccServer, ccRequests, _ := newJavDBRecoveryCookieCloud(t)
	var detailReqs, searchReqs atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if strings.HasPrefix(r.URL.Path, "/actors/") {
			detailReqs.Add(1)
			_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoveryActorDetailHTML)))
			return
		}
		searchReqs.Add(1)
		_, _ = w.Write([]byte(javDBRecoveryPageWithLoginModal(javDBRecoveryActorSearchHTML)))
	}))
	t.Cleanup(originServer.Close)

	actor := newJavDBActorRecoveryClient(t, ccServer, ccRequests)
	actor.searchEndpoint = originServer.URL + "/search?f=actor&q=%s"

	info, err := actor.GetActorInfoByURLContext(context.Background(), originServer.URL+"/actors/EvkJ")
	require.NoError(t, err)
	assert.Equal(t, "河北彩花", info.Name)

	results, err := actor.SearchActorContext(context.Background(), "河北彩花")
	require.NoError(t, err)
	require.Len(t, results, 1)

	assert.Equal(t, int32(1), detailReqs.Load())
	assert.Equal(t, int32(1), searchReqs.Load())
	assert.Equal(t, int32(0), ccRequests.Load(), "正常演员页的隐藏登录弹窗不得触发恢复")
}

func TestJavDBActor_ChallengeAndRateLimitDoNotTriggerRecovery(t *testing.T) {
	ccServer, ccRequests, _ := newJavDBRecoveryCookieCloud(t)

	t.Run("403_with_interactive_challenge", func(t *testing.T) {
		ccRequests.Store(0)
		var reqs atomic.Int32
		originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqs.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(javDBActorChallenge403HTML))
		}))
		t.Cleanup(originServer.Close)

		actor := newJavDBActorRecoveryClient(t, ccServer, ccRequests)
		_, err := actor.GetActorInfoByURLContext(context.Background(), originServer.URL+"/actors/EvkJ")
		require.ErrorIs(t, err, ErrSessionInteractiveChallenge)
		assert.Equal(t, int32(1), reqs.Load())
		assert.Equal(t, int32(0), ccRequests.Load())
	})

	t.Run("429_rate_limited", func(t *testing.T) {
		ccRequests.Store(0)
		var reqs atomic.Int32
		originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqs.Add(1)
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		t.Cleanup(originServer.Close)

		actor := newJavDBActorRecoveryClient(t, ccServer, ccRequests)
		actor.searchEndpoint = originServer.URL + "/search?f=actor&q=%s"
		_, err := actor.SearchActorContext(context.Background(), "河北彩花")
		require.ErrorIs(t, err, ErrSessionRateLimited)
		assert.Equal(t, int32(1), reqs.Load())
		assert.Equal(t, int32(0), ccRequests.Load())
	})
}

func TestJavDBActor_RemoteRecoverySynchronizesMovieAndActorProviders(t *testing.T) {
	oldCookies := []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "stale-session", ExpirationDate: float64(time.Now().Add(time.Hour).Unix())},
		{Domain: "javdb.com", Path: "/", Name: "obsolete_key", Value: "remove-me", ExpirationDate: float64(time.Now().Add(time.Hour).Unix())},
	}
	newCookies := []cookieCloudCookie{
		{Domain: ".javdb.com", Path: "/", Name: "_jdb_session", Value: "fresh-session", ExpirationDate: float64(time.Now().Add(time.Hour).Unix())},
	}
	oldEnc, oldFP := buildDedicatedCookieCloudPayload(t, oldCookies)
	newEnc, newFP := buildDedicatedCookieCloudPayload(t, newCookies)
	require.NotEqual(t, oldFP, newFP)

	var ccMu sync.Mutex
	currentEnc := oldEnc
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ccMu.Lock()
		enc := currentEnc
		ccMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: enc})
	}))
	t.Cleanup(ccServer.Close)

	var coord *SessionCoordinator
	var refreshCalls atomic.Int32
	autoFilmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, autoFilmRefreshPath, r.URL.Path)
		assert.Equal(t, "Bearer "+testRefreshToken, r.Header.Get("Authorization"))
		var req autoFilmRefreshRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, oldFP, req.CookieFingerprint)
		assert.Equal(t, "login_required", req.Reason)
		refreshCalls.Add(1)

		// 模拟 AutoFilm 登录完成、更新 CookieCloud 并发送异步回调。
		ccMu.Lock()
		currentEnc = newEnc
		ccMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(autoFilmAckResponse{
			RequestID: req.RequestID,
			Status:    "accepted",
		})

		go func(reqID string) {
			time.Sleep(25 * time.Millisecond)
			_, _ = coord.Notify(SessionEvent{
				RequestID:         reqID,
				Status:            "refreshed",
				Reason:            "login_required",
				CookieFingerprint: newFP,
				SessionEpoch:      time.Now().UnixMilli(),
			})
		}(req.RequestID)
	}))
	t.Cleanup(autoFilmServer.Close)

	var err error
	coord, err = NewSessionCoordinator(SessionRecoveryConfig{
		AutoFilmBaseURL:      autoFilmServer.URL,
		AutoFilmRefreshToken: testRefreshToken,
		CallbackToken:        testCallbackToken,
		RecoveryWait:         3 * time.Second,
		RecoveryBudget:       15 * time.Second,
		HTTPClient:           autoFilmServer.Client(),
	})
	require.NoError(t, err)
	defer coord.Close()
	coord.fallbackReserve = 200 * time.Millisecond

	ccCfg := envconfig.NewConfig()
	ccCfg.Set("cookiecloud_host", ccServer.URL)
	ccCfg.Set("cookiecloud_uuid", testCCUUID)
	ccCfg.Set("cookiecloud_password", testCCPass)

	movie := New()
	require.NoError(t, movie.SetConfig(ccCfg))
	movie.cookieCloudHTTPClient = ccServer.Client()
	movie.SetSessionCoordinator(coord)

	actor := NewActor()
	require.NoError(t, actor.SetConfig(ccCfg))
	actor.cookieCloudHTTPClient = ccServer.Client()
	actor.SetSessionCoordinator(coord)

	var actorAttempts atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := actorAttempts.Add(1)
		if n <= 2 {
			// 第 1 次失败 + 本地强刷后第 2 次仍失败 -> 触发 AutoFilm 远程恢复。
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(javDBExplicitLoginPageHTML))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(javDBRecoveryActorSearchHTML))
	}))
	t.Cleanup(originServer.Close)

	actor.searchEndpoint = originServer.URL + "/search?f=actor&q=%s"
	results, err := actor.SearchActorContext(context.Background(), "河北彩花")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "EvkJ", results[0].ID)
	assert.Equal(t, int32(3), actorAttempts.Load())
	assert.Equal(t, int32(1), refreshCalls.Load())

	// 验证电影与演员 provider 已同步更新到相同代次并清除消失的受管 Cookie。
	assert.Equal(t, actor.SessionGeneration(), movie.SessionGeneration())
	assert.GreaterOrEqual(t, movie.SessionGeneration(), uint64(2))

	movieCookies := make(map[string]string)
	for _, ck := range movie.ClonedCollector().Cookies("https://javdb.com/v/TestID") {
		movieCookies[ck.Name] = ck.Value
	}
	assert.Equal(t, "fresh-session", movieCookies["_jdb_session"])
	_, staleOnMovie := movieCookies["obsolete_key"]
	assert.False(t, staleOnMovie)

	actorScraperCookie, actorFetcherCookie := probeActorCookies(actor)
	assert.Contains(t, actorScraperCookie, "_jdb_session=fresh-session")
	assert.NotContains(t, actorScraperCookie, "obsolete_key")
	assert.Contains(t, actorFetcherCookie, "_jdb_session=fresh-session")
	assert.NotContains(t, actorFetcherCookie, "obsolete_key")
}

func TestJavDBActor_ContextCancellationStopsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	actor := NewActor()
	_, err := actor.GetActorInfoByURLContext(ctx, "https://javdb.com/actors/EvkJ")
	require.ErrorIs(t, err, context.Canceled)

	_, err = actor.SearchActorContext(ctx, "河北彩花")
	require.ErrorIs(t, err, context.Canceled)
}
