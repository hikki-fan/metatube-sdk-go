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
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"
	"gorm.io/datatypes"

	"github.com/metatube-community/metatube-sdk-go/collection/sets"
	"github.com/metatube-community/metatube-sdk-go/model"
)

// Bitfan reads verified performer profiles from official Bitfan sites.
type Bitfan struct {
	pages *Pages
	sites map[string]string
}

// NewBitfan returns a Bitfan supplement source backed by shared Pages.
func NewBitfan(p *Pages, sites ...string) *Bitfan {
	b := &Bitfan{pages: p, sites: make(map[string]string)}
	// The owners directory rotates. A previously observed site is a discovery
	// hint only, subject to the same live checks as a new directory match.
	for _, entry := range sites {
		id, raw, ok := strings.Cut(entry, "=")
		id = strings.TrimSpace(id)
		if !ok || id == "" {
			continue
		}
		root, valid := bitfanSiteRoot(raw)
		if prior, set := b.sites[id]; !valid || set && prior != root {
			root = ""
		}
		b.sites[id] = root
	}
	return b
}

// Name returns the canonical supplement source name.
func (*Bitfan) Name() string {
	return "Bitfan"
}

// Lookup discovers and verifies an official Bitfan site from the public owners directory.
func (b *Bitfan) Lookup(ctx context.Context, a model.ActorInfo, movies []model.MovieInfo) ([]model.ActorSupplement, error) {
	if b == nil || b.pages == nil {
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

	if root, set := b.sites[a.ID]; set {
		return b.LookupKnown(ctx, a, movies, root)
	}
	indexDoc, err := b.pages.Get(ctx, bitfanIndex)
	if err != nil {
		return nil, err
	}
	siteRoot, matched, err := bitfanMatchOwners(indexDoc, a.Name)
	if err != nil || !matched {
		return nil, err
	}
	return b.lookupSite(ctx, a, movies, siteRoot)
}

// LookupKnown re-verifies a previously recorded official Bitfan site root URL.
func (b *Bitfan) LookupKnown(ctx context.Context, a model.ActorInfo, movies []model.MovieInfo, recordID string) ([]model.ActorSupplement, error) {
	if b == nil || b.pages == nil {
		return nil, errInvalidPage
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	siteRoot, ok := bitfanSiteRoot(recordID)
	if !ok {
		return nil, errInvalidPage
	}
	if configured, set := b.sites[a.ID]; set && configured != siteRoot {
		return nil, nil
	}
	if sodCredits(a, movies, "SODクリエイト") == "" {
		return nil, nil
	}
	return b.lookupSite(ctx, a, movies, siteRoot)
}

func (b *Bitfan) lookupSite(ctx context.Context, a model.ActorInfo, movies []model.MovieInfo, siteRoot string) ([]model.ActorSupplement, error) {
	siteURL, err := url.Parse(siteRoot)
	if err != nil {
		return nil, errInvalidPage
	}

	homeDoc, err := b.pages.Get(ctx, siteRoot)
	if err != nil {
		return nil, err
	}
	if !bitfanIsClubPage(homeDoc) {
		return nil, fmt.Errorf("%w: missing bitfan club layout", errInvalidPage)
	}
	if !bitfanVerifySiteTitle(homeDoc, a.Name) {
		return nil, nil
	}

	profileURL, ok := bitfanProfileURL(homeDoc, siteURL)
	if !ok {
		return nil, nil
	}

	bioDoc, err := b.pages.Get(ctx, profileURL)
	if err != nil {
		return nil, err
	}
	article := bioDoc.Find("article .c-clubWysiwyg").First()
	if article.Length() == 0 {
		return nil, fmt.Errorf("%w: missing bitfan profile article", errInvalidPage)
	}
	if title := strings.TrimSpace(bioDoc.Find("title").First().Text()); title != "" && !bitfanMatchNameBoundary(title, a.Name) {
		return nil, nil
	}
	if heading := strings.TrimSpace(bioDoc.Find("article .c-clubTitle").First().Text()); heading != "" && !bitfanIsProfileLabel(heading) {
		return nil, nil
	}

	profile := bitfanParseProfile(article, a.Name)
	if !profile.matchedName || profile.conflict || profile.studio == "" || profile.debutYear == 0 {
		return nil, nil
	}
	credits := sodCredits(a, movies, profile.studio)
	if credits == "" {
		return nil, nil
	}
	if !compatibleDebut(a, movies, profile.debutYear, profile.debutMonth) {
		return nil, nil
	}
	if profile.debutDay > 0 && !compatibleExactDebut(a, movies, profile.debutYear, profile.debutMonth, profile.debutDay) {
		return nil, nil
	}
	if profile.hasBirthday {
		if existing := time.Time(a.Birthday); !existing.IsZero() &&
			(existing.Year() != profile.birthday.Year() || existing.Month() != profile.birthday.Month() || existing.Day() != profile.birthday.Day()) {
			return nil, nil
		}
		if profile.debutYear-profile.birthday.Year() < 18 {
			return nil, nil
		}
	} else if existing := time.Time(a.Birthday); !existing.IsZero() && profile.debutYear-existing.Year() < 18 {
		return nil, nil
	}
	if profile.height > 0 && a.Height > 0 && a.Height != profile.height {
		return nil, nil
	}

	profileBase, err := url.Parse(profileURL)
	if err != nil {
		return nil, errInvalidPage
	}
	movieImages, movieNumbers := sodMovieArtifacts(movies)
	var images []string
	if photo := bitfanFirstOfficialPhoto(article, profileBase, movieImages, movieNumbers); photo != "" {
		images = []string{photo}
	}
	if len(images) == 0 && profile.summary == "" && !profile.hasBirthday && len(profile.aliases) == 0 {
		return nil, nil
	}

	fields := model.ActorInfo{
		Name:     profile.name,
		Homepage: profileURL,
		Summary:  profile.summary,
		Aliases:  profile.aliases,
		Images:   images,
		Height:   profile.height,
	}
	if profile.hasBirthday {
		fields.Birthday = datatypes.Date(profile.birthday)
	}
	// Never synthesize a debut day when only year or year-month is published.
	if profile.debutDay > 0 {
		fields.DebutDate = datatypes.Date(time.Date(profile.debutYear, time.Month(profile.debutMonth), profile.debutDay, 0, 0, 0, 0, time.UTC))
	} else if profile.debutMonth > 0 {
		fields.DebutMonth = fmt.Sprintf("%04d-%02d", profile.debutYear, profile.debutMonth)
	}

	return []model.ActorSupplement{{
		RecordID: siteRoot,
		Evidence: fmt.Sprintf("bitfan official profile %s (%s, debut %s); credits %s", profileURL, profile.studio, formatDebutEvidence(profile.debutYear, profile.debutMonth, profile.debutDay), credits),
		Fields:   fields,
	}}, nil
}

const (
	bitfanS3RegionalHost = "bitfan-id.s3.ap-northeast-1.amazonaws.com"
	bitfanS3GlobalHost   = "bitfan-id.s3.amazonaws.com"
	bitfanS3PathHost     = "s3.ap-northeast-1.amazonaws.com"
	bitfanStorePrefix    = "/store/"
	bitfanPathPrefix     = "/bitfan-id/store/"
)

var (
	bitfanHexStemPattern     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	bitfanProfilePathAllowed = regexp.MustCompile(`^/(?:contents(?:/menu)?/[0-9]+|profiles?)/?$`)
	bitfanBirthdayPatterns   = []*regexp.Regexp{
		regexp.MustCompile(`([12][0-9]{3})\s*年\s*([0-9]{1,2})\s*月\s*([0-9]{1,2})\s*日\s*(?:生まれ|生|誕生)`),
		regexp.MustCompile(`(?:生年月日|誕生日)\s*[:：]\s*([12][0-9]{3})\s*[年./-]\s*([0-9]{1,2})\s*[月./-]\s*([0-9]{1,2})\s*日?`),
	}
	bitfanDebutYMDPattern  = regexp.MustCompile(`([12][0-9]{3})\s*年\s*([0-9]{1,2})\s*月\s*([0-9]{1,2})\s*日`)
	bitfanDebutYMPattern   = regexp.MustCompile(`([12][0-9]{3})\s*年\s*([0-9]{1,2})\s*月`)
	bitfanDebutYearPattern = regexp.MustCompile(`([12][0-9]{3})\s*年`)
	bitfanDebutClauseBreak = regexp.MustCompile(`(?:。|生まれ|誕生|生年月日|誕生日)`)
	bitfanHeightPattern    = regexp.MustCompile(`(?:身長\s*[:：]?\s*|(?:\b|[^a-zA-Z0-9])T)([12][0-9]{2})\s*(?:cm)?(?:\b|[^0-9])`)
	bitfanSODStarPattern   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])sod\s*star(?:$|[^a-z0-9])`)
	bitfanSODCreatePattern = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])sod\s*(?:クリエイト|create)(?:$|[^a-z0-9])`)
	bitfanBracketedPattern = regexp.MustCompile(`^(.+?)\s*[（(]([^（）()]+)[）)]\s*$`)
)

type bitfanProfile struct {
	name        string
	matchedName bool
	aliases     []string
	hasBirthday bool
	birthday    time.Time
	debutYear   int
	debutMonth  int
	debutDay    int
	studio      string
	height      int
	summary     string
	conflict    bool
}

func bitfanMatchOwners(doc *goquery.Document, actorName string) (string, bool, error) {
	base, err := url.Parse(bitfanIndex)
	if err != nil {
		return "", false, errInvalidPage
	}
	var (
		validEntries int
		matchedHosts = sets.NewOrderedSet[string]()
		siteRoots    = make(map[string]string)
		ambiguous    bool
	)
	doc.Find("a.p-owners__item[href]").Each(func(_ int, item *goquery.Selection) {
		rawHref, ok := item.Attr("href")
		if !ok {
			return
		}
		rawHref = strings.TrimSpace(rawHref)
		siteName := strings.TrimSpace(item.Find("p.p-owners__siteName").First().Text())
		if rawHref == "" || siteName == "" {
			return
		}
		ref, err := url.Parse(rawHref)
		if err != nil {
			return
		}
		u := base.ResolveReference(ref)
		if u.Scheme != "https" || u.Host == "" {
			return
		}
		validEntries++
		if !bitfanMatchSiteName(siteName, actorName) {
			return
		}
		host := strings.ToLower(u.Host)
		matchedHosts.Add(host)
		root, ok := bitfanSiteRoot(u.String())
		if !ok {
			siteRoots[host] = ""
			return
		}
		if prev, seen := siteRoots[host]; seen && prev != root {
			ambiguous = true
			return
		}
		siteRoots[host] = root
	})
	if validEntries == 0 {
		return "", false, fmt.Errorf("%w: missing bitfan owner entries", errInvalidPage)
	}
	if ambiguous || matchedHosts.Len() != 1 {
		return "", false, nil
	}
	onlyHost := matchedHosts.AsSlice()[0]
	root := siteRoots[onlyHost]
	if root == "" {
		return "", false, nil
	}
	return root, true, nil
}

func bitfanSiteRoot(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	u.Host = strings.ToLower(u.Host)
	if !validPage(u) || !bitfanSite.MatchString(u.Host) {
		return "", false
	}
	if u.Path != "" && u.Path != "/" {
		return "", false
	}
	return "https://" + u.Host + "/", true
}

func bitfanIsClubPage(doc *goquery.Document) bool {
	return doc.Find(".l-clubWrapper, .l-clubHeader, .l-clubMenu__items a[href], .p-clubNavigation__items a[href], .t-clubBlurWrapper").Length() > 0
}

func bitfanVerifySiteTitle(doc *goquery.Document, actorName string) bool {
	candidates := []string{
		doc.Find("title").First().Text(),
		doc.Find(".l-clubHeader__name img[alt]").First().AttrOr("alt", ""),
		doc.Find(".l-clubHeader__name").First().Text(),
		doc.Find(".l-clubMenu__summary__name img[alt]").First().AttrOr("alt", ""),
		doc.Find(".p-clubRegistrationArea__cost").First().Text(),
	}
	for _, c := range candidates {
		if bitfanMatchSiteName(c, actorName) {
			return true
		}
	}
	return false
}

func bitfanProfileURL(doc *goquery.Document, siteURL *url.URL) (string, bool) {
	links := doc.Find(".l-clubMenu__items a[href], .p-clubNavigation__items a[href]")
	if links.Length() == 0 {
		links = doc.Find("nav a[href]")
	}
	found := sets.NewOrderedSet[string]()
	links.Each(func(_ int, a *goquery.Selection) {
		if !bitfanIsProfileLabel(a.Text()) {
			return
		}
		raw, ok := a.Attr("href")
		if !ok {
			return
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		ref, err := url.Parse(raw)
		if err != nil {
			return
		}
		u := siteURL.ResolveReference(ref)
		u.Host = strings.ToLower(u.Host)
		if !validPage(u) || !strings.EqualFold(u.Host, siteURL.Host) {
			return
		}
		trimmed := strings.TrimSuffix(u.Path, "/")
		if trimmed == "" || strings.Contains(u.Path, "//") || path.Clean(u.Path) != trimmed || !bitfanProfilePathAllowed.MatchString(u.Path) {
			return
		}
		u.Path = trimmed
		found.Add(u.String())
	})
	if found.Len() != 1 {
		return "", false
	}
	return found.AsSlice()[0], true
}

func bitfanIsProfileLabel(raw string) bool {
	label := strings.ToLower(compact(raw))
	return label == "profile" || label == "プロフィール"
}

func bitfanMatchSiteName(siteName, actorName string) bool {
	normalized := strings.ToLower(norm.NFKC.String(siteName))
	if !bitfanHasOfficialMarker(normalized) {
		return false
	}
	return bitfanMatchNameBoundary(siteName, actorName)
}

func bitfanMatchNameBoundary(text, actorName string) bool {
	want := []rune(strings.ToLower(compact(actorName)))
	if len(want) == 0 {
		return false
	}
	hay := []rune(strings.ToLower(norm.NFKC.String(text)))
	lastASCII := isASCIIAlnum(want[len(want)-1])
	for i := 0; i < len(hay); i++ {
		if hay[i] != want[0] {
			continue
		}
		if i > 0 && !isNameBoundaryRune(hay[i-1]) {
			continue
		}
		j := i + 1
		k := 1
		for k < len(want) && j < len(hay) {
			if unicode.IsSpace(hay[j]) {
				j++
				continue
			}
			if hay[j] != want[k] {
				break
			}
			j++
			k++
		}
		if k != len(want) {
			continue
		}
		if j == len(hay) || isNameBoundaryRune(hay[j]) {
			return true
		}
		if bitfanStartsWithOfficialSuffix(hay[j:], lastASCII) {
			return true
		}
	}
	return false
}

func bitfanHasOfficialMarker(lowerNFKC string) bool {
	for _, jp := range []string{
		"公式サイト", "公式ファンクラブ", "公式ホームページ", "公式hp", "公式web", "公式fc",
		"オフィシャルサイト", "オフィシャルファンクラブ", "オフィシャルweb", "オフィシャルhp", "オフィシャルfc", "オフィシャル",
	} {
		if strings.Contains(lowerNFKC, jp) {
			return true
		}
	}
	runes := []rune(lowerNFKC)
	target := []rune("official")
	for i := 0; i+len(target) <= len(runes); i++ {
		if !slices.Equal(runes[i:i+len(target)], target) {
			continue
		}
		if i > 0 && isASCIIAlnum(runes[i-1]) {
			continue
		}
		if i+len(target) < len(runes) && isASCIIAlnum(runes[i+len(target)]) {
			continue
		}
		return true
	}
	return false
}

func bitfanStartsWithOfficialSuffix(tail []rune, prevASCII bool) bool {
	s := string(tail)
	for _, jp := range []string{
		"公式サイト", "公式ファンクラブ", "公式ホームページ", "公式hp", "公式web", "公式fc",
		"オフィシャル",
	} {
		if strings.HasPrefix(s, jp) {
			return true
		}
	}
	if !prevASCII && strings.HasPrefix(s, "official") {
		rest := tail[len("official"):]
		if len(rest) == 0 || !isASCIIAlnum(rest[0]) {
			return true
		}
	}
	return false
}

func isNameBoundaryRune(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	if r == 'ー' {
		return false
	}
	return unicode.IsPunct(r) || unicode.IsSymbol(r)
}

func isASCIIAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func bitfanFirstOfficialPhoto(article *goquery.Selection, base *url.URL, movieImages, movieNumbers []string) string {
	var photo string
	article.Find("img[src]").EachWithBreak(func(_ int, img *goquery.Selection) bool {
		if img.ParentsUntilSelection(article).Filter("a[href]").Length() > 0 {
			return true
		}
		raw, _ := img.Attr("src")
		if u := bitfanOfficialPhotoURL(base, raw, movieImages, movieNumbers); u != "" {
			photo = u
			return false
		}
		return true
	})
	return photo
}

func bitfanOfficialPhotoURL(base *url.URL, raw string, movieImages, movieNumbers []string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u := base.ResolveReference(ref)
	if u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return ""
	}
	u.Host = strings.ToLower(u.Host)
	if path.Clean(u.Path) != u.Path {
		return ""
	}
	var file string
	switch u.Host {
	case bitfanS3RegionalHost, bitfanS3GlobalHost:
		if !strings.HasPrefix(u.Path, bitfanStorePrefix) {
			return ""
		}
		file = strings.TrimPrefix(u.Path, bitfanStorePrefix)
	case bitfanS3PathHost:
		if !strings.HasPrefix(u.Path, bitfanPathPrefix) {
			return ""
		}
		file = strings.TrimPrefix(u.Path, bitfanPathPrefix)
	default:
		return ""
	}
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
	if stem == "" || hasNonPortraitImageToken(lowerFile, stem) {
		return ""
	}
	if !bitfanHexStemPattern.MatchString(stem) && hasMovieArtifactToken(stem, movieNumbers) {
		return ""
	}
	return canonical
}

func hasNonPortraitImageToken(lowerFile, stem string) bool {
	if strings.Contains(lowerFile, ".resize.") {
		return true
	}
	for _, token := range []string{
		"comming_soon", "coming_soon", "noimage", "no_image", "no-image",
		"placeholder", "thumb", "banner", "logo", "icon",
	} {
		if strings.Contains(stem, token) {
			return true
		}
	}
	return stem == "small" || strings.HasSuffix(stem, "_small") || strings.HasSuffix(stem, "-small")
}

func hasMovieArtifactToken(stem string, movieNumbers []string) bool {
	for _, token := range []string{"movie", "video", "jacket", "cover", "package", "poster", "sample", "dvd"} {
		if strings.Contains(stem, token) {
			return true
		}
	}
	if sodMovieCodePattern.MatchString(stem) {
		return true
	}
	for _, num := range movieNumbers {
		if strings.Contains(stem, num) {
			return true
		}
	}
	return false
}

func bitfanParseProfile(article *goquery.Selection, actorName string) bitfanProfile {
	var (
		out          bitfanProfile
		aliasSet     = sets.NewOrderedSet[string]()
		summaryParas []string
		seenJapanese bool
		pastDivider  bool
	)
	blocks := article.ChildrenFiltered("p, div, ul, ol, h2, h3, h4, blockquote, hr")
	if blocks.Length() == 0 {
		blocks = article
	}
	blocks.EachWithBreak(func(_ int, block *goquery.Selection) bool {
		if goquery.NodeName(block) == "hr" {
			if seenJapanese {
				pastDivider = true
			}
			return true
		}
		lines := extractSelectionLines(block)
		if len(lines) == 0 {
			return true
		}
		if len(lines) == 1 && isDividerLine(lines[0]) {
			if seenJapanese {
				pastDivider = true
			}
			return true
		}
		blockHasJP := slices.ContainsFunc(lines, containsJapanese)
		if pastDivider && !blockHasJP {
			return false
		}
		if blockHasJP {
			seenJapanese = true
		}
		if !blockHasJP {
			return true
		}
		if block.Find("a[href]").Length() > 0 && bitfanBlockIsLinkPromo(lines) {
			return true
		}

		var keptLines []string
		for _, line := range lines {
			if isDividerLine(line) {
				if seenJapanese {
					pastDivider = true
				}
				continue
			}
			if bitfanIsLinkOrPromoLine(line) {
				continue
			}
			if aliasLabel, values, ok := bitfanParseLabelLine(line); ok {
				switch aliasLabel {
				case "alias":
					for _, alias := range values {
						if bitfanAcceptAlias(alias, actorName) {
							aliasSet.Add(alias)
						}
					}
				case "fan":
					// Fan club names are not actor aliases.
				}
				continue
			}
			if name, extraAliases, ok := bitfanParseNameHeadingLine(line, actorName); ok {
				out.matchedName = true
				if out.name == "" {
					out.name = name
				}
				for _, alias := range extraAliases {
					if bitfanAcceptAlias(alias, actorName) {
						aliasSet.Add(alias)
					}
				}
				continue
			}
			if !out.matchedName && bitfanMatchNameBoundary(line, actorName) {
				out.matchedName = true
				if out.name == "" {
					out.name = strings.TrimSpace(actorName)
				}
			}

			bitfanExtractFacts(&out, line)
			if containsJapanese(line) {
				keptLines = append(keptLines, line)
			}
		}
		if len(keptLines) > 0 {
			summaryParas = append(summaryParas, strings.Join(keptLines, "\n"))
		}
		return true
	})

	if out.name == "" && out.matchedName {
		out.name = strings.TrimSpace(actorName)
	}
	out.aliases = aliasSet.AsSlice()
	out.summary = strings.Join(summaryParas, "\n\n")
	return out
}

func bitfanExtractFacts(out *bitfanProfile, line string) {
	nfkc := norm.NFKC.String(line)

	for _, re := range bitfanBirthdayPatterns {
		for _, m := range re.FindAllStringSubmatch(nfkc, -1) {
			bday, ok := parseValidBirthDate(m[1], m[2], m[3])
			if !ok {
				continue
			}
			if out.hasBirthday && !out.birthday.Equal(bday) {
				out.conflict = true
			}
			out.hasBirthday = true
			out.birthday = bday
		}
	}

	if y, m, d, ok := parseDebutFromLine(nfkc); ok {
		mergeDebutFact(&out.debutYear, &out.debutMonth, &out.debutDay, &out.conflict, y, m, d)
	}

	if bitfanSODStarPattern.MatchString(nfkc) {
		out.studio = "SOD star"
	} else if out.studio == "" && bitfanSODCreatePattern.MatchString(nfkc) {
		out.studio = "SODクリエイト"
	}

	if m := bitfanHeightPattern.FindStringSubmatch(nfkc); m != nil {
		if h, err := strconv.Atoi(m[1]); err == nil && h >= 130 && h <= 200 {
			if out.height != 0 && out.height != h {
				out.conflict = true
			}
			out.height = h
		}
	}
}

func bitfanParseNameHeadingLine(line, actorName string) (string, []string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || len([]rune(trimmed)) > 80 {
		return "", nil, false
	}
	if strings.EqualFold(compact(trimmed), compact(actorName)) {
		return trimmed, nil, true
	}
	m := bitfanBracketedPattern.FindStringSubmatch(trimmed)
	if m == nil {
		return "", nil, false
	}
	mainName := strings.TrimSpace(m[1])
	inner := strings.TrimSpace(m[2])
	if !strings.EqualFold(compact(mainName), compact(actorName)) {
		return "", nil, false
	}
	return mainName, splitAliasValues(inner), true
}

func bitfanParseLabelLine(line string) (string, []string, bool) {
	nfkc := norm.NFKC.String(strings.TrimSpace(line))
	idx := strings.IndexRune(nfkc, ':')
	if idx <= 0 {
		return "", nil, false
	}
	key := strings.ToLower(compact(nfkc[:idx]))
	val := strings.TrimSpace(nfkc[idx+1:])
	switch key {
	case "愛称", "ニックネーム", "別名", "旧名", "旧芸名", "nickname":
		return "alias", splitAliasValues(val), true
	case "ファンネーム", "ファン名", "ファンクラブ名", "fanname":
		return "fan", nil, true
	default:
		return "", nil, false
	}
}

func splitAliasValues(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '、' || r == ',' || r == '/' || r == '／' || r == '・'
	})
	var out []string
	for _, part := range parts {
		if cleaned := strings.TrimSpace(part); cleaned != "" {
			out = append(out, cleaned)
		}
	}
	return out
}

func bitfanAcceptAlias(alias, actorName string) bool {
	alias = strings.TrimSpace(alias)
	if alias == "" || len([]rune(alias)) > 40 {
		return false
	}
	if strings.EqualFold(compact(alias), compact(actorName)) {
		return false
	}
	lower := strings.ToLower(norm.NFKC.String(alias))
	return !strings.Contains(lower, "http://") && !strings.Contains(lower, "https://") && !strings.Contains(lower, "www.")
}

func bitfanBlockIsLinkPromo(lines []string) bool {
	for _, line := range lines {
		if bitfanIsLinkOrPromoLine(line) {
			return true
		}
	}
	return false
}

func bitfanIsLinkOrPromoLine(line string) bool {
	lower := strings.ToLower(norm.NFKC.String(strings.TrimSpace(line)))
	if lower == "" {
		return true
	}
	for _, token := range []string{
		"http://", "https://", "www.",
		"official x", "official instagram", "official twitter", "official tiktok", "official youtube",
		"公式x", "公式instagram", "公式twitter", "公式tiktok", "公式youtube", "公式sns",
		"x.com/", "twitter.com/", "instagram.com/", "tiktok.com/", "youtube.com/", "youtu.be/",
		"bitfanでは", "bitfanで", "ファンクラブでは", "ファンクラブで",
		"会員登録", "有料会員", "会員限定", "ご入会", "入会はこちら",
		"応援よろしく", "これからも応援", "お問い合わせ", "チケット",
		"オフショット", "ブログなどを通して", "裏側をお届け",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func extractSelectionLines(sel *goquery.Selection) []string {
	var b strings.Builder
	for _, node := range sel.Nodes {
		writeNodeTextWithBreaks(node, &b)
		b.WriteByte('\n')
	}
	raw := strings.ReplaceAll(b.String(), "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func writeNodeTextWithBreaks(n *html.Node, b *strings.Builder) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(n.Data)
	case html.ElementNode:
		switch strings.ToLower(n.Data) {
		case "script", "style", "noscript", "svg", "template":
			return
		case "br":
			b.WriteByte('\n')
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeNodeTextWithBreaks(c, b)
		}
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeNodeTextWithBreaks(c, b)
		}
	}
}

func isDividerLine(s string) bool {
	return strings.Trim(compact(s), "-ー―－—=_~～*＊・=＝") == ""
}

func containsJapanese(s string) bool {
	for _, r := range s {
		if unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Han) {
			return true
		}
	}
	return false
}

func parseValidBirthDate(ys, ms, ds string) (time.Time, bool) {
	y, err1 := strconv.Atoi(ys)
	m, err2 := strconv.Atoi(ms)
	d, err3 := strconv.Atoi(ds)
	if err1 != nil || err2 != nil || err3 != nil {
		return time.Time{}, false
	}
	if y < 1950 || y > time.Now().Year()-18 || m < 1 || m > 12 || d < 1 || d > 31 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != m || t.Day() != d {
		return time.Time{}, false
	}
	return t, true
}

func mergeDebutFact(year, month, day *int, conflict *bool, y, m, d int) {
	if *year == 0 {
		*year, *month, *day = y, m, d
		return
	}
	if *year != y || (*month != 0 && m != 0 && *month != m) || (*day != 0 && d != 0 && *day != d) {
		*conflict = true
		return
	}
	if *month == 0 && m != 0 {
		*month = m
	}
	if *day == 0 && d != 0 {
		*day = d
	}
}

func parseDebutFromLine(nfkc string) (year, month, day int, ok bool) {
	idx := strings.Index(nfkc, "デビュー")
	if idx <= 0 {
		return 0, 0, 0, false
	}
	prefix := nfkc[:idx]
	if breaks := bitfanDebutClauseBreak.FindAllStringIndex(prefix, -1); len(breaks) > 0 {
		prefix = prefix[breaks[len(breaks)-1][1]:]
	}
	runes := []rune(prefix)
	if len(runes) > 48 {
		prefix = string(runes[len(runes)-48:])
	}
	if matches := bitfanDebutYMDPattern.FindAllStringSubmatch(prefix, -1); len(matches) > 0 {
		m := matches[len(matches)-1]
		y, err1 := strconv.Atoi(m[1])
		mo, err2 := strconv.Atoi(m[2])
		d, err3 := strconv.Atoi(m[3])
		if err1 == nil && err2 == nil && err3 == nil {
			t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
			if t.Year() == y && int(t.Month()) == mo && t.Day() == d {
				return y, mo, d, true
			}
		}
	}
	if matches := bitfanDebutYMPattern.FindAllStringSubmatch(prefix, -1); len(matches) > 0 {
		m := matches[len(matches)-1]
		y, err1 := strconv.Atoi(m[1])
		mo, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil && mo >= 1 && mo <= 12 {
			return y, mo, 0, true
		}
	}
	if matches := bitfanDebutYearPattern.FindAllStringSubmatch(prefix, -1); len(matches) > 0 {
		m := matches[len(matches)-1]
		y, err := strconv.Atoi(m[1])
		if err == nil {
			return y, 0, 0, true
		}
	}
	return 0, 0, 0, false
}

func compatibleExactDebut(a model.ActorInfo, movies []model.MovieInfo, year, month, day int) bool {
	debut := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if debut.Year() != year || int(debut.Month()) != month || debut.Day() != day {
		return false
	}
	if d := time.Time(a.DebutDate); !d.IsZero() && (d.Year() != year || int(d.Month()) != month || d.Day() != day) {
		return false
	}
	for _, m := range movies {
		d := time.Time(m.ReleaseDate)
		if !d.IsZero() && d.Before(debut) {
			return false
		}
	}
	return true
}

func formatDebutEvidence(year, month, day int) string {
	switch {
	case day > 0:
		return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
	case month > 0:
		return fmt.Sprintf("%04d-%02d", year, month)
	default:
		return fmt.Sprintf("%04d", year)
	}
}
