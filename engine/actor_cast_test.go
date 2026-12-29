package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/model"
	"github.com/metatube-community/metatube-sdk-go/provider/javdb"
)

func TestCastExactArrayElements(t *testing.T) {
	e, j, _, a := castEngine(t)
	const needle = `麗%_"神,木\名`
	for i, name := range []string{needle, "前" + needle, needle + "後", `麗Xa"神,木\名`} {
		m := *j.movies["D2kJRa"]
		m.ID = fmt.Sprint(i)
		m.Actors = []string{"他", name}
		require.NoError(t, e.db.Create(&m).Error)
		b := *a
		b.ID = m.ID
		b.Name = "actor" + m.ID
		b.Aliases = m.Actors
		require.NoError(t, e.db.Create(&b).Error)
	}
	var hits []model.MovieInfo
	require.NoError(t, e.moviesWithActor(t.Context(), needle).Find(&hits).Error)
	require.Len(t, hits, 1)
	require.Equal(t, "0", hits[0].ID)
	var actors []model.ActorInfo
	require.NoError(t, e.actorsWithNameOrAlias(t.Context(), needle).Find(&actors).Error)
	require.Len(t, actors, 1)
	require.Equal(t, "0", actors[0].ID)
	require.NoError(t, e.actorsWithNameOrAlias(t.Context(), a.Name).Find(&actors).Error)
	require.Len(t, actors, 1)
	require.Equal(t, a.ID, actors[0].ID)
}

func TestCastSixPairsAmongLegacyRows(t *testing.T) {
	e, j, f, a := castEngine(t)
	for i := range 33 {
		m := *j.movies["D2kJRa"]
		m.ID = fmt.Sprintf("legacy%d", i)
		m.Number = fmt.Sprintf("STARS-%d", 100+i)
		m.ActorRefs = nil
		require.NoError(t, e.db.Create(&m).Error)
		if i < 4 {
			m.Provider = "FANZA"
			m.ID = fmt.Sprintf("1stars00%d", 100+i)
			require.NoError(t, e.db.Create(&m).Error)
		}
	}
	for _, p := range []*castFixture{j, f} {
		for _, movie := range p.movies {
			m := *movie
			m.ActorRefs = nil
			m.Maker = "SODクリエイト"
			m.Label = "SODstar"
			require.NoError(t, e.db.Create(&m).Error)
		}
	}
	ctx := withCastProbes(t.Context())
	rows, err := e.fanzaEvidence(ctx, a, false)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "1076785", rows[0].RecordID)
	require.Contains(t, rows[0].Evidence, "STARS-778")
	require.Contains(t, rows[0].Evidence, "STARS-818")
	movies, err := e.castMovies(ctx, a)
	require.NoError(t, err)
	require.Len(t, movies, 2)
	require.Equal(t, 2, j.calls)
	require.Equal(t, 2, f.calls)
}

func TestCastBadFirstPairAndSharedProbeBudget(t *testing.T) {
	e, j, f, a := castEngine(t)
	for _, p := range []*castFixture{j, f} {
		for _, movie := range p.movies {
			m := *movie
			m.ActorRefs = nil
			require.NoError(t, e.db.Create(&m).Error)
		}
	}
	bad := *j.movies["D2kJRa"]
	bad.Number = "STARS-999"
	bad.ID = "invalid"
	bad.Label = "label"
	bad.ActorRefs = nil
	require.NoError(t, e.db.Create(&bad).Error)
	bad.Provider = "FANZA"
	bad.ID = "1stars00999"
	require.NoError(t, e.db.Create(&bad).Error)
	rows, err := e.fanzaEvidence(t.Context(), a, false)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, 3, j.calls)
	require.Equal(t, 2, f.calls)
}

func TestCastOnlyTwoStrongOriginals(t *testing.T) {
	e, j, _, a := castEngine(t)
	for i := range 10 {
		m := *j.movies["D2kJRa"]
		m.ID = fmt.Sprint(i)
		m.Number = fmt.Sprintf("STARS-%d", 200+i)
		m.ActorRefs = nil
		if i < 2 {
			m.Maker = "SOD Create"
			m.Label = "SODstar"
			fresh := m
			fresh.ActorRefs = j.movies["D2kJRa"].ActorRefs
			j.movies[m.ID] = &fresh
		}
		require.NoError(t, e.db.Create(&m).Error)
	}
	ctx := withCastProbes(t.Context())
	for range 3 {
		movies, err := e.castMovies(ctx, a)
		require.NoError(t, err)
		require.Len(t, movies, 2)
	}
	require.Equal(t, 2, j.calls)
}

func TestCastConcurrentClaimAndRetry(t *testing.T) {
	e, j, _, a := castEngine(t)
	fresh := j.movies["D2kJRa"]
	old := *fresh
	old.ActorRefs = nil
	require.NoError(t, e.db.Create(&old).Error)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		copy := old
		done <- e.backfillCast(&copy, func() (*model.MovieInfo, error) {
			close(started)
			<-release
			return fresh, nil
		})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("claim failed")
	}
	_, err := e.castMovies(context.Background(), a)
	close(release)
	require.Error(t, err)
	require.NoError(t, <-done)
	require.Zero(t, j.calls)
	require.NoError(t, e.backfillCast(&old, func() (*model.MovieInfo, error) { return nil, javdb.ErrSessionRateLimited }))
	require.Equal(t, fresh.ActorRefs, old.ActorRefs)
}

func TestCastExpiredClaimAndRateLimit(t *testing.T) {
	e, j, _, a := castEngine(t)
	old := *j.movies["D2kJRa"]
	old.ActorRefs = nil
	expired := time.Now().Add(-7 * time.Hour)
	old.CastCheckedAt = &expired
	require.NoError(t, e.db.Create(&old).Error)
	ctx := withCastProbes(t.Context())
	err := e.backfillCast(&old, func() (*model.MovieInfo, error) { return nil, javdb.ErrSessionRateLimited })
	require.ErrorIs(t, err, javdb.ErrSessionRateLimited)
	_, err = e.castMovies(ctx, a)
	require.Error(t, err)
	require.Zero(t, j.calls)
}
