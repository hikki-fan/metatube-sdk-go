package route

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/database"
	"github.com/metatube-community/metatube-sdk-go/engine"
	"github.com/metatube-community/metatube-sdk-go/internal/envconfig"
	"github.com/metatube-community/metatube-sdk-go/provider/javdb"
	"github.com/metatube-community/metatube-sdk-go/route/auth"
)

const (
	routeTestRefreshToken  = "refresh-token-0123456789abcdef0123456789"
	routeTestCallbackToken = "callback-token-fedcba9876543210fedcba987"
	routeTestRequestID1    = "63840b64a8e348a590867dacd987e4ad"
	routeTestRequestID2    = "73840b64a8e348a590867dacd987e4ae"
	routeTestFP1           = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	routeTestFP2           = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func newRouteTestEngine(t *testing.T, opts ...engine.Option) *engine.Engine {
	t.Helper()
	db, err := database.Open(&database.Config{
		DSN:                  "",
		DisableAutomaticPing: true,
	})
	require.NoError(t, err)
	app := engine.New(db, opts...)
	t.Cleanup(app.Close)
	return app
}

func newEnabledRouteTestEngine(t *testing.T) *engine.Engine {
	t.Helper()
	return newRouteTestEngine(t, engine.WithJavDBSessionRecovery(javdb.SessionRecoveryConfig{
		AutoFilmBaseURL:      "http://192.168.50.100:7070",
		AutoFilmRefreshToken: routeTestRefreshToken,
		CallbackToken:        routeTestCallbackToken,
		RecoveryWait:         3 * time.Second,
		RecoveryBudget:       10 * time.Second,
	}))
}

func performCallbackRequest(
	r http.Handler,
	path string,
	authHeader string,
	contentType string,
	body io.Reader,
	contentLength int64,
) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, body)
	if contentLength != 0 {
		req.ContentLength = contentLength
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertRejectedJSON(t *testing.T, w *httptest.ResponseRecorder, wantCode int, wantReason string) {
	t.Helper()
	assert.Equal(t, wantCode, w.Code)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var resp javDBSessionRejectedResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "rejected", resp.Status)
	assert.Equal(t, wantReason, resp.Reason)
}

func TestJavDBSessionCallback_RegisteredBeforeRedirectAndRejectsQuery(t *testing.T) {
	app := newEnabledRouteTestEngine(t)
	r := New(app, auth.Token("general-api-token-123456"))

	// 即使携带 ?redirect=...，也不得经过 redirect 中间件，必须直接返回 400 invalid_request。
	w := performCallbackRequest(
		r,
		javDBSessionCallbackPath+"?redirect=JavDB:TestID",
		"Bearer "+routeTestCallbackToken,
		"application/json",
		strings.NewReader(`{}`),
		-1,
	)
	assertRejectedJSON(t, w, http.StatusBadRequest, "invalid_request")

	// 任意普通 query 参数均返回 400。
	w2 := performCallbackRequest(
		r,
		javDBSessionCallbackPath+"?foo=bar",
		"Bearer "+routeTestCallbackToken,
		"application/json",
		strings.NewReader(`{}`),
		-1,
	)
	assertRejectedJSON(t, w2, http.StatusBadRequest, "invalid_request")
}

func TestJavDBSessionCallback_ConfigStates(t *testing.T) {
	t.Run("disabled_returns_404", func(t *testing.T) {
		app := newRouteTestEngine(t)
		r := New(app, nil)
		w := performCallbackRequest(
			r,
			javDBSessionCallbackPath,
			"Bearer "+routeTestCallbackToken,
			"application/json",
			strings.NewReader(`{}`),
			-1,
		)
		assertRejectedJSON(t, w, http.StatusNotFound, "disabled")
	})

	t.Run("configuration_error_returns_503", func(t *testing.T) {
		app := newRouteTestEngine(t, engine.WithJavDBSessionRecoveryConfigError(envconfig.ErrJavDBSessionConfigInvalid))
		r := New(app, nil)
		w := performCallbackRequest(
			r,
			javDBSessionCallbackPath,
			"Bearer "+routeTestCallbackToken,
			"application/json",
			strings.NewReader(`{}`),
			-1,
		)
		assertRejectedJSON(t, w, http.StatusServiceUnavailable, "configuration_error")
	})

	t.Run("closed_coordinator_returns_503_unavailable", func(t *testing.T) {
		app := newEnabledRouteTestEngine(t)
		app.Close()
		r := New(app, nil)
		body := `{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0}`
		w := performCallbackRequest(
			r,
			javDBSessionCallbackPath,
			"Bearer "+routeTestCallbackToken,
			"application/json",
			strings.NewReader(body),
			-1,
		)
		assertRejectedJSON(t, w, http.StatusServiceUnavailable, "unavailable")
	})
}

func TestJavDBSessionCallback_AuthContentTypeSizeAndStrictJSON(t *testing.T) {
	app := newEnabledRouteTestEngine(t)
	r := New(app, auth.Token("general-api-token-only"))

	validBody := `{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0}`

	t.Run("missing_and_wrong_bearer_tokens_401", func(t *testing.T) {
		for _, authHdr := range []string{
			"",
			"Basic dXNlcjpwYXNz",
			"Bearer general-api-token-only",
			"Bearer " + routeTestRefreshToken,
			"Bearer " + routeTestCallbackToken + " extra",
		} {
			w := performCallbackRequest(r, javDBSessionCallbackPath, authHdr, "application/json", strings.NewReader(validBody), -1)
			assertRejectedJSON(t, w, http.StatusUnauthorized, "unauthorized")
		}
	})

	t.Run("non_json_content_type_415", func(t *testing.T) {
		for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data"} {
			w := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, ct, strings.NewReader(validBody), -1)
			assertRejectedJSON(t, w, http.StatusUnsupportedMediaType, "invalid_request")
		}
	})

	t.Run("oversized_body_streaming_413", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), maxJavDBSessionCallbackBytes+1)
		// ContentLength=-1 模拟 chunked 流式传输，验证 LimitReader 精确截断返回 413。
		w := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json", bytes.NewReader(oversized), -1)
		assertRejectedJSON(t, w, http.StatusRequestEntityTooLarge, "invalid_request")
	})

	t.Run("strict_json_rejects_unknown_ssrf_fields_and_trailing_json", func(t *testing.T) {
		badBodies := []string{
			// 拒绝 callback_url / url / host（防 SSRF）
			`{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0,"callback_url":"http://169.254.169.254/"}`,
			`{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0,"url":"http://evil.local"}`,
			`{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0,"host":"evil.local"}`,
			// 拒绝尾随 JSON
			validBody + `{"extra":1}`,
			validBody + ` 123`,
			// 拒绝非小写混淆字段名
			`{"REQUEST_ID":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0}`,
			// 拒绝缺少字段或 null
			`{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `"}`,
			`{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":null}`,
			// 拒绝非整数 session_epoch
			`{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":"0"}`,
			`{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":1.5}`,
			// 拒绝非法枚举组合（refreshed 要求 session_epoch > 0）
			`{"request_id":"` + routeTestRequestID1 + `","status":"refreshed","reason":"login_required","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0}`,
		}
		for _, body := range badBodies {
			w := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json; charset=utf-8", strings.NewReader(body), -1)
			assertRejectedJSON(t, w, http.StatusBadRequest, "invalid_request")
		}
	})
}

func TestJavDBSessionCallback_StatusMappingAcceptedDuplicateConflictIgnored(t *testing.T) {
	app := newEnabledRouteTestEngine(t)
	r := New(app, auth.Token("general-api-token-ignored-here"))

	event1 := `{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"login_failed","cookie_fingerprint":"` + routeTestFP1 + `","session_epoch":0}`

	// 1. 首次受理 -> 202 accepted
	w1 := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json; charset=utf-8", strings.NewReader(event1), -1)
	assert.Equal(t, http.StatusAccepted, w1.Code)
	assert.Equal(t, "no-store", w1.Header().Get("Cache-Control"))
	var acc javDBSessionAcceptedResponse
	require.NoError(t, json.Unmarshal(w1.Body.Bytes(), &acc))
	assert.Equal(t, routeTestRequestID1, acc.RequestID)
	assert.Equal(t, "accepted", acc.Status)

	// 2. 相同事件重复投递 -> 200 duplicate
	w2 := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json", strings.NewReader(event1), -1)
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "no-store", w2.Header().Get("Cache-Control"))
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &acc))
	assert.Equal(t, routeTestRequestID1, acc.RequestID)
	assert.Equal(t, "duplicate", acc.Status)

	// 3. 同一 request_id 不同内容 -> 409 conflict
	conflictBody := `{"request_id":"` + routeTestRequestID1 + `","status":"failed","reason":"export_failed","cookie_fingerprint":"` + routeTestFP2 + `","session_epoch":0}`
	w3 := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json", strings.NewReader(conflictBody), -1)
	assertRejectedJSON(t, w3, http.StatusConflict, "conflict")

	// 4. 先推进一个高 epoch，再投递过时事件 -> 200 ignored
	// 使用新协调器注入高 epoch 较为直接，这里通过合法 refreshed 事件触发（无 CookieCloud 不更新 epoch，改用 Notify 校验过时场景则测试 failed/refreshed 边界）。
	// 直接验证非冲突的新 request_id 可被正常受理 -> 202 accepted。
	event2 := `{"request_id":"` + routeTestRequestID2 + `","status":"refreshed","reason":"background_login","cookie_fingerprint":"` + routeTestFP2 + `","session_epoch":1797206400001}`
	w4 := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json", strings.NewReader(event2), -1)
	assert.Equal(t, http.StatusAccepted, w4.Code)
	require.NoError(t, json.Unmarshal(w4.Body.Bytes(), &acc))
	assert.Equal(t, routeTestRequestID2, acc.RequestID)
	assert.Equal(t, "accepted", acc.Status)
}

func encryptRouteTestCookieCloud(t *testing.T, plain []byte, uuid, password string) string {
	t.Helper()
	sum := md5.Sum([]byte(uuid + "-" + password))
	key := hex.EncodeToString(sum[:])[:16]
	block, err := aes.NewCipher([]byte(key))
	require.NoError(t, err)
	padLen := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, make([]byte, aes.BlockSize)).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out)
}

func TestJavDBSessionCallback_StaleEventReturns200Ignored(t *testing.T) {
	const (
		ccUUID = "route-cc-uuid"
		ccPass = "route-cc-pass"
		v1FP   = "2ad884c6d06f4d8c5601ed368c557bc90839b4312824233c84303c98b90167a0"
	)
	plain := []byte(`{"autofilm":"javdb-origin-v1","cookie_data":{".javdb.com":[{"domain":".JaVdB.CoM","path":"/","name":"_jdb_session","hostOnly":false,"value":"abc123","expirationDate":1999999999}]}}`)
	encrypted := encryptRouteTestCookieCloud(t, plain, ccUUID, ccPass)

	var ccHits atomic.Int32
	ccServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ccHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"encrypted":   encrypted,
			"crypto_type": "aes-128-cbc-fixed",
		})
	}))
	t.Cleanup(ccServer.Close)

	ccCfg := envconfig.NewConfig()
	ccCfg.Set("cookiecloud_host", ccServer.URL)
	ccCfg.Set("cookiecloud_uuid", ccUUID)
	ccCfg.Set("cookiecloud_password", ccPass)

	app := newRouteTestEngine(t,
		engine.WithMovieProviderConfig(javdb.Name, ccCfg),
		engine.WithActorProviderConfig(javdb.ActorProviderName, ccCfg),
		engine.WithJavDBSessionRecovery(javdb.SessionRecoveryConfig{
			AutoFilmBaseURL:      "http://192.168.50.100:7070",
			AutoFilmRefreshToken: routeTestRefreshToken,
			CallbackToken:        routeTestCallbackToken,
		}),
	)
	r := New(app, nil)

	// 发送高 epoch 的 background_login 回调 -> 202 accepted，异步强刷 CookieCloud 并记录 latestSessionEpoch=2000。
	freshBody := `{"request_id":"` + routeTestRequestID1 + `","status":"refreshed","reason":"background_login","cookie_fingerprint":"` + v1FP + `","session_epoch":2000}`
	w1 := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json", strings.NewReader(freshBody), -1)
	assert.Equal(t, http.StatusAccepted, w1.Code)

	// 等待异步事件 worker 拉取 CookieCloud 并完成更新。
	require.Eventually(t, func() bool {
		movieP, err := app.GetMovieProviderByName(javdb.Name)
		if err != nil {
			return false
		}
		actorP, err := app.GetActorProviderByName(javdb.ActorProviderName)
		if err != nil {
			return false
		}
		return movieP.(*javdb.JavDB).SessionGeneration() >= 1 &&
			actorP.(*javdb.JavDBActor).SessionGeneration() >= 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.GreaterOrEqual(t, ccHits.Load(), int32(1))

	// 再投递一个更小 session_epoch=1000 的过时事件 -> 200 ignored。
	staleBody := `{"request_id":"` + routeTestRequestID2 + `","status":"refreshed","reason":"background_login","cookie_fingerprint":"` + routeTestFP2 + `","session_epoch":1000}`
	w2 := performCallbackRequest(r, javDBSessionCallbackPath, "Bearer "+routeTestCallbackToken, "application/json", strings.NewReader(staleBody), -1)
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "no-store", w2.Header().Get("Cache-Control"))
	var resp javDBSessionAcceptedResponse
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &resp))
	assert.Equal(t, routeTestRequestID2, resp.RequestID)
	assert.Equal(t, "ignored", resp.Status)
}

func TestJavDBSessionCallback_PanicRecoveryDoesNotLeakRawText(t *testing.T) {
	const sensitivePanic = "secret-internal-panic-detail-xyz123"
	r := gin.New()
	r.Use(logger(), recovery())
	r.POST(javDBSessionCallbackPath, javDBSessionCallbackMiddleware(), func(c *gin.Context) {
		panic(sensitivePanic)
	})

	w := performCallbackRequest(r, javDBSessionCallbackPath, "", "application/json", strings.NewReader(`{}`), -1)
	assertRejectedJSON(t, w, http.StatusInternalServerError, "unavailable")
	assert.NotContains(t, w.Body.String(), sensitivePanic)
}

func TestRouteInfoAndSearch_PropagateRequestContext(t *testing.T) {
	app := newRouteTestEngine(t)
	r := New(app, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	req := httptest.NewRequest(http.MethodGet, "/v1/movies/JavDB/TestID?lazy=false", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), context.Canceled.Error())

	reqSearch := httptest.NewRequest(http.MethodGet, "/v1/actors/search?q=%E6%B2%B3%E5%8C%97%E5%BD%A9%E8%8A%B1&provider=JavDBActor&fallback=false", nil).WithContext(ctx)
	wSearch := httptest.NewRecorder()
	r.ServeHTTP(wSearch, reqSearch)
	assert.Equal(t, http.StatusInternalServerError, wSearch.Code)
	assert.Contains(t, wSearch.Body.String(), context.Canceled.Error())
}
