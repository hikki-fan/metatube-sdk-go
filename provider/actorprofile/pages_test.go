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
)

type pageTransport func(*http.Request) (*http.Response, error)

func (f pageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCatalogIsolationAndCooldown(t *testing.T) {
	var calls atomic.Int32
	p := NewPages(pageTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected credentials")
		}
		r := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("<li><h4>Test</h4></li>")), Request: req}
		switch req.URL.Host {
		case "funstar.jp":
			r.StatusCode = 429
			r.Header.Set("Retry-After", "180")
		case "bitfan.id":
			r.StatusCode = 302
			r.Header.Set("Location", "https://example.org/")
		}
		return r, nil
	}))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			doc, err := p.Get(t.Context(), sodIndex)
			if err != nil || doc.Find("h4").Text() != "Test" {
				t.Error("missing catalog")
			}
		})
	}
	wg.Wait()
	_, err := p.Get(t.Context(), sodIndex)
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
	for _, raw := range []string{"http://funstar.jp/", "https://u@bitfan.id/", "https://unknown.bitfan.id.example.org/", "https://bitfan.id:443/", "https://127.0.0.1/"} {
		_, err = p.Get(t.Context(), raw)
		require.ErrorIs(t, err, errInvalidPage)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = p.Get(ctx, funstarIndex)
	require.ErrorIs(t, err, context.Canceled)
	_, err = p.Get(t.Context(), funstarIndex)
	require.Error(t, err)
	_, err = p.Get(t.Context(), funstarIndex)
	require.ErrorIs(t, err, errBackoff)
	_, err = p.Get(t.Context(), bitfanIndex)
	require.Error(t, err)
	require.EqualValues(t, 3, calls.Load())
}

func TestDirectoryChallengeDoesNotReplaceRealResults(t *testing.T) {
	calls := 0
	p := NewPages(pageTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		body := "<title>One moment, please...</title>"
		if calls > 1 {
			body = "<li><h4>Actor</h4></li>"
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	_, err := p.Get(t.Context(), sodIndex)
	require.ErrorIs(t, err, errInvalidPage)
	doc, err := p.Get(t.Context(), sodIndex)
	require.NoError(t, err)
	require.Equal(t, "Actor", doc.Find("h4").Text())
}
