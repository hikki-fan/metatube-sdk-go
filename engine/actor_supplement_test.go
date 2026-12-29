package engine

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/collection/maps"
	"github.com/metatube-community/metatube-sdk-go/engine/providerid"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
)

type castFixture struct {
	westernSearchTestProvider
	movies map[string]*model.MovieInfo
	calls  int
}

func (p *castFixture) GetMovieInfoByID(id string) (*model.MovieInfo, error) {
	p.calls++
	if m := p.movies[id]; m != nil {
		return m, nil
	}
	return nil, mt.ErrInfoNotFound
}

func castEngine(t *testing.T) (*Engine, *castFixture, *castFixture, *model.ActorInfo) {
	t.Helper()
	j := &castFixture{westernSearchTestProvider: westernSearchTestProvider{name: "JavDB"}, movies: map[string]*model.MovieInfo{}}
	f := &castFixture{westernSearchTestProvider: westernSearchTestProvider{name: "FANZA"}, movies: map[string]*model.MovieInfo{}}
	a := &model.ActorInfo{Provider: "JavDBActor", ID: "65v5Q", Name: "神木麗", Homepage: "native", Images: []string{"original"}, Summary: "native"}
	for _, work := range []struct{ n, jid, fid string }{{"STARS-778", "D2kJRa", "1stars00778"}, {"STARS-818", "1B9nVY", "1stars00818"}} {
		for _, p := range []*castFixture{j, f} {
			id, provider, actorID := work.jid, a.Provider, a.ID
			if p == f {
				id, provider, actorID = work.fid, "FANZA", "1076785"
			}
			m := &model.MovieInfo{Provider: p.Name(), ID: id, Number: work.n, Title: work.n, Homepage: "fixture", CoverURL: "cover", Actors: []string{a.Name}, ActorRefs: []model.ActorRef{{Name: a.Name, ID: actorID, Provider: provider, ImageURL: "photo"}}}
			p.movies[id] = m
			p.results = append(p.results, m.ToSearchResult())
		}
	}
	e := newWesternTestEngine(t, j)
	db, err := e.db.DB()
	require.NoError(t, err)
	db.SetMaxOpenConns(1) // each connection would have its own :memory: database
	e.movieProviders.Set("FANZA", f)
	e.actorProviders = maps.NewCaseInsensitiveMap[mt.ActorProvider]()
	e.actorProviders.Set(a.Provider, &ctxCapturingActorProvider{name: a.Provider})
	require.NoError(t, e.DBAutoMigrate(true))
	require.NoError(t, e.db.Create(a).Error)
	return e, j, f, a
}

func TestCastFreshDiscoveryAndSourceRevocation(t *testing.T) {
	e, j, f, a := castEngine(t)
	ctx := context.Background()
	got := e.actorResponse(ctx, a, "")
	require.Equal(t, []string{"original", "photo"}, []string(got.Images))
	require.Equal(t, 2, j.calls)
	require.Equal(t, 2, f.calls)
	var row model.ActorSupplement
	require.NoError(t, e.db.Where("source = ?", "FANZA").First(&row).Error)
	require.Equal(t, "1076785", row.RecordID)
	require.Contains(t, row.Evidence, "STARS-778")
	require.Contains(t, row.Evidence, "STARS-818")
	require.Equal(t, "verified", row.Status)
	require.True(t, row.ExpiresAt.After(row.FetchedAt))
	got = e.actorResponse(ctx, a, "")
	require.Len(t, got.Images, 2)
	require.Equal(t, 2, f.calls)
	other := *a
	other.ID = "65v5q"
	require.Len(t, e.actorResponse(ctx, &other, "").Images, 1)

	f.movies["1stars00818"].ActorRefs[0].ID = "other"
	got, err := e.RefreshActorSupplement(ctx, providerid.ProviderID{Provider: a.Provider, ID: a.ID}, "FANZA")
	require.NoError(t, err)
	require.Len(t, got.Images, 1)
	require.Greater(t, f.calls, 2)
}

func TestCastLegacyCache(t *testing.T) {
	e, j, f, a := castEngine(t)
	for _, p := range []*castFixture{j, f} {
		for _, m := range p.movies {
			old := *m
			old.ActorRefs = nil
			old.Title = "preserved"
			require.NoError(t, e.db.Create(&old).Error)
		}
	}
	got := e.actorResponse(context.Background(), a, "")
	require.Len(t, got.Images, 2)
	require.Equal(t, 2, j.calls)
	require.Equal(t, 2, f.calls)
	for _, p := range []*castFixture{j, f} {
		for id := range p.movies {
			m, err := e.getMovieInfoFromDB(p, id)
			require.NoError(t, err)
			require.Len(t, m.ActorRefs, 1)
			require.Equal(t, "preserved", m.Title)
		}
	}
}

func TestCastRejectsWeakEvidence(t *testing.T) {
	for name, mutate := range map[string]func(*castFixture, *castFixture){
		"same name different ID": func(j, f *castFixture) { j.movies["D2kJRa"].ActorRefs[0].ID = "65v5q" },
		"duplicate":              func(j, f *castFixture) { j.movies["D2kJRa"].Number = "STARS-818" },
		"reissue":                func(j, f *castFixture) { f.movies["1stars00778"].Title = "復刻版" },
		"group":                  func(j, f *castFixture) { j.movies["D2kJRa"].Actors = append(j.movies["D2kJRa"].Actors, "other") },
		"ambiguous": func(j, f *castFixture) {
			f.results = append(f.results, &model.MovieSearchResult{Provider: "FANZA", ID: "2stars00778", Number: "STARS-778"})
		},
		"one work": func(j, f *castFixture) { j.results = j.results[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			e, j, f, a := castEngine(t)
			mutate(j, f)
			require.Len(t, e.actorResponse(context.Background(), a, "").Images, 1)
		})
	}
}

type officialFixture struct {
	calls int
	err   error
}

func (*officialFixture) Name() string { return "official" }
func (p *officialFixture) Lookup(_ context.Context, _ model.ActorInfo, _ []model.MovieInfo) ([]model.ActorSupplement, error) {
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	return []model.ActorSupplement{{RecordID: "page", Evidence: "verified homepage", Fields: model.ActorInfo{Name: "alias", Summary: "external", Height: 168, Images: []string{"photo", "portrait"}}}}, nil
}

func TestSupplementPreservesNativeAndBacksOff(t *testing.T) {
	e, _, _, a := castEngine(t)
	p := new(officialFixture)
	WithActorSupplementSource(p)(e)
	WithActorImageFilter(func(ctx context.Context, imgs []model.ActorImage, refresh string) ([]model.ActorImage, error) {
		if len(imgs) != 3 {
			return nil, errors.New("unexpected image count")
		}
		return imgs[1:], nil
	})(e)
	ctx := context.Background()
	got, err := e.GetActorInfoByProviderIDContext(ctx, providerid.ProviderID{Provider: a.Provider, ID: a.ID}, true)
	require.NoError(t, err)
	require.Equal(t, "native", got.Summary)
	require.Equal(t, 168, got.Height)
	require.Equal(t, "official", got.ImageSources[1].Source)
	native, err := e.getActorInfoFromDB(e.MustGetActorProviderByName(a.Provider), a.ID)
	require.NoError(t, err)
	require.Zero(t, native.Height)
	require.Empty(t, native.Aliases)
	require.Len(t, native.Images, 1)
	p.err = errors.New("unavailable")
	require.Equal(t, 168, e.actorResponse(ctx, native, p.Name()).Height)
	require.Equal(t, 168, e.actorResponse(ctx, native, "").Height)
	require.Equal(t, 2, p.calls)
	var row model.ActorSupplement
	require.NoError(t, e.db.Where("source = ?", p.Name()).First(&row).Error)
	require.True(t, row.RetryAt.After(time.Now()))
	require.Equal(t, "unavailable", row.Status)
}

func TestSupplementCoalescesAndHonorsCancellation(t *testing.T) {
	e, _, _, a := castEngine(t)
	db, err := e.db.DB()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	var calls atomic.Int32
	started := make(chan struct{})
	unblock := make(chan struct{})
	lookup := func(ctx context.Context, _ string) ([]model.ActorSupplement, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-unblock:
			return []model.ActorSupplement{{RecordID: "fixture", Evidence: "verified"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	first := make(chan []model.ActorSupplement, 1)
	go func() { first <- e.loadSupplements(context.Background(), a, "test", false, lookup) }()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	require.Empty(t, e.loadSupplements(ctx, a, "test", false, lookup))
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	close(unblock)
	require.Len(t, <-first, 1)
	require.Len(t, e.loadSupplements(context.Background(), a, "test", false, lookup), 1)
	require.Equal(t, int32(1), calls.Load())
}

func TestCastFailureKeepsCacheAndLimitsRetries(t *testing.T) {
	e, j, _, a := castEngine(t)
	old := *j.movies["D2kJRa"]
	old.ActorRefs = nil
	delete(j.movies, old.ID)
	require.NoError(t, e.db.Create(&old).Error)
	for range 2 {
		movie, err := e.getMovieInfoByProviderID(j, old.ID, true)
		require.NoError(t, err)
		require.Equal(t, old.Title, movie.Title)
		require.Empty(t, movie.ActorRefs)
	}
	require.Equal(t, 1, j.calls)
	a.Aliases = []string{"shared"}
	require.False(t, corroboratedNames(a, &model.ActorSearchResult{Name: a.Name}))
	require.True(t, corroboratedNames(a, &model.ActorSearchResult{Name: a.Name, Aliases: []string{"shared"}}))
}

func TestSupplementUnregisteredAndSourceOptOut(t *testing.T) {
	e, _, _, a := castEngine(t)
	e.movieProviders = nil
	source := new(officialFixture)
	WithActorSupplementSource(source)(e)
	require.Equal(t, 168, e.actorResponse(context.Background(), a, "").Height)
	WithoutActorSupplement(source.Name())(e)
	require.Zero(t, e.actorResponse(context.Background(), a, "").Height)
	_, err := e.RefreshActorSupplement(context.Background(), providerid.ProviderID{Provider: a.Provider, ID: a.ID}, source.Name())
	require.ErrorIs(t, err, mt.ErrInvalidID)
}

type friendsFixture struct {
	ctxCapturingActorProvider
	names []string
}

func (p *friendsFixture) GetActorInfoByID(name string) (*model.ActorInfo, error) {
	p.names = append(p.names, name)
	return &model.ActorInfo{Provider: p.Name(), Name: name, ID: name, Images: []string{"photo/" + name}}, nil
}

func TestSupplementAliasAndNamesake(t *testing.T) {
	e, _, _, a := castEngine(t)
	e.movieProviders = nil
	p := new(friendsFixture)
	p.name = "Gfriends"
	e.actorProviders.Set(p.Name(), p)
	a.Aliases = []string{"known alias", "ambiguous alias"}
	twin := *a
	twin.ID = "other"
	twin.Name = "ambiguous alias"
	twin.Aliases = nil
	require.NoError(t, e.db.Create(&twin).Error)
	got := e.actorResponse(context.Background(), a, "")
	require.Equal(t, []string{a.Name, "known alias"}, p.names)
	require.Contains(t, got.Images, "photo/known alias")
	require.NotContains(t, got.Images, "photo/ambiguous alias")
	require.Len(t, e.actorResponse(context.Background(), a, "").Images, 3)
	require.Len(t, p.names, 2)
}

func TestCastJSONContractAndExactRanking(t *testing.T) {
	e, j, _, _ := castEngine(t)
	movie := *j.movies["D2kJRa"]
	raw, err := json.Marshal(movie)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, []any{movie.Actors[0]}, decoded["actors"])
	refs := decoded["actor_refs"].([]any)
	require.Equal(t, "JavDBActor", refs[0].(map[string]any)["provider"])
	require.Equal(t, movie.ActorRefs[0].ID, refs[0].(map[string]any)["id"])
	movie.ActorRefs = nil
	raw, err = json.Marshal(movie)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "actor_refs")
	require.NotContains(t, string(raw), "cast_checked_at")
	j.priority = 1
	f := &westernSearchTestProvider{name: "FANZA", priority: 1001, results: []*model.MovieSearchResult{{ID: "matched", Provider: "FANZA", Homepage: "home", Title: "title", Number: movie.Number}}}
	e.movieProviders.Set(f.Name(), f)
	hits, err := e.SearchMovieAll(movie.Number, false)
	require.NoError(t, err)
	require.Equal(t, "JavDB", hits[0].Provider)
	hits, err = e.SearchMovie(movie.Number, "FANZA", false)
	require.NoError(t, err)
	require.Equal(t, "matched", hits[0].ID)
}

type primaryImageFixture struct {
	ctxCapturingActorProvider
	transport imageFallbackMovieProvider
}

func (p *primaryImageFixture) Fetch(url string) (*http.Response, error) {
	return p.transport.Fetch(url)
}

func TestSupplementImageFallbackUsesEachSource(t *testing.T) {
	e, _, _, native := castEngine(t)
	primary := new(primaryImageFixture)
	primary.name = native.Provider
	e.actorProviders.Set(primary.name, primary)
	photo := &imageFallbackMovieProvider{responses: map[string][]byte{"photo": makeJPEG(t, 120, 150)}}
	e.movieProviders.Set("FANZA", photo)
	candidate := model.ActorSupplement{Provider: native.Provider, ActorID: native.ID, Source: "FANZA", RecordID: "portrait", NativeName: native.Name, Evidence: "verified", ExpiresAt: time.Now().Add(time.Hour), Fields: model.ActorInfo{Images: []string{"photo"}}}
	require.NoError(t, e.db.Create(&candidate).Error)
	got, err := e.GetActorPrimaryImage(providerid.ProviderID{Provider: native.Provider, ID: native.ID})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, []string{"original"}, primary.transport.fetches)
	require.Equal(t, []string{"photo"}, photo.fetches)
}

type photoFixture struct{ refresh string }

func (p *photoFixture) Filter(_ context.Context, images []model.ActorImage, refresh string) ([]model.ActorImage, error) {
	p.refresh = refresh
	images[0].Version = "v1"
	return images, nil
}
func (p *photoFixture) Image(_ context.Context, url string) (image.Image, error) {
	if url != "original" {
		return nil, mt.ErrImageNotFound
	}
	return image.NewRGBA(image.Rect(0, 0, 120, 140)), nil
}
func TestSupplementImagePipeline(t *testing.T) {
	e, _, _, a := castEngine(t)
	e.movieProviders = nil
	photo := new(photoFixture)
	WithActorImagePipeline(photo)(e)
	pid := providerid.ProviderID{Provider: a.Provider, ID: a.ID}
	got, err := e.GetActorInfoByProviderID(pid, true)
	require.NoError(t, err)
	require.Equal(t, "v1", got.ImageSources[0].Version)
	img, err := e.GetActorPrimaryImage(pid)
	require.NoError(t, err)
	require.NotNil(t, img)
	require.Empty(t, photo.refresh)
}
