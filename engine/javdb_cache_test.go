package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/metatube-community/metatube-sdk-go/engine/dbengine"
	"github.com/metatube-community/metatube-sdk-go/engine/providerid"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
)

type javDBCacheProvider struct{ westernSearchTestProvider }

func (provider *javDBCacheProvider) NormalizeMovieKeyword(keyword string) string {
	return strings.ToUpper(strings.TrimSpace(keyword))
}

func cacheMovie(id, number string) *model.MovieInfo {
	return &model.MovieInfo{
		Provider: "JavDB", ID: id, Number: number, Title: "Test " + number,
		Homepage: "https://javdb.com/v/" + id,
		CoverURL: "https://images.example/" + id + ".jpg",
	}
}

func TestJavDBCacheMissAndCoexistingIDs(test *testing.T) {
	provider := &westernSearchTestProvider{name: "JavDB"}
	first, second := cacheMovie("Q7xZa", "ABC-101"), cacheMovie("q7xZa", "ABC-102")
	engine := newWesternTestEngine(test, provider, first)
	fetched, err := engine.getMovieInfoWithCallback(test.Context(), provider, second.ID, true, func() (*model.MovieInfo, error) {
		return second, nil
	})
	require.NoError(test, err)
	require.Equal(test, second.ID, fetched.ID)

	store := dbengine.New(engine.db)
	for _, movie := range []*model.MovieInfo{first, second} {
		pid := providerid.ProviderID{Provider: "javdb", ID: movie.ID}
		url, info, err := engine.getPreferredMovieImageURLAndInfo(pid, false)
		require.NoError(test, err)
		require.Equal(test, movie.CoverURL, url)
		require.Equal(test, movie.Number, info.Number)
		info, err = engine.getMovieInfoByProviderURL(provider, movie.Homepage, true)
		require.NoError(test, err)
		require.Equal(test, movie.ID, info.ID)
		info, err = store.GetMovieInfo(pid)
		require.NoError(test, err)
		require.Equal(test, movie.ID, info.ID)
	}
}

func TestJavDBCacheSearch(test *testing.T) {
	provider := &javDBCacheProvider{westernSearchTestProvider{name: "JavDB", priority: 1}}
	first, second := cacheMovie("Q7xZa", "ABC-101"), cacheMovie("q7xZa", "ABC-102")
	engine := newWesternTestEngine(test, provider, first, second)
	store := dbengine.New(engine.db)
	for _, query := range []string{"q7xZa", "abc-102"} {
		results, err := engine.SearchMovie(query, "JavDB", true)
		require.NoError(test, err)
		require.Len(test, results, 1)
		require.Equal(test, second.ID, results[0].ID)
		results, err = engine.SearchMovieAll(query, true)
		require.NoError(test, err)
		require.Len(test, results, 1)
		require.Equal(test, second.ID, results[0].ID)
		results, err = store.SearchMovie(query, dbengine.MovieSearchOptions{})
		require.NoError(test, err)
		require.Len(test, results, 1)
		require.Equal(test, second.ID, results[0].ID)
	}
	results, err := engine.SearchMovie("Q7XZA", "javdb", true)
	require.NoError(test, err)
	require.Empty(test, results)
}

func TestJavDBRefreshCannotRebindOrLoseCachedMovie(t *testing.T) {
	p := &westernSearchTestProvider{name: "JavDB"}
	original := cacheMovie("Case1", "ABC-101")
	e := newWesternTestEngine(t, p, original)
	for _, bad := range []*model.MovieInfo{nil, cacheMovie("case1", "ABC-102")} {
		info, err := e.getMovieInfoWithCallback(t.Context(), p, original.ID, false, func() (*model.MovieInfo, error) {
			if bad == nil {
				return nil, mt.ErrIncompleteMetadata
			}
			return bad, nil
		})
		require.NoError(t, err)
		require.Equal(t, original.ID, info.ID)
		require.Equal(t, original.Number, info.Number)
	}
	_, err := e.getMovieInfoFromDB(p, "case1")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

type javDBCacheActor struct{ mt.ActorProvider }

func (javDBCacheActor) Name() string { return javDBActorProviderName }

func TestJavDBCacheReviewsAndActors(test *testing.T) {
	provider := &westernSearchTestProvider{name: "JavDB"}
	engine := newWesternTestEngine(test, provider)
	store := dbengine.New(engine.db)
	require.NoError(test, store.AutoMigrate())
	require.NoError(test, engine.db.Create(&model.MovieReviewInfo{Provider: "JavDB", ID: "Ax9f"}).Error)
	require.NoError(test, engine.db.Create(&model.ActorInfo{Provider: javDBActorProviderName, ID: "Ax9f"}).Error)
	_, err := engine.getMovieReviewsFromDB(provider, "ax9f")
	require.ErrorIs(test, err, gorm.ErrRecordNotFound)
	_, err = store.GetMovieReviewInfo(providerid.MustParse("javdb:ax9f"))
	require.ErrorIs(test, err, gorm.ErrRecordNotFound)
	_, err = engine.getActorInfoFromDB(javDBCacheActor{}, "ax9f")
	require.ErrorIs(test, err, gorm.ErrRecordNotFound)
	_, err = store.GetActorInfo(providerid.MustParse("javdbactor:ax9f"))
	require.ErrorIs(test, err, gorm.ErrRecordNotFound)
}

func TestOtherProviderCacheStillIgnoresIDCase(test *testing.T) {
	provider := &westernSearchTestProvider{name: "FANZA"}
	movie := cacheMovie("q7xZ9", "ABC-101")
	movie.Provider = provider.Name()
	engine := newWesternTestEngine(test, provider, movie)
	pid := providerid.MustParse("fanza:Q7XZ9")
	info, err := engine.GetMovieInfoByProviderID(pid, true)
	require.NoError(test, err)
	require.Equal(test, movie.ID, info.ID)
	info, err = dbengine.New(engine.db).GetMovieInfo(pid)
	require.NoError(test, err)
	require.Equal(test, movie.ID, info.ID)
	results, err := engine.SearchMovieAll(pid.ID, true)
	require.NoError(test, err)
	require.Len(test, results, 1)
	require.Equal(test, movie.ID, results[0].ID)
}
