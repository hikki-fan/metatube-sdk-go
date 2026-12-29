package actorprofile

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/text/unicode/norm"
	"gorm.io/datatypes"

	"github.com/metatube-community/metatube-sdk-go/model"
)

// Funstar reads verified performer profiles from the official Funstar agency roster.
type Funstar struct {
	pages *Pages
}

// NewFunstar returns a Funstar supplement source backed by shared Pages.
func NewFunstar(p *Pages) *Funstar {
	return &Funstar{pages: p}
}

// Name returns the canonical supplement source name.
func (*Funstar) Name() string {
	return "Funstar"
}

// Lookup verifies a JavDBActor against the official Funstar roster section.
func (f *Funstar) Lookup(ctx context.Context, a model.ActorInfo, movies []model.MovieInfo) ([]model.ActorSupplement, error) {
	if f == nil || f.pages == nil {
		return nil, errInvalidPage
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	credits := sodCredits(a, movies, "SODstar")
	if credits == "" {
		return nil, nil
	}

	doc, err := f.pages.Get(ctx, funstarIndex)
	if err != nil {
		return nil, err
	}
	entry, matched, err := funstarMatchRoster(doc, a.Name)
	if err != nil || !matched {
		return nil, err
	}
	if entry.altConflict || !entry.isSODStar || entry.debutYear == 0 || entry.conflict {
		return nil, nil
	}
	if !compatibleDebut(a, movies, entry.debutYear, entry.debutMonth) {
		return nil, nil
	}
	if entry.debutDay > 0 && !compatibleExactDebut(a, movies, entry.debutYear, entry.debutMonth, entry.debutDay) {
		return nil, nil
	}
	if entry.hasBirthday {
		if existing := time.Time(a.Birthday); !existing.IsZero() &&
			(existing.Year() != entry.birthday.Year() || existing.Month() != entry.birthday.Month() || existing.Day() != entry.birthday.Day()) {
			return nil, nil
		}
		if entry.debutYear-entry.birthday.Year() < 18 {
			return nil, nil
		}
	} else if existing := time.Time(a.Birthday); !existing.IsZero() && entry.debutYear-existing.Year() < 18 {
		return nil, nil
	}
	if entry.height > 0 && a.Height > 0 && a.Height != entry.height {
		return nil, nil
	}

	base, err := url.Parse(funstarIndex)
	if err != nil {
		return nil, errInvalidPage
	}
	movieImages, movieNumbers := sodMovieArtifacts(movies)
	var images []string
	if photo := funstarOfficialPhotoURL(base, entry.imgSrc, movieImages, movieNumbers); photo != "" {
		images = []string{photo}
	}
	if len(images) == 0 && entry.summary == "" {
		return nil, nil
	}

	recordID := compact(entry.name)
	fields := model.ActorInfo{
		Name:     entry.name,
		Homepage: funstarIndex,
		Summary:  entry.summary,
		Images:   images,
		Height:   entry.height,
	}
	if entry.hasBirthday {
		fields.Birthday = datatypes.Date(entry.birthday)
	}
	if entry.debutDay > 0 {
		fields.DebutDate = datatypes.Date(time.Date(entry.debutYear, time.Month(entry.debutMonth), entry.debutDay, 0, 0, 0, 0, time.UTC))
	} else if entry.debutMonth > 0 {
		fields.DebutMonth = fmt.Sprintf("%04d-%02d", entry.debutYear, entry.debutMonth)
	}

	return []model.ActorSupplement{{
		RecordID: recordID,
		Evidence: fmt.Sprintf("funstar actor roster %s (SOD star, debut %s); credits %s", recordID, formatDebutEvidence(entry.debutYear, entry.debutMonth, entry.debutDay), credits),
		Fields:   fields,
	}}, nil
}

const funstarOfficialHost = "funstar.jp"

var (
	funstarThemePhotoPattern  = regexp.MustCompile(`^/wp-content/themes/jobav/img/actor_[a-zA-Z0-9_-]+\.(?:jpg|jpeg|jfif|png|webp)$`)
	funstarThemeActorID       = regexp.MustCompile(`^actor_[0-9]+$`)
	funstarUploadPhotoPattern = regexp.MustCompile(`^/wp-content/uploads/[0-9]{4}/[0-9]{2}/[^/]+\.(?:jpg|jpeg|jfif|png|webp)$`)
	funstarWordPressThumb     = regexp.MustCompile(`-[0-9]+x[0-9]+$`)
)

type funstarEntry struct {
	name        string
	imgSrc      string
	altConflict bool
	isSODStar   bool
	debutYear   int
	debutMonth  int
	debutDay    int
	hasBirthday bool
	birthday    time.Time
	height      int
	summary     string
	conflict    bool
}

func funstarMatchRoster(doc *goquery.Document, actorName string) (funstarEntry, bool, error) {
	wantName := compact(actorName)
	var (
		validEntries int
		matched      bool
		ambiguous    bool
		entry        funstarEntry
	)
	doc.Find("#actor .list section").Each(func(_ int, sec *goquery.Selection) {
		name := strings.TrimSpace(sec.Find("h3").First().Text())
		nameKey := compact(name)
		if nameKey == "" {
			return
		}
		validEntries++
		if !strings.EqualFold(nameKey, wantName) {
			return
		}
		if matched {
			ambiguous = true
			return
		}

		img := sec.Find(".img img[alt][src]").First()
		imgAlt := strings.TrimSpace(img.AttrOr("alt", ""))
		imgSrc := strings.TrimSpace(img.AttrOr("src", ""))
		altKey := compact(imgAlt)
		altConflict := altKey != "" && !strings.EqualFold(altKey, nameKey)
		if altKey == "" {
			imgSrc = ""
		}

		parsed := funstarParseCard(name, imgSrc, altConflict, sec.Find("p"))
		matched = true
		entry = parsed
	})
	if validEntries == 0 {
		return funstarEntry{}, false, fmt.Errorf("%w: missing funstar actor entries", errInvalidPage)
	}
	if ambiguous || !matched {
		return funstarEntry{}, false, nil
	}
	return entry, true, nil
}

func funstarParseCard(name, imgSrc string, altConflict bool, pSel *goquery.Selection) funstarEntry {
	out := funstarEntry{
		name:        name,
		imgSrc:      imgSrc,
		altConflict: altConflict,
	}
	var parts []string
	pSel.Each(func(_ int, p *goquery.Selection) {
		lines := extractSelectionLines(p)
		var kept []string
		for _, line := range lines {
			if isDividerLine(line) {
				continue
			}
			nfkc := norm.NFKC.String(line)
			if bitfanSODStarPattern.MatchString(nfkc) {
				out.isSODStar = true
			}
			if y, m, d, ok := parseDebutFromLine(nfkc); ok {
				mergeDebutFact(&out.debutYear, &out.debutMonth, &out.debutDay, &out.conflict, y, m, d)
			}
			for _, re := range bitfanBirthdayPatterns {
				for _, m := range re.FindAllStringSubmatch(nfkc, -1) {
					if bday, ok := parseValidBirthDate(m[1], m[2], m[3]); ok {
						if out.hasBirthday && !out.birthday.Equal(bday) {
							out.conflict = true
						}
						out.hasBirthday = true
						out.birthday = bday
					}
				}
			}
			if m := bitfanHeightPattern.FindStringSubmatch(nfkc); m != nil {
				if h, err := strconv.Atoi(m[1]); err == nil && h >= 130 && h <= 200 {
					if out.height != 0 && out.height != h {
						out.conflict = true
					}
					out.height = h
				}
			}
			if !bitfanIsLinkOrPromoLine(line) {
				kept = append(kept, line)
			}
		}
		if len(kept) > 0 {
			parts = append(parts, strings.Join(kept, "\n"))
		}
	})
	out.summary = strings.Join(parts, "\n\n")
	return out
}

func funstarOfficialPhotoURL(base *url.URL, raw string, movieImages, movieNumbers []string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u := base.ResolveReference(ref)
	u.Host = strings.ToLower(u.Host)
	if !validPage(u) || u.Host != funstarOfficialHost {
		return ""
	}
	if path.Clean(u.Path) != u.Path {
		return ""
	}
	lowerPath := strings.ToLower(u.Path)
	isThemePhoto := funstarThemePhotoPattern.MatchString(lowerPath)
	if !isThemePhoto && !funstarUploadPhotoPattern.MatchString(lowerPath) {
		return ""
	}
	file := path.Base(lowerPath)
	ext := path.Ext(file)
	stem := strings.TrimSuffix(file, ext)
	if stem == "" || hasNonPortraitImageToken(file, stem) {
		return ""
	}
	if !(isThemePhoto && funstarThemeActorID.MatchString(stem)) && hasMovieArtifactToken(stem, movieNumbers) {
		return ""
	}
	for _, num := range movieNumbers {
		if strings.Contains(stem, num) {
			return ""
		}
	}
	if funstarWordPressThumb.MatchString(stem) ||
		strings.HasSuffix(stem, "_tit") ||
		strings.HasSuffix(stem, "_title") ||
		strings.HasSuffix(stem, "_bg") ||
		strings.Contains(stem, "tekikaku") {
		return ""
	}
	canonical := u.String()
	if slices.Contains(movieImages, canonical) {
		return ""
	}
	return canonical
}
