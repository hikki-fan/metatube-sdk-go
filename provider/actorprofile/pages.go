// Package actorprofile reads public performer profiles independently of movie logins.
package actorprofile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/sync/singleflight"
)

const (
	sodIndex     = "https://sakaba.sod.co.jp/sodcast/"
	funstarIndex = "https://funstar.jp/"
	bitfanIndex  = "https://bitfan.id/owners"
)

var (
	bitfanSite     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*\.bitfan\.id$`)
	errInvalidPage = errors.New("invalid actor profile page")
	errBackoff     = errors.New("actor profile host is in cooldown")
)

// Pages shares the three public directories across actors. Returned documents are read-only.
type Pages struct {
	client   *http.Client
	flight   singleflight.Group
	mu       sync.Mutex
	catalogs map[string]catalog
	next     map[string]time.Time
}

type catalog struct {
	doc     *goquery.Document
	expires time.Time
}

func NewPages(transport http.RoundTripper) *Pages {
	return &Pages{
		client: &http.Client{
			Transport: transport,
			Timeout:   5 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > 3 || req.URL.Host != via[0].URL.Host || !validPage(req.URL) {
					return errInvalidPage
				}
				return nil
			},
		},
		catalogs: make(map[string]catalog),
		next:     make(map[string]time.Time),
	}
}

func (p *Pages) Get(ctx context.Context, raw string) (*goquery.Document, error) {
	u, err := url.Parse(raw)
	if err != nil || !validPage(u) {
		return nil, errInvalidPage
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inflight := p.flight.DoChan(raw, func() (any, error) {
		p.mu.Lock()
		entry := p.catalogs[raw]
		p.mu.Unlock()
		if time.Now().Before(entry.expires) {
			return entry.doc, nil
		}
		doc, err := p.fetch(ctx, u)
		if err == nil && (raw == sodIndex || raw == funstarIndex || raw == bitfanIndex) {
			p.mu.Lock()
			p.catalogs[raw] = catalog{doc: doc, expires: time.Now().Add(2 * time.Hour)}
			p.mu.Unlock()
		}
		return doc, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-inflight:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*goquery.Document), nil
	}
}

func (p *Pages) wait(ctx context.Context, host string) error {
	for {
		p.mu.Lock()
		delay := time.Until(p.next[host])
		if delay <= 0 {
			p.next[host] = time.Now().Add(350 * time.Millisecond)
		}
		p.mu.Unlock()
		switch {
		case delay <= 0:
			return nil
		case delay > time.Second:
			return errBackoff
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (p *Pages) fetch(ctx context.Context, u *url.URL) (*goquery.Document, error) {
	host := u.Host
	if bitfanSite.MatchString(host) {
		host = "bitfan.id"
	}
	if err := p.wait(ctx, host); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errInvalidPage
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set("User-Agent", "MetaTube/1.4 (public actor profiles)")
	resp, err := p.client.Do(req)
	if errors.Is(err, io.EOF) && ctx.Err() == nil {
		if err := p.wait(ctx, host); err != nil {
			return nil, err
		}
		resp, err = p.client.Do(req.Clone(ctx))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("actor profile host %s unavailable", host)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			until := time.Now().Add(time.Minute)
			header := resp.Header.Get("Retry-After")
			if seconds, err := strconv.ParseUint(header, 10, 31); err == nil {
				until = time.Now().Add(time.Duration(seconds) * time.Second)
			} else if date, err := http.ParseTime(header); err == nil {
				until = date
			}
			p.mu.Lock()
			if until.After(p.next[host]) {
				p.next[host] = until
			}
			p.mu.Unlock()
		}
		return nil, fmt.Errorf("actor profile host %s returned HTTP %d", host, resp.StatusCode)
	}
	const limit = 3 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) == 0 || len(body) > limit {
		return nil, errInvalidPage
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, errInvalidPage
	}
	// A challenge page can also return HTTP 200. Never cache it as a directory.
	var selector string
	switch u.String() {
	case sodIndex:
		selector = "li h4"
	case bitfanIndex:
		selector = ".p-owners__siteName"
	case funstarIndex:
		selector = "#actor .list section"
	}
	if selector != "" && doc.Find(selector).Length() == 0 {
		return nil, errInvalidPage
	}
	return doc, nil
}

func validPage(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil && u.Fragment == "" && u.RawQuery == "" &&
		(u.Host == "sakaba.sod.co.jp" || u.Host == "funstar.jp" || u.Host == "bitfan.id" || bitfanSite.MatchString(u.Host))
}
