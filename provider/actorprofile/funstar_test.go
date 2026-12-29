package actorprofile

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"

	"github.com/metatube-community/metatube-sdk-go/model"
)

func funstarTestActorAndMovies(name, id string, star bool) (model.ActorInfo, []model.MovieInfo) {
	actor := model.ActorInfo{Provider: "JavDBActor", ID: id, Name: name}
	ref := model.ActorRef{Provider: actor.Provider, ID: actor.ID, Name: actor.Name}
	m1 := model.MovieInfo{
		Provider:    "JavDB",
		ID:          "mv1",
		Number:      "STARS-778",
		Maker:       "SODクリエイト",
		CoverURL:    "https://funstar.jp/wp-content/themes/jobav/img/actor_999.jpg",
		Actors:      []string{name},
		ActorRefs:   []model.ActorRef{ref},
		ReleaseDate: datatypes.Date(time.Date(2022, 6, 9, 0, 0, 0, 0, time.UTC)),
	}
	m2 := model.MovieInfo{
		Provider:    "JavDB",
		ID:          "mv2",
		Number:      "STARS-818",
		Maker:       "SOD Create",
		Actors:      []string{name},
		ActorRefs:   []model.ActorRef{ref},
		ReleaseDate: datatypes.Date(time.Date(2023, 1, 12, 0, 0, 0, 0, time.UTC)),
	}
	if star {
		m1.Label = "SODstar"
		m2.Label = "SODstar"
	}
	return actor, []model.MovieInfo{m1, m2}
}

func TestFunstarLookupVerifiedStarWithSpacedName(t *testing.T) {
	t.Parallel()

	// Includes the real WordPress age-gate <template> to verify it does not trigger false challenge errors.
	const rosterHTML = `<!DOCTYPE html><html><body>
<section id="actor"><div>
  <h2 class="tit"><img alt="紹介" src="https://funstar.jp/wp-content/themes/jobav/img/actor_tit.png"/></h2>
  <div class="list">
    <section>
      <div class="img"><img alt="白石 楓" src="https://funstar.jp/wp-content/themes/jobav/img/actor_001.jpg"/></div>
      <h3>白石 楓</h3>
      <p>2015年デビューのベテラン女優。<br/>幅広い役柄で活動中。</p>
    </section>
    <section>
      <div class="img"><img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"/></div>
      <h3>星野 葵</h3>
      <p>2022年デビュー、SODstar専属。国内外で活躍。<br/>洗練されたルックスで注目を集める存在です。</p>
    </section>
    <section>
      <div class="img"><img alt="青木 舞" src="https://funstar.jp/wp-content/themes/jobav/img/actor_003.jpg"/></div>
      <h3>青木 舞</h3>
      <p>SODstar専属。九州出身で活動中。</p>
    </section>
  </div>
</div></section>
<template id="tmpl-age-gate"><div class="age-gate">18歳以上です</div></template>
</body></html>`

	var calls atomic.Int32
	fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		require.Equal(t, funstarIndex, req.URL.String())
		return sodHTMLResponse(req, http.StatusOK, rosterHTML), nil
	})))

	require.Equal(t, "Funstar", fs.Name())

	actor, movies := funstarTestActorAndMovies("星野葵", "65v5Q", true)
	got, err := fs.Lookup(t.Context(), actor, movies)
	require.NoError(t, err)
	require.Len(t, got, 1)

	row := got[0]
	require.Equal(t, "星野葵", row.RecordID)
	require.Contains(t, row.Evidence, "SOD star")
	require.Contains(t, row.Evidence, "2022")
	require.Contains(t, row.Evidence, "STARS-778/mv1")
	require.Contains(t, row.Evidence, "STARS-818/mv2")
	require.Equal(t, "星野 葵", row.Fields.Name)
	require.Equal(t, funstarIndex, row.Fields.Homepage)
	require.Equal(t, "2022年デビュー、SODstar専属。国内外で活躍。\n洗練されたルックスで注目を集める存在です。", row.Fields.Summary)
	require.Equal(t, []string{"https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"}, []string(row.Fields.Images))
	require.True(t, time.Time(row.Fields.DebutDate).IsZero(), "year-only debut must not synthesize month/day")

	// Card without SODstar label is skipped even if actor has SODstar credits.
	aNoStar, mNoStar := funstarTestActorAndMovies("白石楓", "id1", true)
	got, err = fs.Lookup(t.Context(), aNoStar, mNoStar)
	require.NoError(t, err)
	require.Nil(t, got)

	// Card without debut year is skipped.
	aNoYear, mNoYear := funstarTestActorAndMovies("青木舞", "id2", true)
	got, err = fs.Lookup(t.Context(), aNoYear, mNoYear)
	require.NoError(t, err)
	require.Nil(t, got)

	// Shared catalog is cached across actors.
	require.EqualValues(t, 1, calls.Load())
}

func TestFunstarLookupRejectsWeakIdentityAndConflicts(t *testing.T) {
	t.Parallel()

	t.Run("weak identity or missing SODstar label skips network", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return sodHTMLResponse(req, http.StatusInternalServerError, ""), nil
		})))
		baseActor, baseMovies := funstarTestActorAndMovies("星野葵", "AbCd", true)
		_, nonStarMovies := funstarTestActorAndMovies("星野葵", "AbCd", false)
		for _, tc := range []struct {
			actor  model.ActorInfo
			movies []model.MovieInfo
		}{
			{model.ActorInfo{Provider: "AV-LEAGUE", ID: "1", Name: baseActor.Name}, baseMovies},
			{baseActor, baseMovies[:1]},
			{baseActor, nonStarMovies},
			{baseActor, func() []model.MovieInfo {
				ms := append([]model.MovieInfo(nil), baseMovies...)
				ms[1].ActorRefs = []model.ActorRef{{Provider: "JavDBActor", ID: "abcd", Name: baseActor.Name}}
				return ms
			}()},
			{baseActor, func() []model.MovieInfo {
				ms := append([]model.MovieInfo(nil), baseMovies...)
				ms[1].Actors = []string{baseActor.Name, "共演者"}
				return ms
			}()},
		} {
			got, err := fs.Lookup(t.Context(), tc.actor, tc.movies)
			require.NoError(t, err)
			require.Nil(t, got)
		}
		require.Zero(t, calls.Load())
	})

	t.Run("rejects duplicate name cards", func(t *testing.T) {
		t.Parallel()
		const html = `<html><body><section id="actor"><div class="list">
<section><div class="img"><img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_001.jpg"/></div><h3>星野 葵</h3><p>2022年デビュー、SODstar専属。</p></section>
<section><div class="img"><img alt="星野葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"/></div><h3>星野葵</h3><p>2022年デビュー、SODstar専属。</p></section>
</div></section></body></html>`
		fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, html), nil
		})))
		actor, movies := funstarTestActorAndMovies("星野葵", "idDup", true)
		got, err := fs.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("rejects mismatched img alt and heading", func(t *testing.T) {
		t.Parallel()
		const html = `<html><body><section id="actor"><div class="list">
<section><div class="img"><img alt="別人 名前" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"/></div><h3>星野 葵</h3><p>2022年デビュー、SODstar専属。</p></section>
</div></section></body></html>`
		fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, html), nil
		})))
		actor, movies := funstarTestActorAndMovies("星野葵", "idAlt", true)
		got, err := fs.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("rejects debut year and movie date conflicts", func(t *testing.T) {
		t.Parallel()
		const html = `<html><body><section id="actor"><div class="list">
<section><div class="img"><img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"/></div><h3>星野 葵</h3><p>2023年デビュー、SODstar専属。</p></section>
</div></section></body></html>`
		fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, html), nil
		})))

		// Movie released in 2022 conflicts with 2023 debut.
		a1, m1 := funstarTestActorAndMovies("星野葵", "idDate", true)
		got, err := fs.Lookup(t.Context(), a1, m1)
		require.NoError(t, err)
		require.Nil(t, got)

		// Existing debut year 2021 conflicts with 2023 debut.
		a2, m2 := funstarTestActorAndMovies("星野葵", "idDebut", true)
		a2.DebutDate = datatypes.Date(time.Date(2021, 4, 1, 0, 0, 0, 0, time.UTC))
		m2[0].ReleaseDate = datatypes.Date(time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC))
		got, err = fs.Lookup(t.Context(), a2, m2)
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

func TestFunstarLookupPhotoFiltering(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		imgHTML   string
		wantPhoto string
	}{
		{
			name:      "official theme portrait",
			imgHTML:   `<img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"/>`,
			wantPhoto: "https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg",
		},
		{
			name:      "official wordpress upload",
			imgHTML:   `<img alt="星野 葵" src="/wp-content/uploads/2026/05/hoshino_aoi.webp"/>`,
			wantPhoto: "https://funstar.jp/wp-content/uploads/2026/05/hoshino_aoi.webp",
		},
		{
			name:    "rejects theme title image",
			imgHTML: `<img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_tit.png"/>`,
		},
		{
			name:    "rejects site logo",
			imgHTML: `<img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/logo.png"/>`,
		},
		{
			name:    "rejects trust mark upload",
			imgHTML: `<img alt="星野 葵" src="https://funstar.jp/wp-content/uploads/2026/05/tekikaku_logo.png"/>`,
		},
		{
			name:    "rejects wordpress resized thumb",
			imgHTML: `<img alt="星野 葵" src="https://funstar.jp/wp-content/uploads/2026/05/hoshino-150x150.jpg"/>`,
		},
		{
			name:    "rejects external host",
			imgHTML: `<img alt="星野 葵" src="https://cdn.example.org/actor_002.jpg"/>`,
		},
		{
			name:    "rejects movie cover artifact",
			imgHTML: `<img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_999.jpg"/>`,
		},
		{
			name:    "rejects movie code filename",
			imgHTML: `<img alt="星野 葵" src="https://funstar.jp/wp-content/uploads/2026/05/stars-778.jpg"/>`,
		},
		{
			name:    "rejects query string",
			imgHTML: `<img alt="星野 葵" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg?v=1"/>`,
		},
		{
			name:    "rejects empty alt",
			imgHTML: `<img alt="" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"/>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			html := `<html><body><section id="actor"><div class="list"><section><div class="img">` + tc.imgHTML + `</div><h3>星野 葵</h3><p>2022年デビュー、SODstar専属。</p></section></div></section></body></html>`
			fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
				return sodHTMLResponse(req, http.StatusOK, html), nil
			})))
			actor, movies := funstarTestActorAndMovies("星野葵", "idPic", true)
			got, err := fs.Lookup(t.Context(), actor, movies)
			require.NoError(t, err)
			require.Len(t, got, 1)
			if tc.wantPhoto == "" {
				require.Empty(t, got[0].Fields.Images)
			} else {
				require.Equal(t, []string{tc.wantPhoto}, []string(got[0].Fields.Images))
			}
		})
	}
}

func TestFunstarLookupDistinguishesErrorsChallengeAndNormalMiss(t *testing.T) {
	t.Parallel()

	actor, movies := funstarTestActorAndMovies("星野葵", "idErr", true)

	_, err := NewFunstar(nil).Lookup(t.Context(), actor, movies)
	require.ErrorIs(t, err, errInvalidPage)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatal("should not fetch when context is canceled")
		return nil, nil
	}))).Lookup(ctx, actor, movies)
	require.ErrorIs(t, err, context.Canceled)

	t.Run("http 429 triggers error and backoff", func(t *testing.T) {
		t.Parallel()
		fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			r := sodHTMLResponse(req, http.StatusTooManyRequests, "rate limited")
			r.Header.Set("Retry-After", "120")
			return r, nil
		})))
		_, err := fs.Lookup(t.Context(), actor, movies)
		require.Error(t, err)
		_, err = fs.Lookup(t.Context(), actor, movies)
		require.ErrorIs(t, err, errBackoff)
	})

	t.Run("age gate or challenge wall without actor list", func(t *testing.T) {
		t.Parallel()
		fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, `<html><head><title>年齢確認</title></head><body><form class="age-gate-form">18歳以上ですか</form></body></html>`), nil
		})))
		_, err := fs.Lookup(t.Context(), actor, movies)
		require.ErrorIs(t, err, errInvalidPage)
	})

	t.Run("normal roster miss", func(t *testing.T) {
		t.Parallel()
		const html = `<html><body><section id="actor"><div class="list"><section><div class="img"><img alt="別人 太郎" src="https://funstar.jp/wp-content/themes/jobav/img/actor_001.jpg"/></div><h3>別人 太郎</h3><p>2022年デビュー、SODstar専属。</p></section></div></section></body></html>`
		fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, html), nil
		})))
		got, err := fs.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

func TestFunstarLookupConcurrentSharedPages(t *testing.T) {
	t.Parallel()

	const rosterHTML = `<html><body><section id="actor"><div class="list">
<section><div class="img"><img alt="並列 花子" src="https://funstar.jp/wp-content/themes/jobav/img/actor_001.jpg"/></div><h3>並列 花子</h3><p>2022年デビュー、SODstar専属。</p></section>
<section><div class="img"><img alt="並列 美咲" src="https://funstar.jp/wp-content/themes/jobav/img/actor_002.jpg"/></div><h3>並列 美咲</h3><p>2022年デビュー、SODstar専属。</p></section>
</div></section></body></html>`

	var calls atomic.Int32
	fs := NewFunstar(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return sodHTMLResponse(req, http.StatusOK, rosterHTML), nil
	})))

	a1, m1 := funstarTestActorAndMovies("並列花子", "id501", true)
	a2, m2 := funstarTestActorAndMovies("並列美咲", "id502", true)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, tc := range []struct {
		actor  model.ActorInfo
		movies []model.MovieInfo
		wantID string
	}{
		{a1, m1, "並列花子"},
		{a2, m2, "並列美咲"},
		{a1, m1, "並列花子"},
		{a2, m2, "並列美咲"},
	} {
		wg.Go(func() {
			got, err := fs.Lookup(t.Context(), tc.actor, tc.movies)
			if err != nil {
				errs <- err
				return
			}
			if len(got) != 1 || got[0].RecordID != tc.wantID {
				errs <- errInvalidPage
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, calls.Load())
}
