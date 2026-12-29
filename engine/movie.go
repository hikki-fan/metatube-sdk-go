package engine

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm/clause"

	"github.com/metatube-community/metatube-sdk-go/collection/sets"
	"github.com/metatube-community/metatube-sdk-go/collection/slices"
	"github.com/metatube-community/metatube-sdk-go/common/comparer"
	"github.com/metatube-community/metatube-sdk-go/common/number"
	"github.com/metatube-community/metatube-sdk-go/database"
	"github.com/metatube-community/metatube-sdk-go/engine/providerid"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/javdb"
)

type movieSearcherContext interface {
	SearchMovieContext(ctx context.Context, keyword string) ([]*model.MovieSearchResult, error)
}

type movieInfoByURLContext interface {
	GetMovieInfoByURLContext(ctx context.Context, rawURL string) (*model.MovieInfo, error)
}

type movieInfoByIDContext interface {
	GetMovieInfoByIDContext(ctx context.Context, id string) (*model.MovieInfo, error)
}

type movieCastByIDContext interface {
	GetMovieCastByIDContext(ctx context.Context, id string) (*model.MovieInfo, error)
}

func (e *Engine) searchMovieFromDB(keyword, rawID string, provider mt.MovieProvider) (results []*model.MovieSearchResult, err error) {
	var infos []*model.MovieInfo
	tx := e.db.
		Where("number = ? COLLATE NOCASE", keyword).
		Or(database.MovieSearchID(rawID, keyword))
	if alt, ok := number.WesternYearAlternate(keyword); ok {
		tx = tx.Or("number = ? COLLATE NOCASE", alt)
	}
	if provider == nil {
		err = tx.Find(&infos).Error
	} else {
		err = e.db.
			Where("provider = ?", provider.Name()).
			Where(tx).
			Find(&infos).Error
	}
	if err == nil {
		for _, info := range infos {
			if !info.IsValid() {
				// normally it is valid, but just in case.
				continue
			}
			results = append(results, info.ToSearchResult())
		}
	}
	return
}

func (e *Engine) searchMovie(keyword string, provider mt.MovieProvider, fallbackID string) (results []*model.MovieSearchResult, err error) {
	return e.searchMovieContext(context.Background(), keyword, provider, fallbackID)
}

func (e *Engine) searchMovieContext(ctx context.Context, keyword string, provider mt.MovieProvider, fallbackID string) (results []*model.MovieSearchResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Regular keyword searching.
	if searcher, ok := provider.(mt.MovieSearcher); ok {
		if keyword = searcher.NormalizeMovieKeyword(keyword); keyword == "" {
			return nil, mt.ErrInvalidKeyword
		}
		if fallbackID != "" {
			defer func() {
				if innerResults, innerErr := e.searchMovieFromDB(keyword, fallbackID, provider);
				// ignore DB query error.
				innerErr == nil && len(innerResults) > 0 {
					// overwrite error.
					err = nil
					// update results.
					msr := sets.NewOrderedSetWithHash(func(v *model.MovieSearchResult) string { return v.Provider + v.ID })
					msr.Add(results...)
					msr.Add(innerResults...)
					results = msr.AsSlice()
				}
			}()
		}
		if ctxSearcher, ok := provider.(movieSearcherContext); ok {
			return ctxSearcher.SearchMovieContext(ctx, keyword)
		}
		return searcher.SearchMovie(keyword)
	}
	// Fallback to movie info querying.
	info, err := e.getMovieInfoByProviderIDContext(ctx, provider, keyword, true)
	if err != nil {
		return nil, err
	}
	return []*model.MovieSearchResult{info.ToSearchResult()}, nil
}

func (e *Engine) SearchMovie(keyword, name string, fallback bool) ([]*model.MovieSearchResult, error) {
	return e.SearchMovieContext(context.Background(), keyword, name, fallback)
}

func (e *Engine) SearchMovieContext(ctx context.Context, keyword, name string, fallback bool) ([]*model.MovieSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var fallbackID string
	if fallback {
		fallbackID = strings.TrimSpace(keyword)
	}
	if keyword = number.Trim(keyword); keyword == "" {
		return nil, mt.ErrInvalidKeyword
	}
	provider, err := e.GetMovieProviderByName(name)
	if err != nil {
		return nil, err
	}
	return e.searchMovieContext(ctx, keyword, provider, fallbackID)
}

func (e *Engine) searchMovieAll(keyword string) (results []*model.MovieSearchResult, err error) {
	return e.searchMovieAllContext(context.Background(), keyword)
}

func (e *Engine) searchMovieAllContext(ctx context.Context, keyword string) (results []*model.MovieSearchResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	type response struct {
		Results   []*model.MovieSearchResult
		Error     error
		Provider  mt.MovieProvider
		StartTime time.Time
		EndTime   time.Time
	}
	respCh := make(chan response)

	var wg sync.WaitGroup
	for _, provider := range e.movieProviders.Iterator() {
		wg.Add(1)
		// Goroutine started time.
		startTime := time.Now()
		// Async searching.
		go func(provider mt.MovieProvider) {
			defer wg.Done()
			innerResults, innerErr := e.searchMovieContext(ctx, keyword, provider, "")
			respCh <- response{
				Results:   innerResults,
				Error:     innerErr,
				Provider:  provider,
				StartTime: startTime,
				EndTime:   time.Now(),
			}
		}(provider)
	}
	go func() {
		wg.Wait()
		// notify when all searching tasks done.
		close(respCh)
	}()

	ds := make([]string, 0, e.movieProviders.Len())
	// response channel.
	for resp := range respCh {
		ds = append(ds, func(a, b, c any) string {
			if c == nil {
				c = "no error"
			}
			return fmt.Sprintf("%s(%s):<%v>", a, b, c)
		}(
			resp.Provider.Name(),
			resp.EndTime.Sub(resp.StartTime),
			resp.Error,
		))

		if resp.Error != nil {
			continue
		}
		results = append(results, resp.Results...)
	}

	e.logger.Printf("Search keyword %s: %s", keyword, strings.Join(ds, " | "))
	return
}

// SearchMovieAll searches the keyword from all providers.
func (e *Engine) SearchMovieAll(keyword string, fallback bool) ([]*model.MovieSearchResult, error) {
	return e.SearchMovieAllContext(context.Background(), keyword, fallback)
}

// SearchMovieAllContext searches the keyword from all providers with request context propagation.
func (e *Engine) SearchMovieAllContext(ctx context.Context, keyword string, fallback bool) (results []*model.MovieSearchResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rawID := strings.TrimSpace(keyword)
	if keyword = number.Trim(keyword); keyword == "" {
		return nil, mt.ErrInvalidKeyword
	}

	defer func() {
		if err != nil {
			return
		}
		if len(results) == 0 {
			err = mt.ErrInfoNotFound
			return
		}
		// remove duplicate results, if any.
		msr := sets.NewOrderedSetWithHash(func(v *model.MovieSearchResult) string { return v.Provider + v.ID })
		msr.Add(results...)
		results = msr.AsSlice()
		// post-processing
		ps := new(slices.WeightedSlice[*model.MovieSearchResult, float64])
		for _, result := range results {
			if !result.IsValid() /* validation check */ {
				continue
			}
			if _, err := e.GetMovieProviderByName(result.Provider); err != nil {
				e.logger.Printf("ignore provider %s as not found", result.Provider)
				continue
			}
			score := comparer.Compare(keyword, result.Number)
			if number.WesternEquivalent(keyword, result.Number) {
				score = 1
			}
			priority := score *
				e.MustGetMovieProviderByName(result.Provider).Priority()
			if result.Provider == javdb.Name && strings.EqualFold(result.Number, keyword) {
				priority = math.MaxFloat64
			}
			ps.Append(result, priority)
		}
		// Stable sorting preserves ties among exact JavDB hits.
		results = ps.SortFunc(sort.Stable).Slice()
	}()

	if fallback /* query database for missing results  */ {
		defer func() {
			if innerResults, innerErr := e.searchMovieFromDB(keyword, rawID, nil);
			// ignore DB query error.
			innerErr == nil && len(innerResults) > 0 {
				// overwrite error.
				err = nil
				// append results.
				results = append(results, innerResults...)
			}
		}()
	}

	results, err = e.searchMovieAllContext(ctx, keyword)
	return
}

func (e *Engine) getMovieInfoFromDB(provider mt.MovieProvider, id string) (*model.MovieInfo, error) {
	info := &model.MovieInfo{}
	err := e.db. // Exact match here.
			Where("provider = ?", provider.Name()).
			Where(database.MetadataID(provider.Name(), id)).
			First(info).Error
	return info, err
}

func (e *Engine) getMovieInfoWithCallback(ctx context.Context, provider mt.MovieProvider, id string, lazy bool, callback func() (*model.MovieInfo, error)) (info *model.MovieInfo, err error) {
	defer func() {
		// metadata validation check.
		if err == nil && (info == nil || !info.IsValid()) {
			err = mt.ErrIncompleteMetadata
		}
	}()
	// Query DB first (by id).
	if lazy {
		if info, err = e.getMovieInfoFromDB(provider, id); err == nil && info.IsValid() {
			e.backfillCast(info, func() (*model.MovieInfo, error) {
				return e.fetchCastByID(ctx, provider, id)
			})
			return // ignore DB query error.
		}
	}
	info, err = callback()
	if provider.Name() == "JavDB" {
		if err == nil && (info == nil || !info.IsValid() || info.Provider != provider.Name() || info.ID != id) {
			err = mt.ErrIncompleteMetadata
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if saved, dbErr := e.getMovieInfoFromDB(provider, id); dbErr == nil && saved.IsValid() {
				return saved, nil
			}
			return nil, err
		}
	}
	if err == nil && info != nil && info.IsValid() {
		if info.Provider == "JavDB" || info.Provider == "FANZA" {
			now := time.Now()
			info.CastCheckedAt = &now
		}
		e.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(info)
	}
	return info, err
}

func (e *Engine) javdbMovieURL(jdb *javdb.JavDB, id string) string {
	if binding, ok := jdb.CookieCloudBinding(); ok && strings.TrimSpace(binding.Origin) != "" {
		return strings.TrimRight(strings.TrimSpace(binding.Origin), "/") + "/v/" + id
	}
	if e != nil && e.movieProviderConfigs != nil {
		if cfg, ok := e.movieProviderConfigs.Get(javdb.Name); ok && cfg != nil {
			for _, key := range []string{"base_url", "javdb_base_url"} {
				if cfg.Has(key) {
					if val, err := cfg.GetString(key); err == nil && strings.TrimSpace(val) != "" {
						return strings.TrimRight(strings.TrimSpace(val), "/") + "/v/" + id
					}
				}
			}
		}
	}
	base := "https://javdb.com"
	if u := jdb.URL(); u != nil && u.String() != "" {
		base = strings.TrimRight(u.String(), "/")
	}
	return base + "/v/" + id
}

func (e *Engine) getMovieInfoByProviderID(provider mt.MovieProvider, id string, lazy bool) (*model.MovieInfo, error) {
	return e.getMovieInfoByProviderIDContext(context.Background(), provider, id, lazy)
}

func (e *Engine) getMovieInfoByProviderIDContext(ctx context.Context, provider mt.MovieProvider, id string, lazy bool) (*model.MovieInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if id = provider.NormalizeMovieID(id); id == "" {
		return nil, mt.ErrInvalidID
	}
	return e.getMovieInfoWithCallback(ctx, provider, id, lazy, func() (*model.MovieInfo, error) {
		return e.fetchMovieByID(ctx, provider, id)
	})
}

func (e *Engine) fetchCastByID(ctx context.Context, provider mt.MovieProvider, id string) (*model.MovieInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if p, ok := provider.(movieCastByIDContext); ok {
		return p.GetMovieCastByIDContext(ctx, id)
	}
	return e.fetchMovieByID(ctx, provider, id)
}

func (e *Engine) fetchMovieByID(ctx context.Context, provider mt.MovieProvider, id string) (*model.MovieInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ctxProvider, ok := provider.(movieInfoByIDContext); ok {
		return ctxProvider.GetMovieInfoByIDContext(ctx, id)
	}
	if jdb, ok := provider.(*javdb.JavDB); ok {
		return jdb.GetMovieInfoByURLContext(ctx, e.javdbMovieURL(jdb, id))
	}
	return provider.GetMovieInfoByID(id)
}

func (e *Engine) GetMovieInfoByProviderID(pid providerid.ProviderID, lazy bool) (*model.MovieInfo, error) {
	return e.GetMovieInfoByProviderIDContext(context.Background(), pid, lazy)
}

func (e *Engine) GetMovieInfoByProviderIDContext(ctx context.Context, pid providerid.ProviderID, lazy bool) (*model.MovieInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider, err := e.GetMovieProviderByName(pid.Provider)
	if err != nil {
		return nil, err
	}
	return e.getMovieInfoByProviderIDContext(ctx, provider, pid.ID, lazy)
}

func (e *Engine) getMovieInfoByProviderURL(provider mt.MovieProvider, rawURL string, lazy bool) (*model.MovieInfo, error) {
	return e.getMovieInfoByProviderURLContext(context.Background(), provider, rawURL, lazy)
}

func (e *Engine) getMovieInfoByProviderURLContext(ctx context.Context, provider mt.MovieProvider, rawURL string, lazy bool) (*model.MovieInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id, err := provider.ParseMovieIDFromURL(rawURL)
	switch {
	case err != nil:
		return nil, err
	case id == "":
		return nil, mt.ErrInvalidURL
	}
	return e.getMovieInfoWithCallback(ctx, provider, id, lazy, func() (*model.MovieInfo, error) {
		if ctxProvider, ok := provider.(movieInfoByURLContext); ok {
			return ctxProvider.GetMovieInfoByURLContext(ctx, rawURL)
		}
		return provider.GetMovieInfoByURL(rawURL)
	})
}

func (e *Engine) GetMovieInfoByURL(rawURL string, lazy bool) (*model.MovieInfo, error) {
	return e.GetMovieInfoByURLContext(context.Background(), rawURL, lazy)
}

func (e *Engine) GetMovieInfoByURLContext(ctx context.Context, rawURL string, lazy bool) (*model.MovieInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider, err := e.GetMovieProviderByURL(rawURL)
	if err != nil {
		return nil, err
	}
	return e.getMovieInfoByProviderURLContext(ctx, provider, rawURL, lazy)
}
