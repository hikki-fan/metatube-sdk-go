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
	assert.False(t, jdb.mirrorEnabled)
	assert.False(t, NewActor().shouldUseMirror(actorSearchURL))
	assert.Equal(t, defaultMirrorBaseURL, jdb.mirrorBaseURL)
	assert.Equal(t, 8*time.Second, jdb.mirrorTimeout)
	assert.Equal(t, mirrorModeOnly, jdb.mirrorMode)
	assert.False(t, jdb.shouldUseMirror("http://127.0.0.1:12345/v/Fixture"))
	assert.False(t, jdb.shouldUseMirror("https://javdb.com/v/Fixture"))
	assert.False(t, jdb.shouldUseMirror(jdb.searchURL))

	server, _ := newJavDBMirrorIntegrationServer(t)
	config := envconfig.NewConfig()
	config.Set("mirror_enabled", "true")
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
	config.Set("mirror_enabled", "true")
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
	config.Set("mirror_enabled", "true")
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
	var mirrorQueries []string
	mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v2/search" {
			mirrorQueries = append(mirrorQueries, r.URL.Query().Get("q"))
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
	config.Set("mirror_enabled", "true")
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
	assert.Equal(t, []string{"BIGTITSROUNDASSES.18.11.08", "BIGTITSROUNDASSES.2018.11.08"}, mirrorQueries, "欧美番号在镜像两位年无结果时应先尝试四位年补查，再回退原站")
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
	config.Set("mirror_enabled", "true")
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

func TestJavDBMirrorWesternYearFallbackResolvesWithoutOrigin(t *testing.T) {
	for _, mode := range []string{mirrorModeOnly, mirrorModeFallback} {
		t.Run(mode, func(t *testing.T) {
			var mirrorQueries []string
			mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v2/search":
					q := r.URL.Query().Get("q")
					mirrorQueries = append(mirrorQueries, q)
					switch q {
					case "WIFEY.26.11.28":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"success": 1,
							"data":    map[string]any{"movies": []any{}},
						})
					case "WIFEY.2026.11.28":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"success": 1,
							"data": map[string]any{"movies": []map[string]any{
								mirrorTestMovie("bK3RAA", "Wifey.25.12.13", 2),
								mirrorTestMovie("J0qg62", "Wifey.2026.11.28", 2),
							}},
						})
					case "TUSHY.26.11.29":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"success": 1,
							"data": map[string]any{"movies": []map[string]any{
								mirrorTestMovie("8wXyd", "tushy.20.11.29", 2),
							}},
						})
					case "TUSHY.2026.11.29":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"success": 1,
							"data": map[string]any{"movies": []map[string]any{
								mirrorTestMovie("8wXyd", "tushy.20.11.29", 2),
								mirrorTestMovie("yxAR0g", "Tushy.2026.11.29", 2),
							}},
						})
					default:
						http.NotFound(w, r)
					}
				case "/api/v4/movies/J0qg62":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": 1,
						"data":    map[string]any{"movie": mirrorTestMovie("J0qg62", "Wifey.2026.11.28", 2)},
					})
				case "/api/v4/movies/yxAR0g":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": 1,
						"data":    map[string]any{"movie": mirrorTestMovie("yxAR0g", "Tushy.2026.11.29", 2)},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(mirrorServer.Close)

			var originRequests atomic.Int32
			originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				originRequests.Add(1)
				http.Error(w, "origin must not be called when mirror alternate query hits", http.StatusInternalServerError)
			}))
			t.Cleanup(originServer.Close)

			config := envconfig.NewConfig()
			config.Set("mirror_enabled", "true")
			config.Set("mirror_base_url", mirrorServer.URL+"/api")
			config.Set("mirror_mode", mode)
			config.Set("mirror_timeout", "1s")
			jdb := New()
			require.NoError(t, jdb.SetConfig(config))
			jdb.searchURL = originServer.URL + "/search?f=all&q=%s"

			wifeyResults, err := jdb.SearchMovie("Wifey.26.11.28")
			require.NoError(t, err)
			require.Len(t, wifeyResults, 1)
			assert.Equal(t, "J0qg62", wifeyResults[0].ID)
			assert.Equal(t, "Wifey.2026.11.28", wifeyResults[0].Number)

			tushyResults, err := jdb.SearchMovie("Tushy.26.11.29")
			require.NoError(t, err)
			require.Len(t, tushyResults, 1)
			assert.Equal(t, "yxAR0g", tushyResults[0].ID)
			assert.Equal(t, "Tushy.2026.11.29", tushyResults[0].Number)

			assert.Zero(t, originRequests.Load(), "镜像内 YYYY 补查命中后不应回退原站")
			assert.Equal(t, []string{
				"WIFEY.26.11.28",
				"WIFEY.2026.11.28",
				"TUSHY.26.11.29",
				"TUSHY.2026.11.29",
			}, mirrorQueries)
		})
	}
}

func TestJavDBOriginFallbackRanksWesternEquivalentFirst(t *testing.T) {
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
		originQueries = append(originQueries, r.URL.Query().Get("q"))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!DOCTYPE html><html><body>
		<div class="movie-list"><div class="item">
			<a class="box" href="/v/bK3RAA" title="Other Date Wifey Scene">
				<div class="cover"><img src="https://images.example/bK3RAA.jpg"></div>
				<div class="video-title"><strong>Wifey.25.12.13</strong></div>
				<div class="meta">2025-12-13</div>
			</a>
		</div><div class="item">
			<a class="box" href="/v/J0qg62" title="Mathema-Kitten and Nathaniel">
				<div class="cover"><img src="https://images.example/J0qg62.jpg"></div>
				<div class="video-title"><strong>Wifey.2026.11.28</strong></div>
				<div class="meta">2026-11-28</div>
			</a>
		</div></div>
		</body></html>`)
	}))
	t.Cleanup(originServer.Close)

	config := envconfig.NewConfig()
	config.Set("mirror_enabled", "true")
	config.Set("mirror_base_url", mirrorServer.URL+"/api")
	config.Set("mirror_mode", mirrorModeFallback)
	config.Set("mirror_timeout", "1s")
	jdb := New()
	require.NoError(t, jdb.SetConfig(config))
	jdb.SetWesternSearchInterval(0)
	jdb.searchURL = originServer.URL + "/search?f=all&q=%s"

	results, err := jdb.SearchMovie("Wifey.26.11.28")
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, "J0qg62", results[0].ID, "原站首次返回包含等价四位年份条目时必须置顶，不能让 bK3RAA 排首位")
	assert.Equal(t, "Wifey.2026.11.28", results[0].Number)
	assert.Equal(t, []string{"Wifey.26.11.28"}, originQueries, "原站首次已命中等价条目时不应发第二次原站补查")
}
