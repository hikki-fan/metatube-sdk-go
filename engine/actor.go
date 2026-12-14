package engine

import (
	"context"
	goerr "errors"
	"fmt"
	"sort"
	"sync"

	"golang.org/x/text/language"
	"gorm.io/gorm/clause"

	"github.com/metatube-community/metatube-sdk-go/collection/sets"
	"github.com/metatube-community/metatube-sdk-go/collection/slices"
	"github.com/metatube-community/metatube-sdk-go/common/comparer"
	"github.com/metatube-community/metatube-sdk-go/common/parser"
	"github.com/metatube-community/metatube-sdk-go/database"
	"github.com/metatube-community/metatube-sdk-go/engine/providerid"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/gfriends"
)

type actorSearcherContext interface {
	SearchActorContext(ctx context.Context, keyword string) ([]*model.ActorSearchResult, error)
}

type actorInfoByURLContext interface {
	GetActorInfoByURLContext(ctx context.Context, rawURL string) (*model.ActorInfo, error)
}

type actorInfoByIDContext interface {
	GetActorInfoByIDContext(ctx context.Context, id string) (*model.ActorInfo, error)
}

func (e *Engine) searchActorFromDB(keyword string, provider mt.Provider) (results []*model.ActorSearchResult, err error) {
	var infos []*model.ActorInfo
	if err = e.db.
		Where("provider = ? AND name = ? COLLATE NOCASE",
			provider.Name(), keyword).
		Find(&infos).Error; err == nil {
		for _, info := range infos {
			if !info.IsValid() {
				continue
			}
			results = append(results, info.ToSearchResult())
		}
	}
	return
}

func (e *Engine) searchActor(keyword string, provider mt.Provider, fallback bool) ([]*model.ActorSearchResult, error) {
	return e.searchActorContext(context.Background(), keyword, provider, fallback)
}

func (e *Engine) searchActorContext(ctx context.Context, keyword string, provider mt.Provider, fallback bool) ([]*model.ActorSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	innerSearch := func(searchCtx context.Context, keyword string) (results []*model.ActorSearchResult, err error) {
		if provider.Name() == gfriends.Name {
			return provider.(mt.ActorSearcher).SearchActor(keyword)
		}
		if searcher, ok := provider.(mt.ActorSearcher); ok {
			defer func() {
				if err != nil || len(results) == 0 {
					return // ignore error or empty.
				}
				const minSimilarity = 0.3
				var exact *model.ActorSearchResult
				if provider.Name() == javDBActorProviderName {
					exact = uniqueMatchingActor(results, []string{keyword})
				}
				ps := new(slices.WeightedSlice[*model.ActorSearchResult, float64])
				for _, result := range results {
					if exact != nil && result == exact {
						ps.Append(result, 1)
					} else if similarity := comparer.Compare(result.Name, keyword); similarity >= minSimilarity {
						ps.Append(result, similarity)
					}
				}
				results = ps.SortFunc(sort.Stable).Slice() // replace results.
			}()
			if fallback {
				defer func() {
					if innerResults, innerErr := e.searchActorFromDB(keyword, provider);
					// ignore DB query error.
					innerErr == nil && len(innerResults) > 0 {
						// overwrite error.
						err = nil
						// update results.
						asr := sets.NewOrderedSetWithHash(func(v *model.ActorSearchResult) string { return v.Provider + v.ID })
						// unlike movie searching, we want search results go first
						// than DB data here, so we add results later than DB results.
						asr.Add(innerResults...)
						asr.Add(results...)
						results = asr.AsSlice()
					}
				}()
			}
			if ctxSearcher, ok := provider.(actorSearcherContext); ok {
				return ctxSearcher.SearchActorContext(searchCtx, keyword)
			}
			return searcher.SearchActor(keyword)
		}
		// All providers should implement the ActorSearcher interface.
		return nil, mt.ErrInfoNotFound
	}
	names := parser.ParseActorNames(keyword)
	if len(names) == 0 {
		return nil, mt.ErrInvalidKeyword
	}

	searchCtx := ctx
	var cancel context.CancelFunc
	if provider.Name() == javDBActorProviderName {
		// 演员多关键词搜索共享同一 JavDB 恢复预算。
		searchCtx, cancel = e.withJavDBRecoveryBudget(ctx)
		defer cancel()
	}

	var (
		results []*model.ActorSearchResult
		errors  []error
	)
	for _, name := range names {
		if err := searchCtx.Err(); err != nil {
			errors = append(errors, err)
			break
		}
		innerResults, innerErr := innerSearch(searchCtx, name)
		if innerErr != nil &&
			// ignore InfoNotFound error.
			!goerr.Is(innerErr, mt.ErrInfoNotFound) {
			// add error to chain and handle it later.
			errors = append(errors, innerErr)
			if provider.Name() == javDBActorProviderName && isJavDBSessionRecoveryTerminalError(innerErr) {
				break
			}
			continue
		}
		results = append(results, innerResults...)
	}
	if len(results) == 0 {
		if len(errors) > 0 {
			return nil, fmt.Errorf("search errors: %w", goerr.Join(errors...))
		}
		return nil, mt.ErrInfoNotFound
	}
	return results, nil
}

func (e *Engine) SearchActor(keyword, name string, fallback bool) ([]*model.ActorSearchResult, error) {
	return e.SearchActorContext(context.Background(), keyword, name, fallback)
}

func (e *Engine) SearchActorContext(ctx context.Context, keyword, name string, fallback bool) ([]*model.ActorSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider, err := e.GetActorProviderByName(name)
	if err != nil {
		return nil, err
	}
	return e.searchActorContext(ctx, keyword, provider, fallback)
}

func (e *Engine) SearchActorAll(keyword string, fallback bool) ([]*model.ActorSearchResult, error) {
	return e.SearchActorAllContext(context.Background(), keyword, fallback)
}

func (e *Engine) SearchActorAllContext(ctx context.Context, keyword string, fallback bool) (results []*model.ActorSearchResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, provider := range e.actorProviders.Iterator() {
		wg.Add(1)
		go func(provider mt.ActorProvider) {
			defer wg.Done()
			if innerResults, innerErr := e.searchActorContext(ctx, keyword, provider, fallback); innerErr == nil {
				for _, result := range innerResults {
					if result.IsValid() /* validation check */ {
						mu.Lock()
						results = append(results, result)
						mu.Unlock()
					}
				}
			} // ignore error
		}(provider)
	}
	wg.Wait()

	sort.SliceStable(results, func(i, j int) bool {
		return e.MustGetActorProviderByName(results[i].Provider).Priority() >
			e.MustGetActorProviderByName(results[j].Provider).Priority()
	})
	return
}

func (e *Engine) getActorInfoFromDB(provider mt.ActorProvider, id string) (*model.ActorInfo, error) {
	info := &model.ActorInfo{}
	err := e.db. // Exact match here.
			Where("provider = ?", provider.Name()).
			Where(database.MetadataID(provider.Name(), id)).
			First(info).Error
	return info, err
}

func (e *Engine) getActorInfoWithCallback(provider mt.ActorProvider, id string, lazy bool, callback func() (*model.ActorInfo, error)) (info *model.ActorInfo, err error) {
	return e.getActorInfoWithCallbackContext(context.Background(), provider, id, lazy, callback)
}

func (e *Engine) getActorInfoWithCallbackContext(ctx context.Context, provider mt.ActorProvider, id string, lazy bool, callback func() (*model.ActorInfo, error)) (info *model.ActorInfo, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	defer func() {
		// metadata validation check.
		if err == nil && (info == nil || !info.IsValid()) {
			err = mt.ErrIncompleteMetadata
		}
	}()
	if provider.Name() == gfriends.Name {
		return provider.GetActorInfoByID(id)
	}
	defer func() {
		// gfriends actor image injection for JAV actor providers.
		if err == nil && info != nil && provider.Language() == language.Japanese {
			if gInfo, gErr := e.MustGetActorProviderByName(gfriends.Name).GetActorInfoByID(info.Name); gErr == nil && len(gInfo.Images) > 0 {
				info.Images = append(gInfo.Images, info.Images...)
			}
		}
	}()
	// Query DB first (by id).
	if lazy {
		if info, err = e.getActorInfoFromDB(provider, id); err == nil && info.IsValid() {
			if e.enrichActorInfoContext(ctx, info, false) {
				// Keep the primary provider identity and persist only the merged
				// actor fields. Gfriends image injection remains response-only.
				e.db.Clauses(clause.OnConflict{
					UpdateAll: true,
				}).Create(info) // ignore error
			}
			return
		}
	}
	// Delayed info auto-save.
	defer func() {
		if err == nil && info.IsValid() {
			// Make sure we save the original info here.
			e.db.Clauses(clause.OnConflict{
				UpdateAll: true,
			}).Create(info) // ignore error
		}
	}()
	info, err = callback()
	if err == nil {
		// A forced/fresh fetch always retries the supplement provider. This is
		// what makes a metadata refresh pick up newly available JavDB aliases
		// or images.
		e.enrichActorInfoContext(ctx, info, true)
	}
	return
}

func (e *Engine) getActorInfoByProviderID(provider mt.ActorProvider, id string, lazy bool) (*model.ActorInfo, error) {
	return e.getActorInfoByProviderIDContext(context.Background(), provider, id, lazy)
}

func (e *Engine) getActorInfoByProviderIDContext(ctx context.Context, provider mt.ActorProvider, id string, lazy bool) (*model.ActorInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if id = provider.NormalizeActorID(id); id == "" {
		return nil, mt.ErrInvalidID
	}
	return e.getActorInfoWithCallbackContext(ctx, provider, id, lazy, func() (*model.ActorInfo, error) {
		if ctxProvider, ok := provider.(actorInfoByIDContext); ok {
			return ctxProvider.GetActorInfoByIDContext(ctx, id)
		}
		return provider.GetActorInfoByID(id)
	})
}

func (e *Engine) GetActorInfoByProviderID(pid providerid.ProviderID, lazy bool) (*model.ActorInfo, error) {
	return e.GetActorInfoByProviderIDContext(context.Background(), pid, lazy)
}

func (e *Engine) GetActorInfoByProviderIDContext(ctx context.Context, pid providerid.ProviderID, lazy bool) (*model.ActorInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider, err := e.GetActorProviderByName(pid.Provider)
	if err != nil {
		return nil, err
	}
	return e.getActorInfoByProviderIDContext(ctx, provider, pid.ID, lazy)
}

func (e *Engine) getActorInfoByProviderURL(provider mt.ActorProvider, rawURL string, lazy bool) (*model.ActorInfo, error) {
	return e.getActorInfoByProviderURLContext(context.Background(), provider, rawURL, lazy)
}

func (e *Engine) getActorInfoByProviderURLContext(ctx context.Context, provider mt.ActorProvider, rawURL string, lazy bool) (*model.ActorInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id, err := provider.ParseActorIDFromURL(rawURL)
	switch {
	case err != nil:
		return nil, err
	case id == "":
		return nil, mt.ErrInvalidURL
	}
	return e.getActorInfoWithCallbackContext(ctx, provider, id, lazy, func() (*model.ActorInfo, error) {
		if ctxProvider, ok := provider.(actorInfoByURLContext); ok {
			return ctxProvider.GetActorInfoByURLContext(ctx, rawURL)
		}
		return provider.GetActorInfoByURL(rawURL)
	})
}

func (e *Engine) GetActorInfoByURL(rawURL string, lazy bool) (*model.ActorInfo, error) {
	return e.GetActorInfoByURLContext(context.Background(), rawURL, lazy)
}

func (e *Engine) GetActorInfoByURLContext(ctx context.Context, rawURL string, lazy bool) (*model.ActorInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider, err := e.GetActorProviderByURL(rawURL)
	if err != nil {
		return nil, err
	}
	return e.getActorInfoByProviderURLContext(ctx, provider, rawURL, lazy)
}
