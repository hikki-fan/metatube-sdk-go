// Package actorimage validates, caches, and ranks portraits from public actor profiles.
package actorimage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"golang.org/x/sync/singleflight"

	"github.com/metatube-community/metatube-sdk-go/collection/sets"
	"github.com/metatube-community/metatube-sdk-go/imageutil"
	"github.com/metatube-community/metatube-sdk-go/model"
)

var errInvalidPhoto = errors.New("invalid portrait")

// Candidate retains only compact features and metadata, never the decoded image.
type Candidate struct {
	Image model.ActorImage
	Hash  uint64
	Score float64
}

type photo struct {
	candidate Candidate
	data      []byte
}

type Store struct {
	client  *http.Client
	cache   *ttlcache.Cache[string, *photo]
	flights singleflight.Group
	slots   chan struct{}
}

func NewStore(transport http.RoundTripper) *Store {
	return &Store{
		client: &http.Client{
			Transport: transport,
			Timeout:   5 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > 3 || req.URL.Host != via[0].URL.Host || Origin(req.URL.String()) == "" {
					return errInvalidPhoto
				}
				return nil
			},
		},
		cache: ttlcache.New[string, *photo](
			ttlcache.WithDisableTouchOnHit[string, *photo](),
			ttlcache.WithCapacity[string, *photo](1024),
			ttlcache.WithMaxCost(64<<20, func(item ttlcache.CostItem[string, *photo]) uint64 {
				return uint64(len(item.Value.data) + len(item.Key) + 256)
			}),
		),
		slots: make(chan struct{}, 3),
	}
}

// Origin limits the anonymous client to known public portrait hosts and paths.
func Origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || path.Clean(u.Path) != u.Path || strings.Contains(u.Path, "\\") {
		return ""
	}
	switch u.Host {
	case "c0.jdbstatic.com", "c1.jdbstatic.com", "tp.spfcas.com", "tp.mllsh.com":
		if strings.HasPrefix(u.Path, "/avatars/") || strings.HasPrefix(u.Path, "/rhe951l4q/avatars/") {
			return "JavDBActor"
		}
	case "raw.githubusercontent.com":
		if strings.HasPrefix(u.Path, "/gfriends/gfriends/master/Content/") {
			return "Gfriends"
		}
	case "www.av-league.com", "av-league.com":
		if strings.HasPrefix(u.Path, "/image/") {
			return "AV-LEAGUE"
		}
	case "awsimgsrc.dmm.co.jp", "pics.dmm.co.jp":
		if strings.Contains(u.Path, "/actjpgs/") {
			return "FANZA"
		}
	case "sakaba.sod.co.jp":
		if strings.HasPrefix(u.Path, "/media/images/") {
			return "SOD"
		}
	case "funstar.jp", "www.funstar.jp":
		if strings.HasPrefix(u.Path, "/wp-content/") {
			return "Funstar"
		}
	case "bitfan-id.s3.ap-northeast-1.amazonaws.com", "bitfan-id.s3.amazonaws.com":
		if strings.HasPrefix(u.Path, "/store/") {
			return "Bitfan"
		}
	case "s3.ap-northeast-1.amazonaws.com":
		if strings.HasPrefix(u.Path, "/bitfan-id/store/") {
			return "Bitfan"
		}
	}
	return ""
}

func (s *Store) get(ctx context.Context, raw string, refresh bool) (*photo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	origin := Origin(raw)
	if origin == "" {
		return nil, errInvalidPhoto
	}
	if !refresh {
		if item := s.cache.Get(raw); item != nil {
			if len(item.Value().data) == 0 {
				return nil, errInvalidPhoto
			}
			return item.Value(), nil
		}
	}
	wait := s.flights.DoChan(raw, func() (any, error) {
		// One disconnected consumer must not cancel another caller's concurrent lookup.
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-fetchCtx.Done():
			return nil, fetchCtx.Err()
		}
		result, err := s.fetch(fetchCtx, origin, raw)
		if err != nil {
			log.Printf("[actor-image] source=%s status=rejected reason=%s", origin, err)
			if old := s.cache.Get(raw); old != nil && len(old.Value().data) > 0 {
				return old.Value(), nil
			}
			s.cache.Set(raw, &photo{}, time.Minute)
			return nil, errInvalidPhoto
		}
		meta := result.candidate.Image
		log.Printf("[actor-image] source=%s status=decoded width=%d height=%d version=%s", origin, meta.Width, meta.Height, meta.Version)
		s.cache.Set(raw, result, 6*time.Hour)
		return result, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-wait:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*photo), nil
	}
}

func (s *Store) fetch(ctx context.Context, origin, raw string) (*photo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, errInvalidPhoto
	}
	req.Header.Set("Accept", "image/*")
	req.Header.Set("User-Agent", "MetaTube/1.4 (public actor profiles)")
	if origin == "JavDBActor" {
		req.Header.Set("Referer", "https://javdb.com/")
	}
	resp, err := s.client.Do(req)
	if errors.Is(err, io.EOF) && ctx.Err() == nil {
		resp, err = s.client.Do(req.Clone(ctx))
	}
	if err != nil {
		return nil, errors.New("connection_failed")
	}
	defer resp.Body.Close()
	const limit = 12 << 20
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(http.StatusText(resp.StatusCode))
	}
	if resp.ContentLength > limit {
		return nil, errors.New("oversized")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || len(data) == 0 {
		return nil, errInvalidPhoto
	}
	if origin == "JavDBActor" {
		stream, err := imageutil.JavDBImageReader(bytes.NewReader(data))
		if err != nil {
			return nil, errInvalidPhoto
		}
		data, err = io.ReadAll(stream)
		if err != nil {
			return nil, errInvalidPhoto
		}
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 48 || cfg.Height < 48 || int64(cfg.Width)*int64(cfg.Height) > 32_000_000 || max(cfg.Width, cfg.Height) > 12000 {
		return nil, errInvalidPhoto
	}
	img, _, err := imageutil.Decode(bytes.NewReader(data))
	if err != nil || img.Bounds().Dx() != cfg.Width || img.Bounds().Dy() != cfg.Height {
		return nil, errInvalidPhoto
	}
	hash, score, ok := Measure(img)
	if !ok {
		return nil, errors.New("placeholder_or_invalid_geometry")
	}
	id := sha256.Sum256(data)
	meta := model.ActorImage{Source: origin, URL: raw, Width: cfg.Width, Height: cfg.Height, Version: hex.EncodeToString(id[:12])}
	return &photo{candidate: Candidate{Image: meta, Hash: hash, Score: score}, data: data}, nil
}

// Filter shares successful downloads with the image handler. Preserve input order for ties.
func (s *Store) Filter(ctx context.Context, input []model.ActorImage, refresh string) ([]model.ActorImage, error) {
	unique := sets.NewOrderedSetWithHash(func(item model.ActorImage) string { return item.URL })
	for _, item := range input {
		if origin := Origin(item.URL); origin != "" && origin == item.Source {
			unique.Add(item)
		}
	}
	candidates := unique.AsSlice()
	results := make([]Candidate, len(candidates))
	var wg sync.WaitGroup
	for i, item := range candidates {
		wg.Go(func() {
			p, err := s.get(ctx, item.URL, refresh == "*" || refresh == item.Source)
			if err == nil {
				results[i] = p.candidate
				results[i].Image.Source = item.Source
			}
		})
	}
	wg.Wait()
	ready := results[:0]
	seen := make(map[string]bool, len(results))
	for _, r := range results {
		if r.Image.URL != "" && !seen[r.Image.Version] {
			seen[r.Image.Version] = true
			ready = append(ready, r)
		}
	}
	if len(ready) == 0 {
		return []model.ActorImage{}, ctx.Err()
	}
	return Rank(ready), nil
}

func (s *Store) Image(ctx context.Context, raw string) (image.Image, error) {
	p, err := s.get(ctx, raw, false)
	if err != nil {
		return nil, err
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	img, _, err := imageutil.Decode(bytes.NewReader(p.data))
	return img, err
}
