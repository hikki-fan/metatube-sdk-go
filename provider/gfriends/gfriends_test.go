package gfriends

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/common/fetch"
	"github.com/metatube-community/metatube-sdk-go/provider/internal/testkit"
)

type indexTransport struct {
	body  string
	calls atomic.Int32
}

func (s *indexTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls.Add(1)
	return &http.Response{Request: req, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(s.body))}, nil
}

func TestDirectoryRefreshIsAtomic(t *testing.T) {
	original := _fetcher
	t.Cleanup(func() { _fetcher = original })
	transport := &indexTransport{body: `{"Content":{"A":{"Actor.jpg":"first.jpg"},"B":{"Actor.jpg":"second.jpg"}}}`}
	_fetcher = fetch.Default(&fetch.Config{Transport: transport})
	tree := newFileTree(time.Hour)
	var group sync.WaitGroup
	results := make([][]string, 8)
	for i := range results {
		group.Go(func() { results[i], _ = tree.query("Actor") })
	}
	group.Wait()
	require.EqualValues(t, 1, transport.calls.Load())
	for _, images := range results {
		require.Len(t, images, 2)
		require.Contains(t, images[0], "/B/second.jpg")
	}
	transport.body = `{"Content":{"C":null}}`
	tree.next = time.Time{}
	stale, err := tree.query("Actor")
	require.Error(t, err)
	require.Equal(t, results[0], stale)
	_, err = tree.query("Other")
	require.Error(t, err)
	require.EqualValues(t, 2, transport.calls.Load())

	transport.body = `{"Content":{"C":{"Other.jpg":"other.jpg"}}}`
	tree.next = time.Time{}
	gone, err := tree.query("Actor")
	require.NoError(t, err)
	require.Empty(t, gone)
}

func TestGfriends_GetActorInfoByID(t *testing.T) {
	testkit.Test(t, New, []string{
		"小澤マリア",
		"小松凛花",
		"谷あづさ",
		"若宮はずき",
	})
}

func TestGfriends_GetActorInfoByURL(t *testing.T) {
	testkit.Test(t, New, []string{
		"https://github.com/gfriends/gfriends?gfriends-id=%E5%B0%8F%E6%9D%BE%E5%87%9B%E8%8A%B1",
		"https://github.com/gfriends/gfriends?gfriends-id=%E8%B0%B7%E3%81%82%E3%81%A5%E3%81%95",
	})
}

func TestGfriends_SearchActor(t *testing.T) {
	testkit.Test(t, New, []string{
		"美竹すず",
	})
}
