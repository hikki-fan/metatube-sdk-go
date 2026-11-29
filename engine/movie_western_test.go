package engine

import (
	"io"
	"log"
	"net/url"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/language"
	"gorm.io/gorm/logger"

	"github.com/metatube-community/metatube-sdk-go/collection/maps"
	"github.com/metatube-community/metatube-sdk-go/database"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
)

type westernSearchTestProvider struct {
	name     string
	priority float64
	results  []*model.MovieSearchResult
}

func (p *westernSearchTestProvider) Name() string           { return p.name }
func (p *westernSearchTestProvider) Priority() float64      { return p.priority }
func (p *westernSearchTestProvider) SetPriority(v float64)  { p.priority = v }
func (p *westernSearchTestProvider) Language() language.Tag { return language.English }
func (p *westernSearchTestProvider) URL() *url.URL {
	u, _ := url.Parse("https://javdb.com/")
	return u
}
func (p *westernSearchTestProvider) NormalizeMovieID(id string) string { return strings.TrimSpace(id) }
func (p *westernSearchTestProvider) ParseMovieIDFromURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.HasPrefix(u.Path, "/v/") {
		return "", mt.ErrInvalidURL
	}
	return path.Base(u.Path), nil
}
func (p *westernSearchTestProvider) GetMovieInfoByID(string) (*model.MovieInfo, error) {
	return nil, mt.ErrInfoNotFound
}
func (p *westernSearchTestProvider) GetMovieInfoByURL(string) (*model.MovieInfo, error) {
	return nil, mt.ErrInfoNotFound
}
func (p *westernSearchTestProvider) NormalizeMovieKeyword(keyword string) string {
	return strings.TrimSpace(keyword)
}
func (p *westernSearchTestProvider) SearchMovie(string) ([]*model.MovieSearchResult, error) {
	return append([]*model.MovieSearchResult(nil), p.results...), nil
}

func newWesternTestEngine(t *testing.T, p mt.MovieProvider, movies ...*model.MovieInfo) *Engine {
	t.Helper()
	db, err := database.Open(&database.Config{
		DSN:                  ":memory:",
		DisableAutomaticPing: true,
		LogLevel:             logger.Silent,
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.MovieInfo{}))
	for _, movie := range movies {
		require.NoError(t, db.Create(movie).Error)
	}
	providers := maps.NewCaseInsensitiveMap[mt.MovieProvider]()
	providers.Set(p.Name(), p)
	return &Engine{
		db:             db,
		movieProviders: providers,
		logger:         log.New(io.Discard, "", 0),
	}
}

func TestSearchMovieAllRanksWesternYearEquivalentFirst(t *testing.T) {
	p := &westernSearchTestProvider{
		name:     "JavDB",
		priority: 1010,
		results: []*model.MovieSearchResult{
			{
				ID:       "n5gB9",
				Number:   "deeper.20.08.27",
				Title:    "Wrong Year Scene",
				Provider: "JavDB",
				Homepage: "https://javdb.com/v/n5gB9",
			},
			{
				ID:       "WwzOqg",
				Number:   "Deeper.2026.08.27",
				Title:    "More Games",
				Provider: "JavDB",
				Homepage: "https://javdb.com/v/WwzOqg",
			},
		},
	}
	e := newWesternTestEngine(t, p)

	results, err := e.SearchMovieAll("Deeper.26.08.27", false)
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, "WwzOqg", results[0].ID)
	assert.Equal(t, "Deeper.2026.08.27", results[0].Number)
}

func TestSearchMovieFromDBMatchesWesternYearAlternate(t *testing.T) {
	p := &westernSearchTestProvider{
		name:     "JavDB",
		priority: 1010,
	}
	stored4Digit := &model.MovieInfo{
		ID:       "WwzOqg",
		Number:   "Deeper.2026.08.27",
		Title:    "More Games",
		Provider: "JavDB",
		Homepage: "https://javdb.com/v/WwzOqg",
		CoverURL: "https://images.example/WwzOqg.jpg",
	}
	stored2Digit := &model.MovieInfo{
		ID:       "nMZPM",
		Number:   "BigTitsRoundAsses.18.11.08",
		Title:    "Huge Tits Squirt During Anal",
		Provider: "JavDB",
		Homepage: "https://javdb.com/v/nMZPM",
		CoverURL: "https://images.example/nMZPM.jpg",
	}
	e := newWesternTestEngine(t, p, stored4Digit, stored2Digit)

	results, err := e.SearchMovie("Deeper.26.08.27", "JavDB", true)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "WwzOqg", results[0].ID)

	resultsAll, err := e.SearchMovieAll("BigTitsRoundAsses.2018.11.08", true)
	require.NoError(t, err)
	require.Len(t, resultsAll, 1)
	assert.Equal(t, "nMZPM", resultsAll[0].ID)
}
