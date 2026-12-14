package route

import (
	"bytes"
	"encoding/json"
	goerr "errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/metatube-community/metatube-sdk-go/engine"
	"github.com/metatube-community/metatube-sdk-go/provider/javdb"
)

const (
	javDBSessionCallbackPath     = "/v1/internal/javdb/session-refreshed"
	maxJavDBSessionCallbackBytes = 4096
)

type javDBSessionRejectedResponse struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type javDBSessionAcceptedResponse struct {
	RequestID string `json:"request_id"`
	Status    string `json:"status"`
}

type javDBSessionCallbackPayload struct {
	RequestID         *string `json:"request_id"`
	Status            *string `json:"status"`
	Reason            *string `json:"reason"`
	CookieFingerprint *string `json:"cookie_fingerprint"`
	SessionEpoch      *int64  `json:"session_epoch"`
}

func registerInternalJavDBSessionRoute(r *gin.Engine, app *engine.Engine) {
	r.POST(
		javDBSessionCallbackPath,
		javDBSessionCallbackMiddleware(),
		postJavDBSessionRefreshed(app),
	)
}

func javDBSessionCallbackMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		defer func() {
			if recovered := recover(); recovered != nil {
				// 独立 panic 恢复：禁止向 HTTP 响应或日志泄露 panic 原文细节。
				log.Printf("JavDB session callback panic recovered")
				c.Header("Cache-Control", "no-store")
				c.AbortWithStatusJSON(http.StatusInternalServerError, javDBSessionRejectedResponse{
					Status: "rejected",
					Reason: "unavailable",
				})
			}
		}()
		c.Next()
	}
}

func writeJavDBSessionRejected(c *gin.Context, code int, reason string) {
	c.Header("Cache-Control", "no-store")
	c.AbortWithStatusJSON(code, javDBSessionRejectedResponse{
		Status: "rejected",
		Reason: reason,
	})
}

func postJavDBSessionRefreshed(app *engine.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")

		// 1. 拒绝任何非空 query 参数（含 ?foo=bar 或裸 ?）。
		if c.Request.URL.RawQuery != "" || c.Request.URL.ForceQuery {
			writeJavDBSessionRejected(c, http.StatusBadRequest, "invalid_request")
			return
		}

		// 2. 校验配置状态（未配置 404 disabled，非法配置 503 configuration_error）。
		if app == nil {
			writeJavDBSessionRejected(c, http.StatusNotFound, "disabled")
			return
		}
		switch app.JavDBSessionRecoveryStatus() {
		case engine.JavDBSessionRecoveryConfigError:
			writeJavDBSessionRejected(c, http.StatusServiceUnavailable, "configuration_error")
			return
		case engine.JavDBSessionRecoveryDisabled:
			writeJavDBSessionRejected(c, http.StatusNotFound, "disabled")
			return
		}
		coord := app.JavDBSessionCoordinator()
		if coord == nil || !coord.Enabled() {
			writeJavDBSessionRejected(c, http.StatusNotFound, "disabled")
			return
		}

		// 3. 独立 Bearer 鉴权（常量时间比较 MT_JAVDB_CALLBACK_TOKEN）。
		token, ok := extractBearerToken(c.GetHeader("Authorization"))
		if !ok || !coord.VerifyCallbackToken(token) {
			writeJavDBSessionRejected(c, http.StatusUnauthorized, "unauthorized")
			return
		}

		// 4. 严格校验 Content-Type: application/json。
		mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
		if err != nil || !strings.EqualFold(mediaType, "application/json") {
			writeJavDBSessionRejected(c, http.StatusUnsupportedMediaType, "invalid_request")
			return
		}

		// 5. 流式 4096 字节请求体上限校验。
		if c.Request.ContentLength > maxJavDBSessionCallbackBytes {
			writeJavDBSessionRejected(c, http.StatusRequestEntityTooLarge, "invalid_request")
			return
		}
		if c.Request.Body == nil {
			writeJavDBSessionRejected(c, http.StatusBadRequest, "invalid_request")
			return
		}
		body, readErr := io.ReadAll(io.LimitReader(c.Request.Body, maxJavDBSessionCallbackBytes+1))
		if readErr != nil {
			var maxBytesErr *http.MaxBytesError
			if goerr.As(readErr, &maxBytesErr) {
				writeJavDBSessionRejected(c, http.StatusRequestEntityTooLarge, "invalid_request")
				return
			}
			writeJavDBSessionRejected(c, http.StatusBadRequest, "invalid_request")
			return
		}
		if len(body) > maxJavDBSessionCallbackBytes {
			writeJavDBSessionRejected(c, http.StatusRequestEntityTooLarge, "invalid_request")
			return
		}

		// 6. 严格 JSON 解码：拒绝未知字段（含 callback_url/url/host）、缺字段、类型错误及尾随 JSON。
		event, decodeErr := decodeStrictJavDBSessionEvent(body)
		if decodeErr != nil {
			writeJavDBSessionRejected(c, http.StatusBadRequest, "invalid_request")
			return
		}

		// 7. 交由协调器校验、去重与异步入队，并按契约映射状态码。
		outcome, notifyErr := coord.Notify(event)
		if notifyErr != nil {
			switch {
			case goerr.Is(notifyErr, javdb.ErrInvalidSessionEvent):
				writeJavDBSessionRejected(c, http.StatusBadRequest, "invalid_request")
			case goerr.Is(notifyErr, javdb.ErrSessionEventConflict):
				writeJavDBSessionRejected(c, http.StatusConflict, "conflict")
			case goerr.Is(notifyErr, javdb.ErrSessionSyncDisabled):
				writeJavDBSessionRejected(c, http.StatusNotFound, "disabled")
			case goerr.Is(notifyErr, javdb.ErrSessionCoordinatorClosed):
				writeJavDBSessionRejected(c, http.StatusServiceUnavailable, "unavailable")
			default:
				writeJavDBSessionRejected(c, http.StatusServiceUnavailable, "unavailable")
			}
			return
		}

		switch outcome {
		case "accepted":
			c.JSON(http.StatusAccepted, javDBSessionAcceptedResponse{
				RequestID: event.RequestID,
				Status:    "accepted",
			})
		case "duplicate", "ignored":
			c.JSON(http.StatusOK, javDBSessionAcceptedResponse{
				RequestID: event.RequestID,
				Status:    outcome,
			})
		default:
			writeJavDBSessionRejected(c, http.StatusServiceUnavailable, "unavailable")
		}
	}
}

func extractBearerToken(header string) (string, bool) {
	if !strings.HasPrefix(header, "Bearer ") {
		return "", false
	}
	token := strings.TrimPrefix(header, "Bearer ")
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

func decodeStrictJavDBSessionEvent(body []byte) (javdb.SessionEvent, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return javdb.SessionEvent{}, javdb.ErrInvalidSessionEvent
	}

	var payload javDBSessionCallbackPayload
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		return javdb.SessionEvent{}, javdb.ErrInvalidSessionEvent
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return javdb.SessionEvent{}, javdb.ErrInvalidSessionEvent
	}

	if payload.RequestID == nil ||
		payload.Status == nil ||
		payload.Reason == nil ||
		payload.CookieFingerprint == nil ||
		payload.SessionEpoch == nil {
		return javdb.SessionEvent{}, javdb.ErrInvalidSessionEvent
	}

	// 二次检查键名精确小写白名单，避免 encoding/json 大小写不敏感匹配放行非规范键名。
	var rawKeys map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawKeys); err != nil {
		return javdb.SessionEvent{}, javdb.ErrInvalidSessionEvent
	}
	for k := range rawKeys {
		switch k {
		case "request_id", "status", "reason", "cookie_fingerprint", "session_epoch":
		default:
			return javdb.SessionEvent{}, javdb.ErrInvalidSessionEvent
		}
	}

	return javdb.SessionEvent{
		RequestID:         *payload.RequestID,
		Status:            *payload.Status,
		Reason:            *payload.Reason,
		CookieFingerprint: *payload.CookieFingerprint,
		SessionEpoch:      *payload.SessionEpoch,
	}, nil
}
