package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
)

func (e *Engine) moviesWithActor(ctx context.Context, name string) *gorm.DB {
	db := e.db.WithContext(ctx).Model(&model.MovieInfo{})
	if db.Dialector.Name() == "postgres" {
		return db.Where("? = ANY(actors)", name)
	}
	return db.Where("EXISTS (SELECT 1 FROM json_each('[' || substr(actors, 2, length(actors)-2) || ']') WHERE value = ?)", name)
}

func (e *Engine) actorsWithNameOrAlias(ctx context.Context, name string) *gorm.DB {
	db := e.db.WithContext(ctx).Model(&model.ActorInfo{})
	if db.Dialector.Name() == "postgres" {
		return db.Where("(name = ? OR ? = ANY(aliases))", name, name)
	}
	// pq.StringArray quotes and escapes every string, including embedded commas and quotes.
	return db.Where("(name = ? OR EXISTS (SELECT 1 FROM json_each('[' || substr(aliases, 2, length(aliases)-2) || ']') WHERE value = ?))", name, name)
}

const castRetry = 6 * time.Hour

func recentCast(m *model.MovieInfo) bool {
	return m.CastCheckedAt != nil && time.Since(*m.CastCheckedAt) < castRetry
}

func (e *Engine) backfillCast(m *model.MovieInfo, fetch func() (*model.MovieInfo, error)) error {
	if (m.Provider != "JavDB" && m.Provider != "FANZA") || len(m.ActorRefs) > 0 || len(m.Actors) == 0 {
		return nil
	}
	if recentCast(m) {
		return mt.ErrIncompleteMetadata
	}
	// Keep the claim and write in the same flight, even if a waiter times out.
	old := *m
	old.Actors = slices.Clone(m.Actors)
	snapshot := e.supplementFlights.DoChan("cast\x00"+m.Provider+"\x00"+m.ID, func() (any, error) {
		now := time.Now().Truncate(time.Microsecond)
		row := e.db.Model(&model.MovieInfo{}).Where("provider = ? AND id = ?", old.Provider, old.ID)
		claim := row.Session(&gorm.Session{}).Where("(cast_checked_at IS NULL OR cast_checked_at < ?) AND (actor_refs IS NULL OR actor_refs IN ?)", now.Add(-castRetry), []string{"", "null", "[]"}).UpdateColumn("cast_checked_at", now)
		if claim.Error != nil {
			return nil, claim.Error
		}
		if claim.RowsAffected == 1 {
			fresh, err := fetch()
			if err != nil {
				return nil, err
			}
			if fresh == nil || fresh.ID != old.ID || fresh.Provider != old.Provider || fresh.Number != old.Number || !slices.Equal(fresh.Actors, old.Actors) || len(fresh.ActorRefs) == 0 {
				return nil, mt.ErrIncompleteMetadata
			}
			update := row.Session(&gorm.Session{}).Where("cast_checked_at = ?", now).Select("ActorRefs").UpdateColumns(fresh)
			if update.Error != nil {
				return nil, update.Error
			}
		}
		var current model.MovieInfo
		err := row.First(&current).Error
		return &current, err
	})
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	select {
	case result := <-snapshot:
		if result.Err != nil {
			return result.Err
		}
		current := result.Val.(*model.MovieInfo)
		if current.Number != m.Number || !slices.Equal(current.Actors, m.Actors) || len(current.ActorRefs) == 0 {
			return mt.ErrIncompleteMetadata
		}
		m.ActorRefs = slices.Clone(current.ActorRefs)
		m.CastCheckedAt = current.CastCheckedAt
		return nil
	case <-timer.C:
		return context.DeadlineExceeded
	}
}

type castProbeKey struct{}
type castProbes struct {
	mu       sync.Mutex
	failures map[string]error
	stop     error
}

func withCastProbes(ctx context.Context) context.Context {
	return context.WithValue(ctx, castProbeKey{}, &castProbes{failures: make(map[string]error)})
}

func castTerminal(err error) bool {
	var status interface{ StatusCode() int }
	return isJavDBSessionRecoveryTerminalError(err) || errors.As(err, &status) && status.StatusCode() == 429 || err != nil && (strings.Contains(err.Error(), "429") || strings.Contains(strings.ToLower(err.Error()), "too many requests"))
}

func (e *Engine) castDetail(ctx context.Context, m *model.MovieInfo, refresh bool) (*model.MovieInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := m.Provider + "\x00" + m.ID
	probes, _ := ctx.Value(castProbeKey{}).(*castProbes)
	if probes != nil {
		probes.mu.Lock()
		err := probes.stop
		if err == nil {
			err = probes.failures[key]
		}
		probes.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	p := e.MustGetMovieProviderByName(m.Provider)
	var info *model.MovieInfo
	var err error
	switch {
	case refresh && len(m.ActorRefs) > 0:
		info, err = e.fetchCastByID(ctx, p, m.ID)
	case m.IsValid():
		info = m
		err = e.backfillCast(m, func() (*model.MovieInfo, error) { return e.fetchCastByID(ctx, p, m.ID) })
	case m.Provider == "FANZA":
		// Cast discovery must never store a partial movie or fetch its artwork.
		info, err = e.fetchCastByID(ctx, p, m.ID)
	default:
		info, err = e.getMovieInfoByProviderIDContext(ctx, p, m.ID, true)
	}
	if err == nil && (info == nil || info.ID != m.ID || info.Provider != m.Provider || len(info.ActorRefs) == 0) {
		err = mt.ErrIncompleteMetadata
	}
	if probes != nil && err != nil {
		probes.mu.Lock()
		probes.failures[key] = err
		if castTerminal(err) {
			probes.stop = err
		}
		probes.mu.Unlock()
	}
	return info, err
}

var catalogueNumber = regexp.MustCompile(`^[A-Z]+-[0-9]{3,}$`)
var originalContentID = regexp.MustCompile(`^(?:h_)?[0-9]*([a-z]+)([0-9]+)$`)
var reissueTitle = regexp.MustCompile(`(?i)復刻|復刻版|再リリース|复刻|再発|再販|再配信|リマスター|総集編|傑作選|remaster|reissue|best[ 　]*of`)

func castQuality(m *model.MovieInfo) int {
	score := 0
	if strings.TrimSpace(m.Maker) != "" {
		score += 2
	}
	if strings.TrimSpace(m.Label) != "" {
		score++
	}
	return score
}

func (e *Engine) castMovies(ctx context.Context, a *model.ActorInfo) ([]model.MovieInfo, error) {
	var movies []model.MovieInfo
	if err := e.moviesWithActor(ctx, a.Name).Where("provider = ?", "JavDB").Order("updated_at DESC, id").Limit(128).Find(&movies).Error; err != nil {
		return nil, err
	}
	sort.SliceStable(movies, func(i, j int) bool { return castQuality(&movies[i]) > castQuality(&movies[j]) })
	verified := make([]model.MovieInfo, 0, len(movies))
	var pending []model.MovieInfo
	seen := map[string]string{}
	for _, m := range movies {
		if len(m.Actors) != 1 || !catalogueNumber.MatchString(m.Number) || !originalMovie(&m, m.Number) {
			continue
		}
		if prior := seen[m.Number]; prior != "" && prior != m.ID {
			return nil, nil
		}
		seen[m.Number] = m.ID
		if len(m.ActorRefs) == 0 {
			if !recentCast(&m) {
				pending = append(pending, m)
			}
			continue
		}
		if len(m.ActorRefs) == 1 && m.ActorRefs[0].ID != a.ID {
			return nil, nil
		}
		if len(m.ActorRefs) == 1 && m.ActorRefs[0].Provider == a.Provider && m.ActorRefs[0].Name == a.Name {
			verified = append(verified, m)
		}
	}
	if len(verified) >= 2 {
		return verified, nil
	}
	if e.movieProviders != nil && e.IsMovieProvider("JavDB") {
		for _, m := range pending[:min(2, len(pending))] {
			info, err := e.castDetail(ctx, &m, false)
			if castTerminal(err) {
				return nil, err
			}
			if err != nil || len(info.ActorRefs) != 1 {
				continue
			}
			ref := info.ActorRefs[0]
			if ref.ID != a.ID {
				return nil, nil
			}
			if ref.Provider == a.Provider && ref.Name == a.Name {
				verified = append(verified, *info)
			}
			if len(verified) >= 2 {
				return verified, nil
			}
		}
	}
	if len(movies) > 0 {
		return nil, mt.ErrIncompleteMetadata
	}
	return verified, nil
}

// Match the exact catalogue number, rejecting distribution suffixes and alternate editions.
func originalMovie(m *model.MovieInfo, number string) bool {
	if m == nil || !m.IsValid() || strings.ToUpper(m.Number) != number || reissueTitle.MatchString(m.Title) {
		return false
	}
	if m.Provider != "FANZA" {
		return m.Provider == "JavDB"
	}
	parts := originalContentID.FindStringSubmatch(strings.ToLower(m.ID))
	if len(parts) != 3 {
		return false
	}
	prefix, digits, _ := strings.Cut(number, "-")
	return strings.EqualFold(prefix, parts[1]) && strings.TrimLeft(parts[2], "0") == strings.TrimLeft(digits, "0")
}

func (e *Engine) fanzaEvidence(ctx context.Context, a *model.ActorInfo, refresh bool) ([]model.ActorSupplement, error) {
	if !e.IsMovieProvider("JavDB") || strings.TrimSpace(a.Name) == "" {
		return nil, nil
	}
	if conflict, err := e.ambiguousActor(ctx, a, a.Name); err != nil || conflict {
		return nil, err
	}
	var cached []model.MovieInfo
	if err := e.moviesWithActor(ctx, a.Name).Where("provider IN ?", []string{"JavDB", "FANZA"}).Order("updated_at DESC, id").Limit(128).Find(&cached).Error; err != nil {
		return nil, err
	}
	type pair struct{ javdb, fanza *model.MovieInfo }
	pairs := map[string]*pair{}
	var numbers []string
	var cachedFANZAID string
	add := func(m *model.MovieInfo) bool {
		n := strings.ToUpper(m.Number)
		if !catalogueNumber.MatchString(n) || !originalMovie(m, n) {
			return true
		}
		if pairs[n] == nil {
			pairs[n] = &pair{}
			numbers = append(numbers, n)
		}
		target := &pairs[n].javdb
		if m.Provider == "FANZA" {
			target = &pairs[n].fanza
		}
		if *target != nil && (*target).ID != m.ID {
			return false
		}
		*target = m
		return true
	}
	for i := range cached {
		m := &cached[i]
		if !slices.Contains(m.Actors, a.Name) {
			continue
		}
		if len(m.Actors) != 1 {
			continue
		}
		if m.Provider == "FANZA" && len(m.ActorRefs) == 1 && m.ActorRefs[0].Provider == "FANZA" && m.ActorRefs[0].ID != "" {
			if cachedFANZAID != "" && cachedFANZAID != m.ActorRefs[0].ID {
				return nil, nil
			}
			cachedFANZAID = m.ActorRefs[0].ID
		}
		if m.Provider == "JavDB" && len(m.ActorRefs) == 1 && m.ActorRefs[0].ID != a.ID {
			return nil, nil
		}
		if !add(m) {
			return nil, nil
		}
	}
	if len(numbers) < 2 {
		var hits []*model.MovieSearchResult
		var err error
		if finder, ok := e.MustGetMovieProviderByName("JavDB").(interface {
			SearchCastCandidatesContext(context.Context, string) ([]*model.MovieSearchResult, error)
		}); ok {
			hits, err = finder.SearchCastCandidatesContext(ctx, a.Name)
		} else {
			hits, err = e.SearchMovieContext(ctx, a.Name, "JavDB", false)
		}
		if castTerminal(err) {
			return nil, err
		}
		if err != nil && !errors.Is(err, mt.ErrInfoNotFound) && len(numbers) == 0 {
			return nil, err
		}
		for _, hit := range hits {
			if hit == nil || hit.Provider != "JavDB" || hit.ID == "" || !catalogueNumber.MatchString(strings.ToUpper(hit.Number)) || reissueTitle.MatchString(hit.Title) {
				continue
			}
			if len(hit.Actors) > 0 && (len(hit.Actors) != 1 || hit.Actors[0] != a.Name) {
				continue
			}
			n := strings.ToUpper(hit.Number)
			if pairs[n] == nil {
				pairs[n] = &pair{}
				numbers = append(numbers, n)
			}
			if pairs[n].javdb != nil && pairs[n].javdb.ID != hit.ID {
				return nil, nil
			}
			if pairs[n].javdb == nil {
				pairs[n].javdb = &model.MovieInfo{Provider: "JavDB", ID: hit.ID, Number: n}
			}
			if len(numbers) >= 8 {
				break
			}
		}
	}
	// A complete pair outranks any one-sided hit. Use native studio metadata
	// to break ties between equally well documented credits.
	rank := func(p *pair) int {
		score := 0
		for _, m := range []*model.MovieInfo{p.javdb, p.fanza} {
			if m == nil {
				continue
			}
			score += 10 + castQuality(m)
			if len(m.ActorRefs) == 1 && m.ActorRefs[0].ID != "" {
				score += 7
			}
		}
		return score
	}
	sort.SliceStable(numbers, func(i, j int) bool { return rank(pairs[numbers[i]]) > rank(pairs[numbers[j]]) })
	var evidence, images []string
	seenIDs := map[string]string{}
	id := cachedFANZAID
	requests := 10
	var failed error
	for _, n := range numbers {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		pair := pairs[n]
		if len(evidence) >= 2 && (refresh || pair.javdb == nil || pair.fanza == nil || len(pair.javdb.ActorRefs) == 0 || len(pair.fanza.ActorRefs) == 0) {
			break
		}
		for _, site := range []string{"JavDB", "FANZA"} {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			slot := &pair.javdb
			if site == "FANZA" {
				slot = &pair.fanza
			}
			if *slot == nil {
				if requests <= 0 {
					break
				}
				requests--
				hits, err := e.SearchMovieContext(ctx, n, site, false)
				if castTerminal(err) {
					return nil, err
				}
				if err != nil {
					if !errors.Is(err, mt.ErrInfoNotFound) {
						failed = err
					}
					break
				}
				for _, hit := range hits {
					if hit == nil || hit.Provider != site || hit.ID == "" || !strings.EqualFold(hit.Number, n) || reissueTitle.MatchString(hit.Title) {
						continue
					}
					if *slot != nil && (*slot).ID != hit.ID {
						return nil, nil
					}
					*slot = &model.MovieInfo{Provider: site, ID: hit.ID, Number: n}
				}
			}
			if *slot == nil {
				break
			}
			if refresh || len((*slot).ActorRefs) == 0 {
				if requests <= 0 {
					break
				}
				requests--
				info, err := e.castDetail(ctx, *slot, refresh)
				if castTerminal(err) {
					return nil, err
				}
				if err != nil {
					failed = err
					break
				}
				*slot = info
			}
			if !originalMovie(*slot, n) || len((*slot).Actors) != 1 || len((*slot).ActorRefs) != 1 {
				break
			}
			if prior, ok := seenIDs[site+"/"+(*slot).ID]; ok && prior != n {
				return nil, nil
			}
			seenIDs[site+"/"+(*slot).ID] = n
			ref := (*slot).ActorRefs[0]
			if ref.Name != a.Name || (*slot).Actors[0] != a.Name || ref.ID == "" {
				return nil, nil
			}
			if site == "JavDB" {
				if ref.Provider != a.Provider || ref.ID != a.ID {
					return nil, nil
				}
				continue
			}
			if ref.Provider != site || id != "" && id != ref.ID {
				return nil, nil
			}
			id = ref.ID
			evidence = append(evidence, fmt.Sprintf("%s JavDB/%s FANZA/%s", n, pair.javdb.ID, pair.fanza.ID))
			if ref.ImageURL != "" && !slices.Contains(images, ref.ImageURL) {
				images = append(images, ref.ImageURL)
			}
		}
	}
	if len(evidence) < 2 && failed != nil {
		return nil, failed
	}
	if len(evidence) < 2 && requests <= 0 {
		return nil, context.DeadlineExceeded
	}
	if len(evidence) < 2 {
		return nil, mt.ErrIncompleteMetadata
	}
	var conflicts int64
	if err := e.db.WithContext(ctx).Model(&model.ActorSupplement{}).Where("provider = ? AND actor_id <> ? AND source = ? AND record_id = ?", a.Provider, a.ID, "FANZA", id).Count(&conflicts).Error; err != nil {
		return nil, err
	}
	if conflicts != 0 {
		return nil, nil
	}
	return []model.ActorSupplement{{RecordID: id, Evidence: strings.Join(evidence, ", "), Fields: model.ActorInfo{Images: images}, ExpiresAt: time.Now().Add(48 * time.Hour)}}, nil
}
