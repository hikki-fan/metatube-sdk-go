package javdb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/internal/envconfig"
)

func newJavDBMirrorIntegrationServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		movie := map[string]any{
			"id":        "MiXeDopaqueID",
			"type":      0,
			"number":    "ABP-123",
			"title":     "Mirror integration fixture",
			"cover_url": "https://images.example/mirror.jpg",
		}
		switch r.URL.Path {
		case "/api/v2/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": 1,
				"data": map[string]any{
					"movies": []map[string]any{movie},
				},
			})
		case "/api/v4/movies/MiXeDopaqueID":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": 1,
				"data":    map[string]any{"movie": movie},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func TestJavDBMirrorDefaultsAndCustomOriginOptIn(t *testing.T) {
	jdb := New()
	assert.True(t, jdb.mirrorEnabled)
	assert.Equal(t, defaultMirrorBaseURL, jdb.mirrorBaseURL)
	assert.Equal(t, 8*time.Second, jdb.mirrorTimeout)
	assert.Equal(t, mirrorModeOnly, jdb.mirrorMode)
	assert.False(t, jdb.shouldUseMirror("http://127.0.0.1:12345/v/Fixture"))
	assert.True(t, jdb.shouldUseMirror("https://javdb.com/v/Fixture"))
	assert.True(t, jdb.shouldUseMirror(jdb.searchURL))

	server, _ := newJavDBMirrorIntegrationServer(t)
	config := envconfig.NewConfig()
	config.Set("mirror_base_url", server.URL+"/api")
	config.Set("mirror_timeout", "250ms")
	require.NoError(t, jdb.SetConfig(config))
	assert.Equal(t, 250*time.Millisecond, jdb.mirrorTimeout)
	assert.True(t, jdb.shouldUseMirror("http://127.0.0.1:12345/v/Fixture"))

	disabled := envconfig.NewConfig()
	disabled.Set("mirror_enabled", "false")
	require.NoError(t, jdb.SetConfig(disabled))
	assert.False(t, jdb.shouldUseMirror("https://javdb.com/v/Fixture"))
}

func TestJavDBMirrorOnlyDoesNotFallBackToOrigin(t *testing.T) {
	var mirrorRequests atomic.Int32
	mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v2/search" {
			_, _ = w.Write([]byte(`{"success":1,"data":{"movies":[]}}`))
			return
		}
		http.Error(w, "mirror unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(mirrorServer.Close)

	var originRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		originRequests.Add(1)
		http.Error(w, "origin must not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(originServer.Close)

	config := envconfig.NewConfig()
	config.Set("mirror_base_url", mirrorServer.URL+"/api")
	config.Set("mirror_timeout", "1s")
	jdb := New()
	require.NoError(t, jdb.SetConfig(config))
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"
	jdb.movieURL = originServer.URL + "/v/%s"

	results, err := jdb.SearchMovie("ABP-123")
	require.NoError(t, err)
	assert.Empty(t, results, "an empty mirror search is a successful no-result response")
	_, err = jdb.GetMovieInfoByURL(originServer.URL + "/v/MissingID")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrMirrorInvalidResponse)
	assert.Equal(t, int32(2), mirrorRequests.Load())
	assert.Zero(t, originRequests.Load())
}

func TestJavDBMirrorHitSkipsOriginAndCookieCloud(t *testing.T) {
	mirrorServer, mirrorRequests := newJavDBMirrorIntegrationServer(t)
	var originRequests atomic.Int32
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originRequests.Add(1)
		http.Error(w, "origin must not be called on mirror hit", http.StatusInternalServerError)
	}))
	t.Cleanup(originServer.Close)

	var cookieCloudRequests atomic.Int32
	cookieCloudServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookieCloudRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: cookieCloudLegacyFixture})
	}))
	t.Cleanup(cookieCloudServer.Close)

	config := envconfig.NewConfig()
	config.Set("mirror_base_url", mirrorServer.URL+"/api")
	config.Set("mirror_timeout", "1s")
	config.Set("cookiecloud_host", cookieCloudServer.URL)
	config.Set("cookiecloud_uuid", "test-uuid")
	config.Set("cookiecloud_password", "test-password")
	jdb := New()
	require.NoError(t, jdb.SetConfig(config))
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"
	jdb.cookieCloudHTTPClient = cookieCloudServer.Client()

	results, err := jdb.SearchMovie("ABP-123")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "MiXeDopaqueID", results[0].ID)
	assert.Equal(t, "JavDB", results[0].Provider)

	info, err := jdb.GetMovieInfoByURL(fmt.Sprintf("%s/v/MiXeDopaqueID", originServer.URL))
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "MiXeDopaqueID", info.ID)
	assert.Equal(t, "JavDB", info.Provider)

	assert.Zero(t, originRequests.Load())
	assert.Zero(t, cookieCloudRequests.Load())
	assert.GreaterOrEqual(t, mirrorRequests.Load(), int32(2), "search and direct detail should use mirror")
}

func TestJavDBMirrorFallbackOnEmptyMirrorSearch(t *testing.T) {
	var mirrorRequests atomic.Int32
	mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v2/search" {
			_, _ = w.Write([]byte(`{"success":1,"data":{"movies":[]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(mirrorServer.Close)

	var originQueries []string
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originQueries = append(originQueries, r.URL.Query().Get("q"))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!DOCTYPE html><html><body>
		<div class="movie-list"><div class="item">
			<a class="box" href="/v/nMZPM" title="Huge Tits Squirt During Anal">
				<div class="cover"><img src="https://images.example/nMZPM.jpg"></div>
				<div class="video-title"><strong>BigTitsRoundAsses.18.11.08</strong></div>
				<div class="meta">2018-11-08</div>
			</a>
		</div></div>
		</body></html>`)
	}))
	t.Cleanup(originServer.Close)

	config := envconfig.NewConfig()
	config.Set("mirror_base_url", mirrorServer.URL+"/api")
	config.Set("mirror_mode", mirrorModeFallback)
	config.Set("mirror_timeout", "1s")
	jdb := New()
	require.NoError(t, jdb.SetConfig(config))
	jdb.SetWesternSearchInterval(0)
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"

	results, err := jdb.SearchMovie("BigTitsRoundAsses.18.11.08")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "nMZPM", results[0].ID)
	assert.Equal(t, "BigTitsRoundAsses.18.11.08", results[0].Number)
	assert.Equal(t, int32(1), mirrorRequests.Load())
	assert.Equal(t, []string{"BigTitsRoundAsses.18.11.08"}, originQueries, "exact western hit on origin should not issue alternate query")
}

func TestJavDBMirrorFallbackWesternYearAlternateSearch(t *testing.T) {
	mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v2/search" {
			_, _ = w.Write([]byte(`{"success":1,"data":{"movies":[]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(mirrorServer.Close)

	var originQueries []string
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		originQueries = append(originQueries, q)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch q {
		case "Deeper.26.08.27":
			_, _ = fmt.Fprint(w, `<!DOCTYPE html><html><body>
			<div class="movie-list"><div class="item">
				<a class="box" href="/v/n5gB9" title="Wrong Year Scene">
					<div class="cover"><img src="https://images.example/n5gB9.jpg"></div>
					<div class="video-title"><strong>deeper.20.08.27</strong></div>
					<div class="meta">2020-08-27</div>
				</a>
			</div></div>
			</body></html>`)
		case "Deeper.2026.08.27":
			_, _ = fmt.Fprint(w, `<!DOCTYPE html><html><body>
			<div class="movie-list"><div class="item">
				<a class="box" href="/v/WwzOqg" title="More Games">
					<div class="cover"><img src="https://images.example/WwzOqg.jpg"></div>
					<div class="video-title"><strong>Deeper.2026.08.27</strong></div>
					<div class="meta">2026-08-27</div>
				</a>
			</div><div class="item">
				<a class="box" href="/v/KkpvJ6" title="Earlier Episode">
					<div class="cover"><img src="https://images.example/KkpvJ6.jpg"></div>
					<div class="video-title"><strong>Deeper.2026.08.20</strong></div>
					<div class="meta">2026-08-20</div>
				</a>
			</div></div>
			</body></html>`)
		default:
			_, _ = fmt.Fprint(w, `<!DOCTYPE html><html><body></body></html>`)
		}
	}))
	t.Cleanup(originServer.Close)

	config := envconfig.NewConfig()
	config.Set("mirror_base_url", mirrorServer.URL+"/api")
	config.Set("mirror_mode", mirrorModeFallback)
	config.Set("mirror_timeout", "1s")
	jdb := New()
	require.NoError(t, jdb.SetConfig(config))
	jdb.SetWesternSearchInterval(0)
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"

	results, err := jdb.SearchMovie("Deeper.26.08.27")
	require.NoError(t, err)
	require.Len(t, results, 3)
	assert.Equal(t, "WwzOqg", results[0].ID)
	assert.Equal(t, "Deeper.2026.08.27", results[0].Number)
	assert.Equal(t, []string{"Deeper.26.08.27", "Deeper.2026.08.27"}, originQueries)
}
