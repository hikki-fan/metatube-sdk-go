package actorimage

import (
	"bytes"
	"image/jpeg"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/model"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func portraitData(t *testing.T, width int) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, syntheticPortrait(width, width*3/2, false), nil))
	return buf.Bytes()
}

func TestPortraitRefreshAndFallback(t *testing.T) {
	const first = "https://sakaba.sod.co.jp/media/images/portrait.jpg"
	const copyURL = "https://funstar.jp/wp-content/portrait.jpg"
	original, changed := portraitData(t, 140), portraitData(t, 300)
	var sod, agency atomic.Int32
	s := NewStore(transportFunc(func(r *http.Request) (*http.Response, error) {
		assert.Empty(t, r.Header.Get("Cookie"))
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Referer"))
		data := original
		switch r.URL.String() {
		case first:
			switch sod.Add(1) {
			case 1:
				return nil, io.EOF
			case 3:
				data = changed
			case 4:
				data = []byte("bad photo")
			}
		case copyURL:
			agency.Add(1)
		default:
			t.Errorf("unrecognized image request")
			return nil, errInvalidPhoto
		}
		return &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(bytes.NewReader(data))}, nil
	}))
	input := []model.ActorImage{{Source: "SOD", URL: first}, {Source: "SOD", URL: first}, {Source: "Funstar", URL: copyURL}}
	got, err := s.Filter(t.Context(), input, "")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, first, got[0].URL)
	require.NotEmpty(t, got[0].Version)
	img, err := s.Image(t.Context(), first)
	require.NoError(t, err)
	require.Equal(t, 140, img.Bounds().Dx())
	require.EqualValues(t, 2, sod.Load())

	fresh, err := s.Filter(t.Context(), input, "SOD")
	require.NoError(t, err)
	require.NotEmpty(t, fresh)
	require.Equal(t, 300, fresh[0].Width)
	require.NotEqual(t, got[0].Version, fresh[0].Version)
	stale, err := s.Filter(t.Context(), input, "SOD")
	require.NoError(t, err)
	require.Equal(t, fresh, stale)
	require.EqualValues(t, 4, sod.Load())
	require.EqualValues(t, 1, agency.Load())
}

func TestPortraitFilterSkipsRejectedImagesAndOffsiteRedirects(t *testing.T) {
	const base = "https://sakaba.sod.co.jp/media/images/"
	var calls atomic.Int32
	data := portraitData(t, 160)
	s := NewStore(transportFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}
		switch r.URL.String() {
		case base + "valid":
		case base + "redirect":
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", "https://funstar.jp/wp-content/p.jpg")
		case base + "large":
			resp.ContentLength = 13 << 20
		case base + "missing":
			resp.StatusCode = http.StatusNotFound
		case base + "bad":
			resp.Body = io.NopCloser(bytes.NewReader([]byte("challenge page")))
		default:
			t.Errorf("unexpected redirect or untrusted URL")
		}
		return resp, nil
	}))
	var input []model.ActorImage
	for _, raw := range []string{base + "valid", base + "redirect", base + "large", base + "missing", base + "bad",
		"http://sakaba.sod.co.jp/media/images/a", base + "%2e%2e/a", "https://user@sakaba.sod.co.jp/media/images/a",
		"https://funstar.jp/wp-content/portrait.jpg", "https://c0.jdbstatic.com/images/actor_unknow.jpg"} {
		input = append(input, model.ActorImage{Source: "SOD", URL: raw})
	}
	for range 2 {
		got, err := s.Filter(t.Context(), input, "")
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, base+"valid", got[0].URL)
	}
	require.EqualValues(t, 5, calls.Load())
}
