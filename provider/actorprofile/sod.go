package actorprofile

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/metatube-community/metatube-sdk-go/collection/sets"
	"github.com/metatube-community/metatube-sdk-go/model"
)

// SOD reads verified performer profiles from the official SOD cast directory.
type SOD struct {
	pages *Pages
}

// NewSOD returns a SOD supplement source backed by shared Pages.
func NewSOD(p *Pages) *SOD {
	return &SOD{pages: p}
}

// Name returns the canonical supplement source name.
func (*SOD) Name() string {
	return "SOD"
}

// Lookup verifies a JavDBActor against the official SOD cast directory and profile page.
func (s *SOD) Lookup(ctx context.Context, a model.ActorInfo, movies []model.MovieInfo) ([]model.ActorSupplement, error) {
	if s == nil || s.pages == nil {
		return nil, errInvalidPage
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sodCredits(a, movies, "SODクリエイト") == "" {
		return nil, nil
	}

	indexDoc, err := s.pages.Get(ctx, sodIndex)
	if err != nil {
		return nil, err
	}
	entry, matched, err := sodMatchCatalog(indexDoc, a.Name)
	if err != nil || !matched {
		return nil, err
	}
	listStudio := sodStudio(entry.studio)
	if listStudio == "" || sodCredits(a, movies, listStudio) == "" {
		return nil, nil
	}

	detailDoc, err := s.pages.Get(ctx, entry.profileURL)
	if err != nil {
		return nil, err
	}
	cast := detailDoc.Find("#p_cast").First()
	slide := detailDoc.Find("#profile .p_slide").First()
	h4 := cast.Find("h4").First()
	h5 := cast.Find("h5").First()
	detailName := strings.TrimSpace(h4.Text())
	if cast.Length() == 0 || slide.Length() == 0 || h5.Length() == 0 || compact(detailName) == "" {
		return nil, fmt.Errorf("%w: missing sod profile sections", errInvalidPage)
	}
	if !strings.EqualFold(compact(detailName), compact(a.Name)) {
		return nil, nil
	}
	detailStudio := sodStudio(h5.Text())
	if detailStudio == "" || detailStudio != listStudio {
		return nil, nil
	}
	credits := sodCredits(a, movies, detailStudio)
	if credits == "" {
		return nil, nil
	}

	detailBase, err := url.Parse(entry.profileURL)
	if err != nil {
		return nil, errInvalidPage
	}
	movieImages, movieNumbers := sodMovieArtifacts(movies)
	photos := sets.NewOrderedSet[string]()
	slide.Find("img[src]").Each(func(_ int, img *goquery.Selection) {
		raw, _ := img.Attr("src")
		if photo := sodOfficialPhotoURL(detailBase, raw, movieImages, movieNumbers); photo != "" {
			photos.Add(photo)
		}
	})
	images := photos.AsSlice()
	summary := sodCleanSummary(cast.Find("p"))
	if len(images) == 0 && summary == "" {
		return nil, nil
	}

	return []model.ActorSupplement{{
		RecordID: entry.id,
		Evidence: fmt.Sprintf("sod cast profile %s (%s); credits %s", entry.id, detailStudio, credits),
		Fields: model.ActorInfo{
			Name:     detailName,
			Homepage: entry.profileURL,
			Summary:  summary,
			Images:   images,
		},
	}}, nil
}

const (
	sodOfficialHost = "sakaba.sod.co.jp"
	sodImagePrefix  = "/media/images/"
)

var (
	sodProfilePathPattern = regexp.MustCompile(`^/profile/([0-9]+)/?$`)
	sodUUIDStemPattern    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	sodMovieCodePattern   = regexp.MustCompile(`(?:^|[-_])[a-z]{2,6}[-_]?[0-9]{3,}(?:$|[-_])`)
)

type sodCastEntry struct {
	id         string
	profileURL string
	studio     string
}

func sodMatchCatalog(doc *goquery.Document, actorName string) (sodCastEntry, bool, error) {
	base, err := url.Parse(sodIndex)
	if err != nil {
		return sodCastEntry{}, false, errInvalidPage
	}
	wantName := compact(actorName)
	var (
		validEntries int
		matched      bool
		ambiguous    bool
		entry        sodCastEntry
	)
	doc.Find("li").Each(func(_ int, li *goquery.Selection) {
		name := strings.TrimSpace(li.Find("h4").First().Text())
		nameKey := compact(name)
		if nameKey == "" {
			return
		}
		var (
			id         string
			profileURL string
			multiID    bool
		)
		li.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
			raw, ok := a.Attr("href")
			if !ok {
				return
			}
			parsedID, parsedURL, ok := sodProfileLink(base, raw)
			if !ok {
				return
			}
			if id != "" && id != parsedID {
				multiID = true
				return
			}
			id, profileURL = parsedID, parsedURL
		})
		if id == "" {
			return
		}
		validEntries++
		if !strings.EqualFold(nameKey, wantName) {
			return
		}
		if multiID {
			ambiguous = true
			return
		}
		studio := strings.TrimSpace(li.Find("h5").First().Text())
		if matched {
			if entry.id != id {
				ambiguous = true
				return
			}
			if s1, s2 := sodStudio(entry.studio), sodStudio(studio); s1 != s2 {
				ambiguous = true
			}
			return
		}
		matched = true
		entry = sodCastEntry{id: id, profileURL: profileURL, studio: studio}
	})
	if validEntries == 0 {
		return sodCastEntry{}, false, fmt.Errorf("%w: missing sod cast entries", errInvalidPage)
	}
	if ambiguous || !matched {
		return sodCastEntry{}, false, nil
	}
	return entry, true, nil
}

func sodProfileLink(base *url.URL, raw string) (string, string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	u := base.ResolveReference(ref)
	if !validPage(u) || u.Host != sodOfficialHost {
		return "", "", false
	}
	trimmed := strings.TrimSuffix(u.Path, "/")
	if path.Clean(u.Path) != trimmed {
		return "", "", false
	}
	m := sodProfilePathPattern.FindStringSubmatch(u.Path)
	if m == nil {
		return "", "", false
	}
	return m[1], u.String(), true
}

func sodStudio(raw string) string {
	key := strings.TrimPrefix(compact(raw), "ジャンル:")
	switch strings.ToLower(key) {
	case "sodstar":
		return "SOD star"
	case "sodクリエイト", "sodcreate":
		return "SODクリエイト"
	default:
		return ""
	}
}

func sodMovieArtifacts(movies []model.MovieInfo) ([]string, []string) {
	urls := sets.NewOrderedSet[string]()
	numbers := sets.NewOrderedSet[string]()
	for _, m := range movies {
		for _, u := range []string{m.ThumbURL, m.BigThumbURL, m.CoverURL, m.BigCoverURL} {
			if u = strings.TrimSpace(u); u != "" {
				urls.Add(u)
			}
		}
		for _, u := range m.PreviewImages {
			if u = strings.TrimSpace(u); u != "" {
				urls.Add(u)
			}
		}
		if num := strings.ToLower(compact(m.Number)); num != "" {
			numbers.Add(num)
			if plain := strings.ReplaceAll(num, "-", ""); plain != num {
				numbers.Add(plain)
			}
		}
	}
	return urls.AsSlice(), numbers.AsSlice()
}

func sodOfficialPhotoURL(base *url.URL, raw string, movieImages, movieNumbers []string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u := base.ResolveReference(ref)
	if !validPage(u) || u.Host != sodOfficialHost {
		return ""
	}
	if path.Clean(u.Path) != u.Path || !strings.HasPrefix(u.Path, sodImagePrefix) {
		return ""
	}
	file := strings.TrimPrefix(u.Path, sodImagePrefix)
	if file == "" || strings.Contains(file, "/") {
		return ""
	}
	ext := strings.ToLower(path.Ext(file))
	switch ext {
	case ".jpg", ".jpeg", ".jfif", ".png", ".webp":
	default:
		return ""
	}
	canonical := u.String()
	if slices.Contains(movieImages, canonical) {
		return ""
	}
	lowerFile := strings.ToLower(file)
	stem := strings.TrimSuffix(lowerFile, ext)
	if stem == "" {
		return ""
	}
	if strings.Contains(lowerFile, ".resize.") ||
		strings.Contains(stem, "comming_soon") ||
		strings.Contains(stem, "coming_soon") ||
		strings.Contains(stem, "noimage") ||
		strings.Contains(stem, "no_image") ||
		strings.Contains(stem, "no-image") ||
		strings.Contains(stem, "placeholder") ||
		strings.Contains(stem, "thumb") ||
		stem == "small" ||
		strings.HasSuffix(stem, "_small") ||
		strings.HasSuffix(stem, "-small") {
		return ""
	}
	if !sodUUIDStemPattern.MatchString(stem) {
		for _, token := range []string{"movie", "video", "jacket", "cover", "package", "poster", "sample", "dvd"} {
			if strings.Contains(stem, token) {
				return ""
			}
		}
		if sodMovieCodePattern.MatchString(stem) {
			return ""
		}
		for _, num := range movieNumbers {
			if strings.Contains(stem, num) {
				return ""
			}
		}
	}
	return canonical
}

func sodCleanSummary(sel *goquery.Selection) string {
	var parts []string
	sel.Each(func(_ int, p *goquery.Selection) {
		text := strings.ReplaceAll(p.Text(), "\r\n", "\n")
		text = strings.ReplaceAll(text, "\r", "\n")
		var lines []string
		for _, line := range strings.Split(text, "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				lines = append(lines, trimmed)
			}
		}
		if len(lines) == 0 {
			return
		}
		joined := strings.Join(lines, "\n")
		if strings.Trim(joined, "-ー―－") == "" {
			return
		}
		parts = append(parts, joined)
	})
	return strings.Join(parts, "\n\n")
}
