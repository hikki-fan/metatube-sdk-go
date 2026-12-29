package actorprofile

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/model"
)

type sodTestTransport func(*http.Request) (*http.Response, error)

func (f sodTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func sodHTMLResponse(req *http.Request, code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func sodTestActorAndMovies(name, id string, star bool) (model.ActorInfo, []model.MovieInfo) {
	actor := model.ActorInfo{Provider: "JavDBActor", ID: id, Name: name}
	ref := model.ActorRef{Provider: actor.Provider, ID: actor.ID, Name: actor.Name}
	m1 := model.MovieInfo{
		Provider:  "JavDB",
		ID:        "mv1",
		Number:    "STARS-778",
		Maker:     "SODクリエイト",
		CoverURL:  "https://sakaba.sod.co.jp/media/images/11111111-1111-1111-1111-111111111111.jpg",
		Actors:    []string{name},
		ActorRefs: []model.ActorRef{ref},
	}
	m2 := model.MovieInfo{
		Provider:  "JavDB",
		ID:        "mv2",
		Number:    "STARS-818",
		Maker:     "SOD Create",
		Actors:    []string{name},
		ActorRefs: []model.ActorRef{ref},
	}
	if star {
		m1.Label = "SODstar"
		m2.Label = "SODstar"
	}
	return actor, []model.MovieInfo{m1, m2}
}

func TestSODLookupVerifiedStarAndFiltersPhotos(t *testing.T) {
	t.Parallel()

	const catalogHTML = `<!DOCTYPE html><html><body>
<nav id="g-nav"><ul><li><a href="/sodland/">HOME</a></li></ul></nav>
<section class="c_base"><div class="box">
<li><a href="/profile/101"><img src="/media/images/aaaa1111-1111-1111-1111-111111111111.resize.jpg"/></a><h4>他者</h4><h5>AV女優</h5><p></p></li>
<li><a href="/profile/322"><img src="/media/images/b57ac8c9-d370-4ada-9bd5-59c1f497df0b.resize.jpg"/></a><h4>星野 葵</h4><h5>ＳＯＤ star</h5><p></p></li>
</div></section></body></html>`

	const detailHTML = `<!DOCTYPE html><html><body>
<section id="profile">
<div class="p_slide">
  <div><img src="/media/images/b57ac8c9-d370-4ada-9bd5-59c1f497df0b.jpg"/></div>
  <div><img src="/media/images/73ae038d-83aa-425f-a5cd-93d909accfee.jfif"/></div>
  <div><img src="/media/images/b57ac8c9-d370-4ada-9bd5-59c1f497df0b.jpg"/></div>
  <div><img src="/media/images/comming_soon.jpg"/></div>
  <div><img src="/media/images/coming_soon.png"/></div>
  <div><img src="/media/images/b57ac8c9-d370-4ada-9bd5-59c1f497df0b.resize.jpg"/></div>
  <div><img src="/media/images/thumb_profile.jpg"/></div>
  <div><img src="/media/images/stars-778.jpg"/></div>
  <div><img src="/media/images/movie_cover.jpg"/></div>
  <div><img src="/media/images/11111111-1111-1111-1111-111111111111.jpg"/></div>
  <div><img src="https://cdn.example.org/media/images/22222222-2222-2222-2222-222222222222.jpg"/></div>
  <div><img src="http://sakaba.sod.co.jp/media/images/33333333-3333-3333-3333-333333333333.jpg"/></div>
  <div><img src="/static/profile/images/sns/inst.png"/></div>
  <div><img src="/media/images/sub/44444444-4444-4444-4444-444444444444.jpg"/></div>
  <div><img src="/media/images/55555555-5555-5555-5555-555555555555.jpg?w=300"/></div>
</div>
<div class="p_thumb">
  <div><img src="/media/images/66666666-6666-6666-6666-666666666666.jpg"/></div>
</div>
</section>
<section id="p_cast">
  <h4>星野葵 </h4>
  <h5>ジャンル：SOD star</h5>
  <p>  公式プロフィール紹介です。` + "\r\n" + `よろしくお願いします。 </p>
</section>
<section id="p_schedule">
  <div class="box"><li><p class="date">12月29日(火)</p></li></div>
</section>
</body></html>`

	var calls atomic.Int32
	sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch req.URL.String() {
		case sodIndex:
			return sodHTMLResponse(req, http.StatusOK, catalogHTML), nil
		case "https://sakaba.sod.co.jp/profile/322":
			return sodHTMLResponse(req, http.StatusOK, detailHTML), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return nil, nil
		}
	})))

	require.Equal(t, "SOD", sod.Name())
	actor, movies := sodTestActorAndMovies("星野葵", "65v5Q", true)
	got, err := sod.Lookup(t.Context(), actor, movies)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.EqualValues(t, 2, calls.Load())

	row := got[0]
	require.Equal(t, "322", row.RecordID)
	require.Contains(t, row.Evidence, "322")
	require.Contains(t, row.Evidence, "SOD star")
	require.Contains(t, row.Evidence, "STARS-778/mv1")
	require.Contains(t, row.Evidence, "STARS-818/mv2")
	require.Equal(t, "星野葵", row.Fields.Name)
	require.Equal(t, "https://sakaba.sod.co.jp/profile/322", row.Fields.Homepage)
	require.Equal(t, "公式プロフィール紹介です。\nよろしくお願いします。", row.Fields.Summary)
	require.Equal(t, []string{
		"https://sakaba.sod.co.jp/media/images/b57ac8c9-d370-4ada-9bd5-59c1f497df0b.jpg",
		"https://sakaba.sod.co.jp/media/images/73ae038d-83aa-425f-a5cd-93d909accfee.jfif",
	}, []string(row.Fields.Images))
}

func TestSODLookupStudioAndEvidenceRules(t *testing.T) {
	t.Parallel()

	const catalogHTML = `<html><body><section class="c_base"><div class="box">
<li><a href="/profile/410"></a><h4>白石楓</h4><h5>SODクリエイト</h5></li>
<li><a href="/profile/411"></a><h4>黒川凛</h4><h5>SOD star</h5></li>
<li><a href="/profile/412"></a><h4>青木舞</h4><h5>SOD女子社員</h5></li>
</div></section></body></html>`

	const createDetailHTML = `<html><body>
<section id="profile"><div class="p_slide"><div><img src="/media/images/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.png"/></div></div></section>
<section id="p_cast"><h4>白石楓</h4><h5>ジャンル：SOD Create</h5><p>----</p></section>
</body></html>`

	var detailCalls atomic.Int32
	sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case sodIndex:
			return sodHTMLResponse(req, http.StatusOK, catalogHTML), nil
		case "https://sakaba.sod.co.jp/profile/410":
			detailCalls.Add(1)
			return sodHTMLResponse(req, http.StatusOK, createDetailHTML), nil
		default:
			detailCalls.Add(1)
			return sodHTMLResponse(req, http.StatusNotFound, ""), nil
		}
	})))

	// SODクリエイト works without a SODstar label and ignores placeholder summary dashes.
	actorCreate, moviesCreate := sodTestActorAndMovies("白石楓", "idCreate", false)
	got, err := sod.Lookup(t.Context(), actorCreate, moviesCreate)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "410", got[0].RecordID)
	require.Empty(t, got[0].Fields.Summary)
	require.Equal(t, []string{"https://sakaba.sod.co.jp/media/images/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.png"}, []string(got[0].Fields.Images))

	// SOD star requires SODstar label evidence; skip before requesting the profile page.
	actorStar, moviesNoLabel := sodTestActorAndMovies("黒川凛", "idStar", false)
	got, err = sod.Lookup(t.Context(), actorStar, moviesNoLabel)
	require.NoError(t, err)
	require.Nil(t, got)

	// Non-studio label such as SOD女子社員 is skipped without fetching detail.
	actorStaff, moviesStaff := sodTestActorAndMovies("青木舞", "idStaff", true)
	got, err = sod.Lookup(t.Context(), actorStaff, moviesStaff)
	require.NoError(t, err)
	require.Nil(t, got)
	require.EqualValues(t, 1, detailCalls.Load())
}

func TestSODLookupRejectsWeakIdentityWithoutNetwork(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return sodHTMLResponse(req, http.StatusInternalServerError, ""), nil
	})))

	baseActor, baseMovies := sodTestActorAndMovies("星野葵", "AbCd", true)
	cases := []struct {
		name   string
		actor  model.ActorInfo
		movies []model.MovieInfo
	}{
		{
			name:   "non-javdb actor",
			actor:  model.ActorInfo{Provider: "AV-LEAGUE", ID: "123", Name: baseActor.Name},
			movies: baseMovies,
		},
		{
			name:   "missing actor id",
			actor:  model.ActorInfo{Provider: "JavDBActor", ID: "", Name: baseActor.Name},
			movies: baseMovies,
		},
		{
			name:   "only one credit",
			actor:  baseActor,
			movies: baseMovies[:1],
		},
		{
			name:  "actor ref case mismatch",
			actor: baseActor,
			movies: func() []model.MovieInfo {
				ms := append([]model.MovieInfo(nil), baseMovies...)
				ms[1].ActorRefs = []model.ActorRef{{Provider: "JavDBActor", ID: "abcd", Name: baseActor.Name}}
				return ms
			}(),
		},
		{
			name:  "multi-actor movie",
			actor: baseActor,
			movies: func() []model.MovieInfo {
				ms := append([]model.MovieInfo(nil), baseMovies...)
				ms[1].Actors = []string{baseActor.Name, "共演者"}
				return ms
			}(),
		},
	}

	for _, tc := range cases {
		got, err := sod.Lookup(t.Context(), tc.actor, tc.movies)
		require.NoError(t, err, tc.name)
		require.Nil(t, got, tc.name)
	}
	require.Zero(t, calls.Load())
}

func TestSODLookupRejectsDuplicateNameDifferentID(t *testing.T) {
	t.Parallel()

	const catalogHTML = `<html><body><section class="c_base"><div class="box">
<li><a href="/profile/724"></a><h4>彩奈 リナ</h4><h5>SOD star</h5></li>
<li><a href="/profile/734"></a><h4>彩奈リナ</h4><h5>AV女優</h5></li>
</div></section></body></html>`

	var detailCalls atomic.Int32
	sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == sodIndex {
			return sodHTMLResponse(req, http.StatusOK, catalogHTML), nil
		}
		detailCalls.Add(1)
		return sodHTMLResponse(req, http.StatusOK, ""), nil
	})))

	actor, movies := sodTestActorAndMovies("彩奈リナ", "idDup", true)
	got, err := sod.Lookup(t.Context(), actor, movies)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Zero(t, detailCalls.Load())
}

func TestSODLookupDistinguishesErrorsAndNormalMisses(t *testing.T) {
	t.Parallel()

	actor, movies := sodTestActorAndMovies("星野葵", "idCheck", true)

	// Nil Pages fails closed with errInvalidPage.
	_, err := NewSOD(nil).Lookup(t.Context(), actor, movies)
	require.ErrorIs(t, err, errInvalidPage)

	// Canceled context propagates context error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatal("should not fetch when context is canceled")
		return nil, nil
	}))).Lookup(ctx, actor, movies)
	require.ErrorIs(t, err, context.Canceled)

	t.Run("http error on catalog", func(t *testing.T) {
		t.Parallel()
		sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusServiceUnavailable, "maintenance"), nil
		})))
		_, err := sod.Lookup(t.Context(), actor, movies)
		require.Error(t, err)
	})

	t.Run("challenge page on catalog", func(t *testing.T) {
		t.Parallel()
		sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, `<html><head><title>Just a moment...</title></head><body><form id="challenge-form"></form></body></html>`), nil
		})))
		_, err := sod.Lookup(t.Context(), actor, movies)
		require.ErrorIs(t, err, errInvalidPage)
	})

	t.Run("challenge page on detail", func(t *testing.T) {
		t.Parallel()
		const catalog = `<html><body><section class="c_base"><div class="box"><li><a href="/profile/322"></a><h4>星野葵</h4><h5>SOD star</h5></li></div></section></body></html>`
		sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == sodIndex {
				return sodHTMLResponse(req, http.StatusOK, catalog), nil
			}
			return sodHTMLResponse(req, http.StatusOK, `<html><head><title>Access Denied</title></head><body>verify</body></html>`), nil
		})))
		_, err := sod.Lookup(t.Context(), actor, movies)
		require.ErrorIs(t, err, errInvalidPage)
	})

	t.Run("normal catalog miss", func(t *testing.T) {
		t.Parallel()
		const catalog = `<html><body><section class="c_base"><div class="box"><li><a href="/profile/999"></a><h4>別人</h4><h5>SOD star</h5></li></div></section></body></html>`
		sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, catalog), nil
		})))
		got, err := sod.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("detail name mismatch is normal miss", func(t *testing.T) {
		t.Parallel()
		const catalog = `<html><body><section class="c_base"><div class="box"><li><a href="/profile/322"></a><h4>星野葵</h4><h5>SOD star</h5></li></div></section></body></html>`
		const detail = `<html><body><section id="profile"><div class="p_slide"><div><img src="/media/images/b57ac8c9-d370-4ada-9bd5-59c1f497df0b.jpg"/></div></div></section><section id="p_cast"><h4>別の名前</h4><h5>ジャンル：SOD star</h5></section></body></html>`
		sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == sodIndex {
				return sodHTMLResponse(req, http.StatusOK, catalog), nil
			}
			return sodHTMLResponse(req, http.StatusOK, detail), nil
		})))
		got, err := sod.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("detail studio mismatch is normal miss", func(t *testing.T) {
		t.Parallel()
		const catalog = `<html><body><section class="c_base"><div class="box"><li><a href="/profile/322"></a><h4>星野葵</h4><h5>SOD star</h5></li></div></section></body></html>`
		const detail = `<html><body><section id="profile"><div class="p_slide"><div><img src="/media/images/b57ac8c9-d370-4ada-9bd5-59c1f497df0b.jpg"/></div></div></section><section id="p_cast"><h4>星野葵</h4><h5>ジャンル：AV女優</h5></section></body></html>`
		sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == sodIndex {
				return sodHTMLResponse(req, http.StatusOK, catalog), nil
			}
			return sodHTMLResponse(req, http.StatusOK, detail), nil
		})))
		got, err := sod.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("placeholder only detail is normal miss", func(t *testing.T) {
		t.Parallel()
		const catalog = `<html><body><section class="c_base"><div class="box"><li><a href="/profile/322"></a><h4>星野葵</h4><h5>SOD star</h5></li></div></section></body></html>`
		const detail = `<html><body><section id="profile"><div class="p_slide"><div><img src="/media/images/comming_soon.jpg"/></div></div></section><section id="p_cast"><h4>星野葵</h4><h5>ジャンル：SOD star</h5><p></p></section></body></html>`
		sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == sodIndex {
				return sodHTMLResponse(req, http.StatusOK, catalog), nil
			}
			return sodHTMLResponse(req, http.StatusOK, detail), nil
		})))
		got, err := sod.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

func TestSODLookupConcurrentSharedPages(t *testing.T) {
	t.Parallel()

	const catalog = `<html><body><section class="c_base"><div class="box">
<li><a href="/profile/501"></a><h4>並列花子</h4><h5>SOD star</h5></li>
<li><a href="/profile/502"></a><h4>並列美咲</h4><h5>SOD star</h5></li>
</div></section></body></html>`
	const detail501 = `<html><body><section id="profile"><div class="p_slide"><div><img src="/media/images/10000000-0000-0000-0000-000000000501.jpg"/></div></div></section><section id="p_cast"><h4>並列花子</h4><h5>ジャンル：SOD star</h5><p></p></section></body></html>`
	const detail502 = `<html><body><section id="profile"><div class="p_slide"><div><img src="/media/images/10000000-0000-0000-0000-000000000502.jpg"/></div></div></section><section id="p_cast"><h4>並列美咲</h4><h5>ジャンル：SOD star</h5><p></p></section></body></html>`

	var indexCalls atomic.Int32
	sod := NewSOD(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case sodIndex:
			indexCalls.Add(1)
			return sodHTMLResponse(req, http.StatusOK, catalog), nil
		case "https://sakaba.sod.co.jp/profile/501":
			return sodHTMLResponse(req, http.StatusOK, detail501), nil
		case "https://sakaba.sod.co.jp/profile/502":
			return sodHTMLResponse(req, http.StatusOK, detail502), nil
		default:
			return sodHTMLResponse(req, http.StatusNotFound, ""), nil
		}
	})))

	a1, m1 := sodTestActorAndMovies("並列花子", "id501", true)
	a2, m2 := sodTestActorAndMovies("並列美咲", "id502", true)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, tc := range []struct {
		actor  model.ActorInfo
		movies []model.MovieInfo
		wantID string
	}{
		{a1, m1, "501"},
		{a2, m2, "502"},
		{a1, m1, "501"},
		{a2, m2, "502"},
	} {
		wg.Go(func() {
			got, err := sod.Lookup(t.Context(), tc.actor, tc.movies)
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
	require.EqualValues(t, 1, indexCalls.Load())
}
