package engine

import (
	"context"
	"errors"
	"image"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/language"
	"gorm.io/gorm"

	"github.com/metatube-community/metatube-sdk-go/actorimage"
	"github.com/metatube-community/metatube-sdk-go/engine/providerid"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/gfriends"
)

// ActorSupplementSource returns verified records, or an empty successful result to revoke them.
// Implement provider.Provider and provider.Fetcher to serve primary images with source-specific headers.
type ActorSupplementSource interface {
	Name() string
	Lookup(context.Context, model.ActorInfo, []model.MovieInfo) ([]model.ActorSupplement, error)
}

// ActorImageFilter returns ranked candidates with source names. A non-nil empty result rejects every image.
type ActorImageFilter func(ctx context.Context, input []model.ActorImage, refresh string) ([]model.ActorImage, error)

// ActorImagePipeline shares verified downloads between actor details and primary images.
type ActorImagePipeline interface {
	Filter(context.Context, []model.ActorImage, string) ([]model.ActorImage, error)
	Image(context.Context, string) (image.Image, error)
}

func WithActorImagePipeline(p ActorImagePipeline) Option {
	return func(e *Engine) {
		e.actorImagePipeline = p
		e.actorImageFilter = p.Filter
	}
}

func WithActorSupplementSource(source ActorSupplementSource) Option {
	return func(e *Engine) { e.supplementSources = append(e.supplementSources, source) }
}

func WithActorImageFilter(filter ActorImageFilter) Option {
	return func(e *Engine) { e.actorImageFilter = filter }
}

// WithoutActorSupplement skips a source and excludes its cached fields.
func WithoutActorSupplement(source string) Option {
	return func(e *Engine) { e.disabledActorSources = append(e.disabledActorSources, source) }
}

type supplementLookup func(context.Context, string) ([]model.ActorSupplement, error)

// RefreshActorSupplement refreshes one source against the cached native actor.
func (e *Engine) RefreshActorSupplement(ctx context.Context, pid providerid.ProviderID, source string) (*model.ActorInfo, error) {
	p, err := e.GetActorProviderByName(pid.Provider)
	if err != nil {
		return nil, err
	}
	isJavDB := p.Name() == javDBActorProviderName
	valid := isJavDB && slices.ContainsFunc(e.supplementSources, func(s ActorSupplementSource) bool { return s.Name() == source })
	switch source {
	case "FANZA":
		valid = isJavDB && e.movieProviders != nil && e.IsMovieProvider("JavDB") && e.IsMovieProvider(source)
	case avLeagueActorProviderName:
		valid = isJavDB && e.IsActorProvider(source)
	case javDBActorProviderName:
		valid = p.Name() == avLeagueActorProviderName && e.IsActorProvider(source)
	case gfriends.Name:
		valid = (isJavDB || p.Name() == avLeagueActorProviderName) && p.Language() == language.Japanese && e.IsActorProvider(source)
	}
	if !valid || source == "" || source == "*" || e.disabledSupplement(source) || source == p.Name() {
		return nil, mt.ErrInvalidID
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	native, err := e.getActorInfoFromDB(p, pid.ID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, mt.ErrInfoNotFound
	}
	if err != nil {
		return nil, err
	}
	return e.actorResponse(ctx, native, source), nil
}

func (e *Engine) actorResponse(ctx context.Context, native *model.ActorInfo, refresh string) *model.ActorInfo {
	actor := *native
	actor.Images = slices.Clone(native.Images)
	actor.Aliases = slices.Clone(native.Aliases)
	actor.ImageSources = nil
	for _, u := range native.Images {
		source := native.Provider
		// Older AV-LEAGUE rows may already contain JavDB portraits.
		if source == avLeagueActorProviderName && actorimage.Origin(u) == javDBActorProviderName {
			source = javDBActorProviderName
			if e.disabledSupplement(source) {
				actor.Images = slices.DeleteFunc(actor.Images, func(v string) bool { return v == u })
				continue
			}
		}
		actor.ImageSources = append(actor.ImageSources, model.ActorImage{Source: source, URL: u})
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.actorProviders == nil || ctx.Err() != nil || e.db == nil {
		return &actor
	}
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	ctx = withCastProbes(ctx)
	if native.Provider == javDBActorProviderName || native.Provider == avLeagueActorProviderName {
		for _, row := range e.actorSupplements(ctx, native, refresh) {
			if row.Source == gfriends.Name && row.RecordID != native.Name && !slices.Contains(native.Aliases, row.RecordID) {
				continue
			}
			mergeSupplement(&actor, row)
		}
	}
	if e.actorImageFilter != nil && usesPublicPortraits(native.Provider) && len(actor.ImageSources) > 0 && ctx.Err() == nil {
		imageCtx, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		images, err := e.actorImageFilter(imageCtx, slices.Clone(actor.ImageSources), refresh)
		if err == nil && images != nil {
			actor.ImageSources = images
			actor.Images = make([]string, 0, len(images))
			for _, img := range images {
				actor.Images = append(actor.Images, img.URL)
			}
		}
	}
	return &actor
}

func usesPublicPortraits(provider string) bool {
	return provider == javDBActorProviderName || provider == avLeagueActorProviderName || provider == gfriends.Name
}

type knownProfileSource interface {
	LookupKnown(context.Context, model.ActorInfo, []model.MovieInfo, string) ([]model.ActorSupplement, error)
}

// Run independent lookups concurrently, but apply results in a stable priority order.
func (e *Engine) actorSupplements(ctx context.Context, native *model.ActorInfo, refresh string) []model.ActorSupplement {
	if conflict, err := e.ambiguousActor(ctx, native, native.Name); err != nil || conflict {
		if e.logger != nil {
			e.logger.Printf("actor=%s/%q status=skipped ambiguous=%t lookup_error=%t", native.Provider, native.ID, conflict, err != nil)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	start := func(source string, lookup supplementLookup) <-chan []model.ActorSupplement {
		out := make(chan []model.ActorSupplement, 1)
		if e.disabledSupplement(source) {
			close(out)
			return out
		}
		go func() {
			if refresh != "" && refresh != "*" && refresh != source {
				lookup = nil // a single-source refresh reads other sources from cache only
			}
			out <- e.loadSupplements(ctx, native, source, refresh == "*" || refresh == source, lookup)
		}()
		return out
	}
	var auxiliary []<-chan []model.ActorSupplement
	if native.Provider == javDBActorProviderName {
		if av, err := e.GetActorProviderByName(avLeagueActorProviderName); err == nil {
			auxiliary = append(auxiliary, start(av.Name(), func(ctx context.Context, _ string) ([]model.ActorSupplement, error) {
				return e.leagueEvidence(ctx, native, av)
			}))
		}
	} else if e.IsActorProvider(javDBActorProviderName) {
		auxiliary = append(auxiliary, start(javDBActorProviderName, func(ctx context.Context, _ string) ([]model.ActorSupplement, error) {
			match, err := e.findJavDBSupplement(ctx, native, true)
			if err != nil || match == nil {
				return nil, err
			}
			return []model.ActorSupplement{{RecordID: match.ID, Evidence: "reciprocal aliases", Fields: model.ActorInfo{Name: match.Name, Images: match.Images, Aliases: match.Aliases}}}, nil
		}))
	}
	primary, _ := e.GetActorProviderByName(native.Provider)
	if gf, err := e.GetActorProviderByName(gfriends.Name); err == nil && primary != nil && primary.Language() == language.Japanese {
		auxiliary = append(auxiliary, start(gfriends.Name, func(ctx context.Context, _ string) ([]model.ActorSupplement, error) {
			return e.gfriendsEvidence(ctx, native, gf)
		}))
	}

	var rows []model.ActorSupplement
	if native.Provider == javDBActorProviderName {
		// The cross-site check can backfill the same credits needed by the official profiles.
		if e.movieProviders != nil && e.IsMovieProvider("FANZA") {
			rows = <-start("FANZA", func(ctx context.Context, _ string) ([]model.ActorSupplement, error) {
				return e.fanzaEvidence(ctx, native, refresh == "FANZA" || refresh == "*")
			})
		}
		cast := sync.OnceValues(func() ([]model.MovieInfo, error) { return e.castMovies(ctx, native) })
		var profiles []<-chan []model.ActorSupplement
		for _, source := range e.supplementSources {
			profiles = append(profiles, start(source.Name(), func(ctx context.Context, previous string) ([]model.ActorSupplement, error) {
				movies, err := cast()
				if err != nil {
					return nil, err
				}
				input := *native
				input.Aliases = slices.Clone(native.Aliases)
				input.Images = slices.Clone(native.Images)
				if known, ok := source.(knownProfileSource); ok && previous != "" {
					return known.LookupKnown(ctx, input, movies, previous)
				}
				return source.Lookup(ctx, input, movies)
			}))
		}
		for _, result := range profiles {
			rows = append(rows, <-result...)
		}
	}
	for _, result := range auxiliary {
		rows = append(rows, <-result...)
	}
	return rows
}

func (e *Engine) disabledSupplement(source string) bool {
	return slices.ContainsFunc(e.disabledActorSources, func(name string) bool { return strings.EqualFold(source, name) })
}

func (e *Engine) loadSupplements(ctx context.Context, a *model.ActorInfo, source string, force bool, lookup supplementLookup) []model.ActorSupplement {
	var rows []model.ActorSupplement
	query := e.db.WithContext(ctx).Where("provider = ? AND actor_id = ? AND source = ? AND native_name = ?", a.Provider, a.ID, source, a.Name)
	if err := query.Order("record_id").Find(&rows).Error; err != nil {
		return nil
	}
	if lookup == nil || ctx.Err() != nil {
		return rows
	}
	if len(rows) > 0 {
		now := time.Now()
		if now.Before(rows[0].RetryAt) {
			return rows
		}
		if !force && rows[0].Status == "unverified" && a.Provider == javDBActorProviderName && (source == "FANZA" || slices.ContainsFunc(e.supplementSources, func(s ActorSupplementSource) bool { return s.Name() == source })) {
			var count int64
			err := e.moviesWithActor(ctx, a.Name).Where("provider IN ? AND (updated_at > ? OR cast_checked_at > ?)", []string{"JavDB", "FANZA"}, rows[0].FetchedAt, rows[0].FetchedAt).Count(&count).Error
			force = err == nil && count > 0
		}
		if !force && !slices.ContainsFunc(rows, func(row model.ActorSupplement) bool {
			return row.Status == "unavailable" || !now.Before(row.ExpiresAt)
		}) {
			return rows
		}
	}
	var previous string
	if len(rows) == 1 && rows[0].Evidence != "" {
		previous = rows[0].RecordID
	}
	timeout := 6 * time.Second
	if source == "FANZA" {
		timeout = 8 * time.Second
	}
	key := strings.Join([]string{a.Provider, a.ID, a.Name, source}, "\x00")
	result := e.supplementFlights.DoChan(key, func() (any, error) {
		lookupTimeout := timeout
		if source == gfriends.Name {
			// The shared file index can outlive the first response on a cold start.
			// Let it populate the cache without increasing the caller's wait.
			lookupTimeout = 20 * time.Second
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lookupTimeout)
		defer cancel()
		fresh, err := lookup(lookupCtx, previous)
		if lookupCtx.Err() != nil {
			err = lookupCtx.Err()
		}
		saved := e.saveSupplements(a, source, rows, fresh, err)
		if e.logger != nil {
			status := "unverified"
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				status = "timeout"
			case errors.Is(err, mt.ErrIncompleteMetadata):
				status = "incomplete_evidence"
			case err != nil:
				status = "unavailable"
			case len(fresh) > 0 && len(saved) > 0 && saved[0].Status == "verified":
				status = "verified"
			}
			e.logger.Printf("actor=%s/%q source=%s status=%s records=%d", a.Provider, a.ID, source, status, len(fresh))
		}
		return saved, nil
	})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-result:
		return res.Val.([]model.ActorSupplement)
	case <-timer.C:
		return rows
	case <-ctx.Done():
		return rows
	}
}

func (e *Engine) saveSupplements(a *model.ActorInfo, source string, rows, fresh []model.ActorSupplement, err error) []model.ActorSupplement {
	now := time.Now()
	for i := range fresh {
		r := &fresh[i]
		missing := strings.TrimSpace(r.RecordID) == "" || strings.TrimSpace(r.Evidence) == ""
		wrongActor := r.ActorID != "" && r.ActorID != a.ID || r.Provider != "" && r.Provider != a.Provider
		if missing || wrongActor || r.Source != "" && r.Source != source {
			err = mt.ErrIncompleteMetadata
			break
		}
		r.Provider, r.ActorID, r.Source = a.Provider, a.ID, source
		r.FetchedAt = now
		if r.ExpiresAt.IsZero() {
			r.ExpiresAt = now.Add(7 * 24 * time.Hour)
		}
		r.RetryAt = time.Time{}
		r.Status = "verified"
	}
	if err != nil {
		if len(rows) > 0 {
			e.db.Model(&model.ActorSupplement{}).Where("provider = ? AND actor_id = ? AND source = ?", a.Provider, a.ID, source).Updates(map[string]any{"retry_at": now.Add(time.Hour), "status": "unavailable"})
			return rows
		}
		fresh = []model.ActorSupplement{{Provider: a.Provider, ActorID: a.ID, Source: source, RetryAt: now.Add(time.Hour), Status: "unavailable"}}
	} else if len(fresh) == 0 {
		fresh = []model.ActorSupplement{{Provider: a.Provider, ActorID: a.ID, Source: source, FetchedAt: now, ExpiresAt: now.Add(6 * time.Hour), Status: "unverified"}}
	}
	for i := range fresh {
		fresh[i].NativeName = a.Name
	}
	slices.SortFunc(fresh, func(x, y model.ActorSupplement) int { return strings.Compare(x.RecordID, y.RecordID) })
	if err := e.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("provider = ? AND actor_id = ? AND source = ?", a.Provider, a.ID, source).Delete(&model.ActorSupplement{}).Error; err != nil {
			return err
		}
		return tx.Create(&fresh).Error
	}); err != nil {
		return rows
	}
	return fresh
}

func mergeSupplement(a *model.ActorInfo, row model.ActorSupplement) {
	if row.RecordID == "" || row.Evidence == "" || row.NativeName != a.Name {
		return
	}
	b := row.Fields
	if native, other := time.Time(a.Birthday), time.Time(b.Birthday); !native.IsZero() && !other.IsZero() && native.Format("2006-01-02") != other.Format("2006-01-02") {
		return
	}
	month := func(actor *model.ActorInfo) string {
		if day := time.Time(actor.DebutDate); !day.IsZero() {
			return day.Format("2006-01")
		}
		return actor.DebutMonth
	}
	if native, other := month(a), month(&b); native != "" && other != "" && native != other {
		return
	}
	mergeActorSearchResult(a, &model.ActorSearchResult{Name: b.Name, Aliases: b.Aliases})
	for _, u := range b.Images {
		if strings.TrimSpace(u) != "" && !slices.Contains(a.Images, u) {
			a.Images = append(a.Images, u)
			a.ImageSources = append(a.ImageSources, model.ActorImage{Source: row.Source, URL: u})
		}
	}
	if strings.TrimSpace(a.Summary) == "" {
		a.Summary = b.Summary
	}
	if a.Height == 0 {
		a.Height = b.Height
	}
	if time.Time(a.Birthday).IsZero() {
		a.Birthday = b.Birthday
	}
	if time.Time(a.DebutDate).IsZero() {
		if day := time.Time(b.DebutDate); !day.IsZero() && (a.DebutMonth == "" || a.DebutMonth == day.Format("2006-01")) {
			a.DebutDate = b.DebutDate
			a.DebutMonth = ""
		} else if a.DebutMonth == "" {
			a.DebutMonth = b.DebutMonth
		}
	}
	if a.Measurements == "" {
		a.Measurements = b.Measurements
	}
	if a.BloodType == "" {
		a.BloodType = b.BloodType
	}
	if a.CupSize == "" {
		a.CupSize = b.CupSize
	}
	if a.Hobby == "" {
		a.Hobby = b.Hobby
	}
	if a.Skill == "" {
		a.Skill = b.Skill
	}
	if a.Nationality == "" {
		a.Nationality = b.Nationality
	}
}

func corroboratedNames(a *model.ActorInfo, b *model.ActorSearchResult) bool {
	if a.Name == "" || b.Name == "" {
		return false
	}
	if a.Name == b.Name {
		for _, name := range a.Aliases {
			if strings.TrimSpace(name) != "" && name != a.Name && slices.Contains(b.Aliases, name) {
				return true
			}
		}
		return false
	}
	return slices.Contains(a.Aliases, b.Name) && slices.Contains(b.Aliases, a.Name)
}

func (e *Engine) leagueEvidence(ctx context.Context, a *model.ActorInfo, p mt.ActorProvider) ([]model.ActorSupplement, error) {
	search, ok := p.(mt.ActorSearcher)
	if !ok {
		return nil, nil
	}
	hits, err := search.SearchActor(a.Name)
	if err != nil {
		return nil, err
	}
	var id string
	for _, hit := range hits {
		if hit == nil || hit.Name != a.Name || hit.Provider != p.Name() {
			continue
		}
		if hit.ID == "" || id != "" && id != hit.ID {
			return nil, nil
		}
		id = hit.ID
	}
	if id == "" || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	detail, err := p.GetActorInfoByID(id)
	if err != nil {
		return nil, err
	}
	if detail == nil || detail.ID != id || detail.Provider != p.Name() || !corroboratedNames(a, detail.ToSearchResult()) {
		return nil, nil
	}
	return []model.ActorSupplement{{RecordID: id, Evidence: "unique name and shared alias", Fields: *detail}}, nil
}

func (e *Engine) gfriendsEvidence(ctx context.Context, a *model.ActorInfo, p mt.ActorProvider) ([]model.ActorSupplement, error) {
	var rows []model.ActorSupplement
	names := []string{a.Name}
	if a.Provider == javDBActorProviderName {
		names = append(names, a.Aliases...)
	}
	for _, name := range names[:min(len(names), 5)] {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if strings.TrimSpace(name) == "" || slices.ContainsFunc(rows, func(r model.ActorSupplement) bool { return r.RecordID == name }) {
			continue
		}
		if name != a.Name {
			if conflict, err := e.ambiguousActor(ctx, a, name); err != nil {
				return nil, err
			} else if conflict {
				continue
			}
		}
		info, err := p.GetActorInfoByID(name)
		if errors.Is(err, mt.ErrInfoNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info == nil || info.ID != name || info.Name != name || info.Provider != p.Name() || len(info.Images) == 0 || name != a.Name && len(info.Images) != 1 {
			continue
		}
		rows = append(rows, model.ActorSupplement{RecordID: name, Evidence: "unique native name or alias: " + name, Fields: model.ActorInfo{Images: info.Images}, ExpiresAt: time.Now().Add(24 * time.Hour)})
	}
	return rows, nil
}

func (e *Engine) ambiguousActor(ctx context.Context, a *model.ActorInfo, name string) (bool, error) {
	var count int64
	if err := e.actorsWithNameOrAlias(ctx, name).Where("provider = ? AND id <> ?", a.Provider, a.ID).Count(&count).Error; err != nil || count != 0 {
		return true, err
	}
	if a.Provider != javDBActorProviderName {
		return false, nil
	}
	var movies []model.MovieInfo
	if err := e.moviesWithActor(ctx, name).Select("actor_refs").Where("provider = ? AND actor_refs IS NOT NULL", "JavDB").Find(&movies).Error; err != nil {
		return true, err
	}
	for _, movie := range movies {
		for _, ref := range movie.ActorRefs {
			if ref.Name == name && (ref.Provider != a.Provider || ref.ID != a.ID) {
				return true, nil
			}
		}
	}
	return false, nil
}
