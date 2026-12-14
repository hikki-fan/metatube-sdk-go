package engine

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/language"

	"github.com/metatube-community/metatube-sdk-go/collection/maps"
	"github.com/metatube-community/metatube-sdk-go/database"
	"github.com/metatube-community/metatube-sdk-go/engine/providerid"
	"github.com/metatube-community/metatube-sdk-go/internal/envconfig"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/javdb"
)

const (
	engineTestRefreshToken  = "refresh-token-0123456789abcdef0123456789"
	engineTestCallbackToken = "callback-token-fedcba9876543210fedcba987"
)

func openTestEngineDB(t *testing.T) *Engine {
	t.Helper()
	db, err := database.Open(&database.Config{
		DSN:                  "",
		DisableAutomaticPing: true,
	})
	require.NoError(t, err)
	app := New(db)
	t.Cleanup(app.Close)
	return app
}

func newTestEngineWithOptions(t *testing.T, opts ...Option) *Engine {
	t.Helper()
	db, err := database.Open(&database.Config{
		DSN:                  "",
		DisableAutomaticPing: true,
	})
	require.NoError(t, err)
	app := New(db, opts...)
	t.Cleanup(app.Close)
	return app
}

func TestEngine_JavDBSessionRecoveryLifecycle(t *testing.T) {
	t.Run("disabled_by_default", func(t *testing.T) {
		app := openTestEngineDB(t)
		assert.Equal(t, JavDBSessionRecoveryDisabled, app.JavDBSessionRecoveryStatus())
		require.NotNil(t, app.JavDBSessionCoordinator())
		assert.False(t, app.JavDBSessionCoordinator().Enabled())
	})

	t.Run("enabled_and_binds_movie_and_actor", func(t *testing.T) {
		ccCfg := envconfig.NewConfig()
		ccCfg.Set("cookiecloud_host", "http://127.0.0.1:8088")
		ccCfg.Set("cookiecloud_uuid", "shared-uuid")
		ccCfg.Set("cookiecloud_password", "shared-pass")

		app := newTestEngineWithOptions(t,
			WithMovieProviderConfig(javdb.Name, ccCfg),
			WithActorProviderConfig(javdb.ActorProviderName, ccCfg),
			WithJavDBSessionRecovery(javdb.SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://192.168.50.100:7070",
				AutoFilmRefreshToken: engineTestRefreshToken,
				CallbackToken:        engineTestCallbackToken,
				RecoveryWait:         60 * time.Second,
				RecoveryBudget:       80 * time.Second,
			}),
		)
		assert.Equal(t, JavDBSessionRecoveryEnabled, app.JavDBSessionRecoveryStatus())
		coord := app.JavDBSessionCoordinator()
		require.NotNil(t, coord)
		assert.True(t, coord.Enabled())
		assert.True(t, coord.VerifyCallbackToken(engineTestCallbackToken))
		assert.False(t, coord.VerifyCallbackToken(engineTestRefreshToken))
		assert.Equal(t, 60*time.Second, coord.RecoveryWait())
		assert.Equal(t, 80*time.Second, coord.RecoveryBudget())
	})

	t.Run("invalid_config_degrades_without_fatal", func(t *testing.T) {
		app := newTestEngineWithOptions(t,
			WithJavDBSessionRecovery(javdb.SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://192.168.50.100:7070",
				AutoFilmRefreshToken: engineTestRefreshToken,
				CallbackToken:        engineTestRefreshToken, // 相同令牌 -> 非法
			}),
		)
		assert.Equal(t, JavDBSessionRecoveryConfigError, app.JavDBSessionRecoveryStatus())
		if coord := app.JavDBSessionCoordinator(); coord != nil {
			assert.False(t, coord.Enabled())
		}
	})

	t.Run("pre_parsed_config_error_degrades_without_fatal", func(t *testing.T) {
		app := newTestEngineWithOptions(t,
			WithJavDBSessionRecoveryConfigError(envconfig.ErrJavDBSessionConfigInvalid),
		)
		assert.Equal(t, JavDBSessionRecoveryConfigError, app.JavDBSessionRecoveryStatus())
		if coord := app.JavDBSessionCoordinator(); coord != nil {
			assert.False(t, coord.Enabled())
		}
	})

	t.Run("binding_conflict_degrades_without_fatal", func(t *testing.T) {
		movieCfg := envconfig.NewConfig()
		movieCfg.Set("cookiecloud_host", "http://127.0.0.1:8088")
		movieCfg.Set("cookiecloud_uuid", "movie-uuid")
		movieCfg.Set("cookiecloud_password", "shared-pass")

		actorCfg := envconfig.NewConfig()
		actorCfg.Set("cookiecloud_host", "http://127.0.0.1:8088")
		actorCfg.Set("cookiecloud_uuid", "different-actor-uuid")
		actorCfg.Set("cookiecloud_password", "shared-pass")

		app := newTestEngineWithOptions(t,
			WithMovieProviderConfig(javdb.Name, movieCfg),
			WithActorProviderConfig(javdb.ActorProviderName, actorCfg),
			WithJavDBSessionRecovery(javdb.SessionRecoveryConfig{
				AutoFilmBaseURL:      "http://192.168.50.100:7070",
				AutoFilmRefreshToken: engineTestRefreshToken,
				CallbackToken:        engineTestCallbackToken,
			}),
		)
		assert.Equal(t, JavDBSessionRecoveryConfigError, app.JavDBSessionRecoveryStatus())
		assert.Nil(t, app.JavDBSessionCoordinator())
	})
}

type ctxCapturingActorProvider struct {
	name      string
	deadlines []time.Time
	keywords  []string
	errOnCall map[int]error
	results   []*model.ActorSearchResult
}

func (p *ctxCapturingActorProvider) Name() string           { return p.name }
func (p *ctxCapturingActorProvider) Priority() float64      { return 1000 }
func (p *ctxCapturingActorProvider) SetPriority(float64)    {}
func (p *ctxCapturingActorProvider) Language() language.Tag { return language.Japanese }
func (p *ctxCapturingActorProvider) URL() *url.URL {
	u, _ := url.Parse("https://javdb.com/")
	return u
}
func (p *ctxCapturingActorProvider) NormalizeActorID(id string) string { return id }
func (p *ctxCapturingActorProvider) ParseActorIDFromURL(rawURL string) (string, error) {
	return "EvkJ", nil
}
func (p *ctxCapturingActorProvider) GetActorInfoByID(id string) (*model.ActorInfo, error) {
	return nil, errors.New("unexpected non-context call")
}
func (p *ctxCapturingActorProvider) GetActorInfoByURL(rawURL string) (*model.ActorInfo, error) {
	return nil, errors.New("unexpected non-context call")
}
func (p *ctxCapturingActorProvider) GetActorInfoByIDContext(ctx context.Context, id string) (*model.ActorInfo, error) {
	return nil, ctx.Err()
}
func (p *ctxCapturingActorProvider) GetActorInfoByURLContext(ctx context.Context, rawURL string) (*model.ActorInfo, error) {
	return nil, ctx.Err()
}
func (p *ctxCapturingActorProvider) SearchActor(keyword string) ([]*model.ActorSearchResult, error) {
	return nil, errors.New("unexpected non-context call")
}
func (p *ctxCapturingActorProvider) SearchActorContext(ctx context.Context, keyword string) ([]*model.ActorSearchResult, error) {
	idx := len(p.keywords)
	p.keywords = append(p.keywords, keyword)
	if dl, ok := ctx.Deadline(); ok {
		p.deadlines = append(p.deadlines, dl)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err, ok := p.errOnCall[idx]; ok {
		return nil, err
	}
	return p.results, nil
}

func TestEngine_ActorMultiKeywordSearchSharesBudgetAndStopsOnRecoveryFailure(t *testing.T) {
	t.Run("shared_budget_deadline_across_keywords", func(t *testing.T) {
		stub := &ctxCapturingActorProvider{
			name:    javDBActorProviderName,
			results: []*model.ActorSearchResult{},
		}
		e := &Engine{
			javdbSessionConfig: javdb.SessionRecoveryConfig{RecoveryBudget: 30 * time.Second},
		}
		_, err := e.searchActorContext(context.Background(), "演员甲,演员乙,演员丙", stub, false)
		require.ErrorIs(t, err, mt.ErrInfoNotFound)
		require.Len(t, stub.keywords, 3)
		require.Len(t, stub.deadlines, 3)
		// 同一轮多关键词搜索必须共享完全一致的 deadline。
		assert.Equal(t, stub.deadlines[0], stub.deadlines[1])
		assert.Equal(t, stub.deadlines[0], stub.deadlines[2])
	})

	t.Run("stops_remaining_keywords_on_session_recovery_failure", func(t *testing.T) {
		stub := &ctxCapturingActorProvider{
			name: javDBActorProviderName,
			errOnCall: map[int]error{
				0: javdb.ErrLoginRequired,
			},
		}
		e := &Engine{}
		_, err := e.searchActorContext(context.Background(), "演员甲,演员乙,演员丙", stub, false)
		require.Error(t, err)
		assert.Equal(t, []string{"演员甲"}, stub.keywords, "会话恢复失败后不得继续请求剩余关键词")
	})
}

func TestEngine_ActorEnrichmentStopsOnRecoveryFailureAndPreservesPrimaryData(t *testing.T) {
	stub := &ctxCapturingActorProvider{
		name: javDBActorProviderName,
		errOnCall: map[int]error{
			0: javdb.ErrSessionCooldown,
		},
	}

	e := &Engine{
		actorProviders:          maps.NewCaseInsensitiveMap[mt.ActorProvider](),
		actorEnrichmentAttempts: make(map[string]time.Time),
	}
	e.actorProviders.Set(javDBActorProviderName, stub)

	primary := &model.ActorInfo{
		ID:           "8301",
		Name:         "主演员名",
		Provider:     avLeagueActorProviderName,
		Homepage:     "https://www.av-league.com/actress/8301.html",
		Aliases:      []string{"别名一", "别名二", "别名三"},
		Images:       []string{"https://primary.example/a.jpg"},
		Measurements: "B:84 / W:58 / H:88",
	}

	changed := e.enrichActorInfoContext(context.Background(), primary, true)
	assert.False(t, changed)
	assert.Equal(t, []string{"主演员名"}, stub.keywords, "恢复失败后应停止本轮可选补全")
	// 已有主数据完整保留。
	assert.Equal(t, "主演员名", primary.Name)
	assert.Equal(t, avLeagueActorProviderName, primary.Provider)
	assert.Equal(t, []string{"别名一", "别名二", "别名三"}, []string(primary.Aliases))
	assert.Equal(t, []string{"https://primary.example/a.jpg"}, []string(primary.Images))
	assert.Equal(t, "B:84 / W:58 / H:88", primary.Measurements)
}

func TestEngine_ContextPropagationToMovieAndActorProviders(t *testing.T) {
	app := openTestEngineDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := app.GetMovieInfoByProviderIDContext(ctx, providerid.ProviderID{
		Provider: javdb.Name,
		ID:       "TestID",
	}, false)
	require.ErrorIs(t, err, context.Canceled)

	_, err = app.SearchMovieContext(ctx, "ABP-123", javdb.Name, false)
	require.ErrorIs(t, err, context.Canceled)

	_, err = app.GetActorInfoByProviderIDContext(ctx, providerid.ProviderID{
		Provider: javdb.ActorProviderName,
		ID:       "EvkJ",
	}, false)
	require.ErrorIs(t, err, context.Canceled)

	_, err = app.SearchActorContext(ctx, "河北彩花", javdb.ActorProviderName, false)
	require.ErrorIs(t, err, context.Canceled)
}
