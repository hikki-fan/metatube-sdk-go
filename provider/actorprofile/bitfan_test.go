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

func bitfanTestActorAndMovies(name, id string, star bool) (model.ActorInfo, []model.MovieInfo) {
	actor := model.ActorInfo{Provider: "JavDBActor", ID: id, Name: name}
	ref := model.ActorRef{Provider: actor.Provider, ID: actor.ID, Name: actor.Name}
	m1 := model.MovieInfo{
		Provider:    "JavDB",
		ID:          "mv1",
		Number:      "STARS-778",
		Maker:       "SODクリエイト",
		CoverURL:    "https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/11111111111111111111111111111111.jpg",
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
		ReleaseDate: datatypes.Date(time.Date(2022, 9, 22, 0, 0, 0, 0, time.UTC)),
	}
	if star {
		m1.Label = "SODstar"
		m2.Label = "SODstar"
	}
	return actor, []model.MovieInfo{m1, m2}
}

func TestBitfanLookupVerifiedProfileAndCleansFields(t *testing.T) {
	t.Parallel()

	// PC and SP sections duplicate the same official domain and include unrelated custom domains.
	const ownersHTML = `<!DOCTYPE html><html><body>
<div class="p-owners p-owners--pc">
  <a class="p-owners__item" href="https://other.example.com"><p class="p-owners__siteName">他者 Official Site</p></a>
  <a class="p-owners__item" href="https://hoshino-aoi.bitfan.id"><p class="p-owners__siteName">星野葵公式サイト｜ FAN CLUB Aoi Room </p></a>
</div>
<div class="p-owners p-owners--sp">
  <a class="p-owners__item" href="https://hoshino-aoi.bitfan.id"><p class="p-owners__siteName">星野葵公式サイト｜ FAN CLUB Aoi Room </p></a>
</div>
</body></html>`

	const homeHTML = `<!DOCTYPE html><html><head><title>星野葵公式サイト｜ FAN CLUB Aoi Room </title></head><body>
<div class="l-clubWrapper">
  <nav class="l-clubMenu__content"><ul class="l-clubMenu__items">
    <li><a href="https://hoshino-aoi.bitfan.id/">TOP</a></li>
    <li><a href="https://hoshino-aoi.bitfan.id/contents/menu/106636">News</a></li>
    <li><a href="https://hoshino-aoi.bitfan.id/contents/menu/106638">Profile</a></li>
  </ul></nav>
  <div class="p-clubNavigation"><ul class="p-clubNavigation__items">
    <li><a href="https://hoshino-aoi.bitfan.id/contents/menu/106638">Profile</a></li>
  </ul></div>
</div></body></html>`

	const bioHTML = `<!DOCTYPE html><html><head><title>星野葵公式サイト｜ FAN CLUB Aoi Room </title></head><body>
<div class="l-clubWrapper"><article class="p-clubArticle">
  <h1 class="c-clubTitle">Profile</h1>
  <div class="c-clubWysiwyg">
    <p><a href="https://hoshino-aoi.bitfan.id/contents/menu/112150"><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png"/></a></p>
    <p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/b9cece43b68c6c5d2a3cc2341f8e66fc.jpg"/><br/></p>
    <p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/cccccccccccccccccccccccccccccccc.jpg"/></p>
    <p><b>星野葵（Aoi Hoshino）</b><br/>
    愛称：あおにゃん<br/>
    ファンネーム：あおにゃんず</p>
    <p>1999年12月20日生まれ。<br/>
    2022年4月、SODクリエイトよりAVデビュー。</p>
    <p>オーディションでグランプリを受賞し、国内外で幅広く活動している。</p>
    <p>透明感のある雰囲気で多くのファンから支持を集める。<br/>
    Bitfanでは、イベント情報やオフショット、ブログなどを通して活動の裏側をお届けします。<br/>
    あおにゃんずのみなさん、これからも応援よろしくお願いします。</p>
    <p>ーーーー</p>
    <p><strong>Aoi Hoshino</strong><br/>Born on December 20, 1999.</p>
    <p><span>星野葵OFFICIAL X<br/></span><a href="https://x.com/aoi_hoshino">https://x.com/aoi_hoshino</a></p>
  </div>
</article></div></body></html>`

	var calls atomic.Int32
	bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch req.URL.String() {
		case bitfanIndex:
			return sodHTMLResponse(req, http.StatusOK, ownersHTML), nil
		case "https://hoshino-aoi.bitfan.id/":
			return sodHTMLResponse(req, http.StatusOK, homeHTML), nil
		case "https://hoshino-aoi.bitfan.id/contents/menu/106638":
			return sodHTMLResponse(req, http.StatusOK, bioHTML), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return nil, nil
		}
	})))

	require.Equal(t, "Bitfan", bf.Name())
	actor, movies := bitfanTestActorAndMovies("星野葵", "65v5Q", false)
	got, err := bf.Lookup(t.Context(), actor, movies)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.EqualValues(t, 3, calls.Load())

	row := got[0]
	require.Equal(t, "https://hoshino-aoi.bitfan.id/", row.RecordID)
	require.Contains(t, row.Evidence, "https://hoshino-aoi.bitfan.id/contents/menu/106638")
	require.Contains(t, row.Evidence, "SODクリエイト")
	require.Contains(t, row.Evidence, "2022-04")
	require.Contains(t, row.Evidence, "STARS-778/mv1")
	require.Contains(t, row.Evidence, "STARS-818/mv2")
	require.Equal(t, "星野葵", row.Fields.Name)
	require.Equal(t, "https://hoshino-aoi.bitfan.id/contents/menu/106638", row.Fields.Homepage)
	require.Equal(t, []string{"Aoi Hoshino", "あおにゃん"}, []string(row.Fields.Aliases))
	require.Equal(t, time.Date(1999, 12, 20, 0, 0, 0, 0, time.UTC), time.Time(row.Fields.Birthday))
	require.True(t, time.Time(row.Fields.DebutDate).IsZero(), "year-month debut must not synthesize day")
	require.Equal(t, []string{"https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/b9cece43b68c6c5d2a3cc2341f8e66fc.jpg"}, []string(row.Fields.Images))
	require.Equal(t,
		"1999年12月20日生まれ。\n2022年4月、SODクリエイトよりAVデビュー。\n\nオーディションでグランプリを受賞し、国内外で幅広く活動している。\n\n透明感のある雰囲気で多くのファンから支持を集める。",
		row.Fields.Summary,
	)
	require.NotContains(t, row.Fields.Summary, "Bitfanでは")
	require.NotContains(t, row.Fields.Summary, "応援よろしく")
	require.NotContains(t, row.Fields.Summary, "Born on")
	require.NotContains(t, row.Fields.Summary, "https://x.com")
}

func TestBitfanLookupKnownReverifiesSiteAndValidatesRecordID(t *testing.T) {
	t.Parallel()

	const homeHTML = `<html><head><title>星野葵 Official Site</title></head><body>
<div class="l-clubWrapper"><nav class="l-clubMenu__content"><ul class="l-clubMenu__items">
  <li><a href="/contents/menu/2001">プロフィール</a></li>
</ul></nav></div></body></html>`

	const bioHTML = `<html><head><title>星野葵 Official Site</title></head><body>
<div class="l-clubWrapper"><article><h1 class="c-clubTitle">プロフィール</h1><div class="c-clubWysiwyg">
  <p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/1234567890abcdef1234567890abcdef.jpg"/></p>
  <p>星野葵</p>
  <p>2022年4月、SODstarよりデビュー。</p>
</div></article></div></body></html>`

	var calls atomic.Int32
	bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch req.URL.String() {
		case "https://hoshino-aoi.bitfan.id/":
			return sodHTMLResponse(req, http.StatusOK, homeHTML), nil
		case "https://hoshino-aoi.bitfan.id/contents/menu/2001":
			return sodHTMLResponse(req, http.StatusOK, bioHTML), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return nil, nil
		}
	})))

	actor, movies := bitfanTestActorAndMovies("星野葵", "idKnown", true)

	// Invalid record IDs fail closed without any network call.
	for _, bad := range []string{
		"",
		"http://hoshino-aoi.bitfan.id/",
		"https://bitfan.id/",
		"https://a.b.bitfan.id/",
		"https://hoshino-aoi.bitfan.id:443/",
		"https://hoshino-aoi.bitfan.id/contents/menu/2001",
		"https://hoshino-aoi.bitfan.id//",
		"https://hoshino-aoi.bitfan.id/?x=1",
		"https://hoshino-aoi.bitfan.id/#top",
		"https://evil.example.org/",
	} {
		_, err := bf.LookupKnown(t.Context(), actor, movies, bad)
		require.ErrorIs(t, err, errInvalidPage, bad)
	}
	require.Zero(t, calls.Load())

	// Known root without trailing slash normalizes to canonical absolute root and skips owners index.
	got, err := bf.LookupKnown(t.Context(), actor, movies, "https://HOSHINO-AOI.bitfan.id")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "https://hoshino-aoi.bitfan.id/", got[0].RecordID)
	require.EqualValues(t, 2, calls.Load())

	// A previously discovered root remains useful when the public directory rotates.
	seeded := NewBitfan(bf.pages, "idKnown=https://hoshino-aoi.bitfan.id")
	got, err = seeded.Lookup(t.Context(), actor, movies)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.EqualValues(t, 4, calls.Load())
	require.NotContains(t, seeded.sites, "idknown")
	conflict := NewBitfan(bf.pages, "idKnown=https://a.bitfan.id", "idKnown=https://b.bitfan.id")
	_, err = conflict.Lookup(t.Context(), actor, movies)
	require.ErrorIs(t, err, errInvalidPage)
	require.EqualValues(t, 4, calls.Load())

	// Missing SODstar label rejects even on known site after re-reading profile.
	_, moviesNoStar := bitfanTestActorAndMovies("星野葵", "idKnown", false)
	got, err = bf.LookupKnown(t.Context(), actor, moviesNoStar, "https://hoshino-aoi.bitfan.id/")
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestBitfanLookupOwnerMatchingBoundariesAndMultiDomain(t *testing.T) {
	t.Parallel()

	t.Run("rejects substring and non-official site names", func(t *testing.T) {
		t.Parallel()
		const ownersHTML = `<html><body>
<a class="p-owners__item" href="https://sub1.bitfan.id"><p class="p-owners__siteName">星野葵子公式サイト</p></a>
<a class="p-owners__item" href="https://sub2.bitfan.id"><p class="p-owners__siteName">新星野葵公式サイト</p></a>
<a class="p-owners__item" href="https://sub3.bitfan.id"><p class="p-owners__siteName">星野葵の日常ブログ</p></a>
<a class="p-owners__item" href="https://sub4.bitfan.id"><p class="p-owners__siteName">星野葵 unofficial site</p></a>
</body></html>`
		var siteCalls atomic.Int32
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == bitfanIndex {
				return sodHTMLResponse(req, http.StatusOK, ownersHTML), nil
			}
			siteCalls.Add(1)
			return sodHTMLResponse(req, http.StatusOK, ""), nil
		})))
		actor, movies := bitfanTestActorAndMovies("星野葵", "idBound", true)
		got, err := bf.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
		require.Zero(t, siteCalls.Load())
	})

	t.Run("rejects same name across multiple domains", func(t *testing.T) {
		t.Parallel()
		const ownersHTML = `<html><body>
<a class="p-owners__item" href="https://aoi-one.bitfan.id"><p class="p-owners__siteName">星野葵公式サイト</p></a>
<a class="p-owners__item" href="https://aoi-two.bitfan.id"><p class="p-owners__siteName">星野 葵 Official Site</p></a>
</body></html>`
		var siteCalls atomic.Int32
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == bitfanIndex {
				return sodHTMLResponse(req, http.StatusOK, ownersHTML), nil
			}
			siteCalls.Add(1)
			return sodHTMLResponse(req, http.StatusOK, ""), nil
		})))
		actor, movies := bitfanTestActorAndMovies("星野葵", "idMulti", true)
		got, err := bf.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
		require.Zero(t, siteCalls.Load())
	})

	t.Run("ignores non-bitfan custom domain match", func(t *testing.T) {
		t.Parallel()
		const ownersHTML = `<html><body>
<a class="p-owners__item" href="https://hoshino-aoi.example.jp"><p class="p-owners__siteName">星野葵公式サイト</p></a>
</body></html>`
		var siteCalls atomic.Int32
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == bitfanIndex {
				return sodHTMLResponse(req, http.StatusOK, ownersHTML), nil
			}
			siteCalls.Add(1)
			return sodHTMLResponse(req, http.StatusOK, ""), nil
		})))
		actor, movies := bitfanTestActorAndMovies("星野葵", "idCustom", true)
		got, err := bf.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
		require.Zero(t, siteCalls.Load())
	})
}

func TestBitfanLookupRejectsWeakIdentityAndConflicts(t *testing.T) {
	t.Parallel()

	t.Run("weak identity stops before network", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return sodHTMLResponse(req, http.StatusInternalServerError, ""), nil
		})))
		baseActor, baseMovies := bitfanTestActorAndMovies("星野葵", "AbCd", true)
		for _, tc := range []struct {
			actor  model.ActorInfo
			movies []model.MovieInfo
		}{
			{model.ActorInfo{Provider: "AV-LEAGUE", ID: "1", Name: baseActor.Name}, baseMovies},
			{baseActor, baseMovies[:1]},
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
			got, err := bf.Lookup(t.Context(), tc.actor, tc.movies)
			require.NoError(t, err)
			require.Nil(t, got)
			got, err = bf.LookupKnown(t.Context(), tc.actor, tc.movies, "https://hoshino-aoi.bitfan.id/")
			require.NoError(t, err)
			require.Nil(t, got)
		}
		require.Zero(t, calls.Load())
	})

	t.Run("rejects existing birthday, debut, release date, and height conflicts", func(t *testing.T) {
		t.Parallel()
		const homeHTML = `<html><head><title>星野葵公式サイト</title></head><body><div class="l-clubWrapper"><ul class="l-clubMenu__items"><li><a href="/contents/menu/10">Profile</a></li></ul></div></body></html>`
		const bioHTML = `<html><head><title>星野葵公式サイト</title></head><body><div class="l-clubWrapper"><article><div class="c-clubWysiwyg">
<p>星野葵</p>
<p>1999年12月20日生まれ。身長：165cm。</p>
<p>2022年4月、SODクリエイトよりAVデビュー。</p>
</div></article></div></body></html>`

		newClient := func() *Bitfan {
			return NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/" {
					return sodHTMLResponse(req, http.StatusOK, homeHTML), nil
				}
				return sodHTMLResponse(req, http.StatusOK, bioHTML), nil
			})))
		}

		// Birthday conflict.
		a1, m1 := bitfanTestActorAndMovies("星野葵", "idBday", true)
		a1.Birthday = datatypes.Date(time.Date(1998, 12, 20, 0, 0, 0, 0, time.UTC))
		got, err := newClient().LookupKnown(t.Context(), a1, m1, "https://hoshino-aoi.bitfan.id/")
		require.NoError(t, err)
		require.Nil(t, got)

		// Existing debut month conflict.
		a2, m2 := bitfanTestActorAndMovies("星野葵", "idDebut", true)
		a2.DebutDate = datatypes.Date(time.Date(2022, 5, 1, 0, 0, 0, 0, time.UTC))
		got, err = newClient().LookupKnown(t.Context(), a2, m2, "https://hoshino-aoi.bitfan.id/")
		require.NoError(t, err)
		require.Nil(t, got)

		// Movie released before claimed debut month.
		a3, m3 := bitfanTestActorAndMovies("星野葵", "idEarly", true)
		m3[0].ReleaseDate = datatypes.Date(time.Date(2022, 3, 10, 0, 0, 0, 0, time.UTC))
		got, err = newClient().LookupKnown(t.Context(), a3, m3, "https://hoshino-aoi.bitfan.id/")
		require.NoError(t, err)
		require.Nil(t, got)

		// Height conflict.
		a4, m4 := bitfanTestActorAndMovies("星野葵", "idHeight", true)
		a4.Height = 158
		got, err = newClient().LookupKnown(t.Context(), a4, m4, "https://hoshino-aoi.bitfan.id/")
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

func TestBitfanLookupPhotoFiltering(t *testing.T) {
	t.Parallel()

	const homeHTML = `<html><head><title>星野葵公式サイト</title></head><body><div class="l-clubWrapper"><ul class="l-clubMenu__items"><li><a href="/contents/menu/10">Profile</a></li></ul></div></body></html>`
	const bioHTML = `<html><head><title>星野葵公式サイト</title></head><body><div class="l-clubWrapper"><article><div class="c-clubWysiwyg">
<p><img src="https://cdn.example.org/store/aaaa.jpg"/></p>
<p><img src="http://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/bbbb.jpg"/></p>
<p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/11111111111111111111111111111111.jpg"/></p>
<p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/stars-778.jpg"/></p>
<p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/banner_fc.png"/></p>
<p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/25c3cfdc62153508a0b48b3b0eb5d136.xxx"/></p>
<p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/other/99999999999999999999999999999999.jpg"/></p>
<p><a href="https://hoshino-aoi.bitfan.id/contents/menu/99"><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee.jpg"/></a></p>
<p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/22222222222222222222222222222222.webp"/></p>
<p><img src="https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/33333333333333333333333333333333.jpg"/></p>
<p>星野葵</p>
<p>2022年4月、SODクリエイトよりAVデビュー。</p>
</div></article></div></body></html>`

	bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/" {
			return sodHTMLResponse(req, http.StatusOK, homeHTML), nil
		}
		return sodHTMLResponse(req, http.StatusOK, bioHTML), nil
	})))

	actor, movies := bitfanTestActorAndMovies("星野葵", "idPhoto", true)
	got, err := bf.LookupKnown(t.Context(), actor, movies, "https://hoshino-aoi.bitfan.id/")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, []string{"https://bitfan-id.s3.ap-northeast-1.amazonaws.com/store/22222222222222222222222222222222.webp"}, []string(got[0].Fields.Images))
}

func TestBitfanLookupDistinguishesErrorsChallengeAndNormalMiss(t *testing.T) {
	t.Parallel()

	actor, movies := bitfanTestActorAndMovies("星野葵", "idErr", true)

	_, err := NewBitfan(nil).Lookup(t.Context(), actor, movies)
	require.ErrorIs(t, err, errInvalidPage)
	_, err = NewBitfan(nil).LookupKnown(t.Context(), actor, movies, "https://hoshino-aoi.bitfan.id/")
	require.ErrorIs(t, err, errInvalidPage)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatal("should not fetch when context is canceled")
		return nil, nil
	}))).Lookup(ctx, actor, movies)
	require.ErrorIs(t, err, context.Canceled)

	t.Run("http 503 on owners", func(t *testing.T) {
		t.Parallel()
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusServiceUnavailable, "maintenance"), nil
		})))
		_, err := bf.Lookup(t.Context(), actor, movies)
		require.Error(t, err)
	})

	t.Run("challenge page on owners", func(t *testing.T) {
		t.Parallel()
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, `<html><head><title>Just a moment...</title></head><body>verify</body></html>`), nil
		})))
		_, err := bf.Lookup(t.Context(), actor, movies)
		require.ErrorIs(t, err, errInvalidPage)
	})

	t.Run("challenge page on home", func(t *testing.T) {
		t.Parallel()
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, `<html><head><title>Access Denied</title></head><body>blocked</body></html>`), nil
		})))
		_, err := bf.LookupKnown(t.Context(), actor, movies, "https://hoshino-aoi.bitfan.id/")
		require.ErrorIs(t, err, errInvalidPage)
	})

	t.Run("challenge or login wall on profile", func(t *testing.T) {
		t.Parallel()
		const homeHTML = `<html><head><title>星野葵公式サイト</title></head><body><div class="l-clubWrapper"><ul class="l-clubMenu__items"><li><a href="/contents/menu/10">Profile</a></li></ul></div></body></html>`
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/" {
				return sodHTMLResponse(req, http.StatusOK, homeHTML), nil
			}
			return sodHTMLResponse(req, http.StatusOK, `<html><head><title>ログイン</title></head><body><form id="login"></form></body></html>`), nil
		})))
		_, err := bf.LookupKnown(t.Context(), actor, movies, "https://hoshino-aoi.bitfan.id/")
		require.ErrorIs(t, err, errInvalidPage)
	})

	t.Run("normal miss when absent from owners", func(t *testing.T) {
		t.Parallel()
		const ownersHTML = `<html><body><a class="p-owners__item" href="https://someone.bitfan.id"><p class="p-owners__siteName">別人公式サイト</p></a></body></html>`
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			return sodHTMLResponse(req, http.StatusOK, ownersHTML), nil
		})))
		got, err := bf.Lookup(t.Context(), actor, movies)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("normal miss when profile link leaves domain", func(t *testing.T) {
		t.Parallel()
		const homeHTML = `<html><head><title>星野葵公式サイト</title></head><body><div class="l-clubWrapper"><ul class="l-clubMenu__items"><li><a href="https://other.bitfan.id/contents/menu/10">Profile</a></li></ul></div></body></html>`
		var bioCalls atomic.Int32
		bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "hoshino-aoi.bitfan.id" {
				return sodHTMLResponse(req, http.StatusOK, homeHTML), nil
			}
			bioCalls.Add(1)
			return sodHTMLResponse(req, http.StatusOK, ""), nil
		})))
		got, err := bf.LookupKnown(t.Context(), actor, movies, "https://hoshino-aoi.bitfan.id/")
		require.NoError(t, err)
		require.Nil(t, got)
		require.Zero(t, bioCalls.Load())
	})
}

func TestBitfanLookupConcurrentSharedPages(t *testing.T) {
	t.Parallel()

	const ownersHTML = `<html><body>
<a class="p-owners__item" href="https://hanako.bitfan.id"><p class="p-owners__siteName">並列花子公式サイト</p></a>
<a class="p-owners__item" href="https://misaki.bitfan.id"><p class="p-owners__siteName">並列美咲公式サイト</p></a>
</body></html>`
	home := func(name string) string {
		return `<html><head><title>` + name + `公式サイト</title></head><body><div class="l-clubWrapper"><ul class="l-clubMenu__items"><li><a href="/contents/menu/1">Profile</a></li></ul></div></body></html>`
	}
	bio := func(name string) string {
		return `<html><head><title>` + name + `公式サイト</title></head><body><div class="l-clubWrapper"><article><div class="c-clubWysiwyg"><p>` + name + `</p><p>2022年4月、SODクリエイトよりAVデビュー。</p></div></article></div></body></html>`
	}

	var indexCalls atomic.Int32
	bf := NewBitfan(NewPages(sodTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case bitfanIndex:
			indexCalls.Add(1)
			return sodHTMLResponse(req, http.StatusOK, ownersHTML), nil
		case "https://hanako.bitfan.id/":
			return sodHTMLResponse(req, http.StatusOK, home("並列花子")), nil
		case "https://hanako.bitfan.id/contents/menu/1":
			return sodHTMLResponse(req, http.StatusOK, bio("並列花子")), nil
		case "https://misaki.bitfan.id/":
			return sodHTMLResponse(req, http.StatusOK, home("並列美咲")), nil
		case "https://misaki.bitfan.id/contents/menu/1":
			return sodHTMLResponse(req, http.StatusOK, bio("並列美咲")), nil
		default:
			return sodHTMLResponse(req, http.StatusNotFound, ""), nil
		}
	})))

	a1, m1 := bitfanTestActorAndMovies("並列花子", "id501", true)
	a2, m2 := bitfanTestActorAndMovies("並列美咲", "id502", true)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, tc := range []struct {
		actor  model.ActorInfo
		movies []model.MovieInfo
		wantID string
	}{
		{a1, m1, "https://hanako.bitfan.id/"},
		{a2, m2, "https://misaki.bitfan.id/"},
	} {
		wg.Go(func() {
			got, err := bf.Lookup(t.Context(), tc.actor, tc.movies)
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
