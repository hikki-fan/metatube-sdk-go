package number

import (
	"path"
	"regexp"
	"strings"
)

// restoreTags are suffixes appended by AI mosaic-restoration tools, which
// are not a part of the movie number. For instance, Jasna appends "-LTX"
// when the LTX restoration model is used (e.g. "ABP-030-LTX"), and such
// numbers must be trimmed to "ABP-030" before searching, otherwise they
// cannot be matched by any provider.
const restoreTags = `ltx|basicvsr(?:\+\+)?`

var (
	westernSceneRe = regexp.MustCompile(`(?i)\b([a-z\d]*[a-z][a-z\d]*(?:[-_][a-z\d]+)*\.(?:(?:19|20)\d{2}|\d{2})\.(?:0[1-9]|1[0-2])\.(?:0[1-9]|[12]\d|3[01])(?:[-_](?:c|uc))?)(?:_(?:` + restoreTags + `))*\b`)
	westernExtRe   = regexp.MustCompile(`(?i)^\.\d{2}(?:[-_](?:c|uc))?$`)
	westernExactRe = regexp.MustCompile(`(?i)^([a-z\d]*[a-z][a-z\d]*(?:[-_][a-z\d]+)*)\.((?:19|20)\d{2}|\d{2})\.(0[1-9]|1[0-2])\.(0[1-9]|[12]\d|3[01])(?:[-_](?:c|uc))?$`)
)

func isWesternExt(s, ext string) bool {
	return westernExtRe.MatchString(ext) && westernSceneRe.MatchString(s)
}

func expandWesternYear(year string) string {
	if len(year) != 2 {
		return year
	}
	if year >= "70" {
		return "19" + year
	}
	return "20" + year
}

func parseWesternParts(s string) (studio, year, month, day string, ok bool) {
	ss := westernExactRe.FindStringSubmatch(strings.TrimSpace(s))
	if len(ss) != 5 {
		return "", "", "", "", false
	}
	return ss[1], ss[2], ss[3], ss[4], true
}

// IsWestern returns true if the number belongs to a Western adult scene (Studio.YY.MM.DD or Studio.YYYY.MM.DD).
func IsWestern(s string) bool {
	_, _, _, _, ok := parseWesternParts(s)
	return ok
}

// WesternCanonical returns the canonical 4-digit year representation
// (Studio.YYYY.MM.DD) for a Western scene number, preserving studio casing
// while stripping any optional -C/-UC subtitle suffix.
// 欧美片商日期格式规范化为四位年份（00-69 => 2000-2069，70-99 => 1970-1999），
// 供缓存键归一化与等价比对使用。
func WesternCanonical(s string) (string, bool) {
	studio, year, month, day, ok := parseWesternParts(s)
	if !ok {
		return "", false
	}
	return studio + "." + expandWesternYear(year) + "." + month + "." + day, true
}

// WesternYearAlternate converts between 2-digit and 4-digit year formats for Western scene numbers.
// 在欧美片商日期格式的两位年份与四位年份之间互相转换，仅生成与原值等价的年份写法。
func WesternYearAlternate(s string) (string, bool) {
	studio, year, month, day, ok := parseWesternParts(s)
	if !ok {
		return "", false
	}
	var altYear string
	switch len(year) {
	case 2:
		altYear = expandWesternYear(year)
	case 4:
		shortYear := year[2:]
		// 仅当两位年份可无歧义还原为原四位年份（1970-2069）时才生成短年份补查词。
		if expandWesternYear(shortYear) != year {
			return "", false
		}
		altYear = shortYear
	default:
		return "", false
	}
	return studio + "." + altYear + "." + month + "." + day, true
}

// WesternEquivalent returns true if two Western scene numbers represent the same release
// regardless of case, -C/-UC subtitle suffixes, or 2-digit vs 4-digit year formatting.
func WesternEquivalent(a, b string) bool {
	studioA, yearA, monthA, dayA, okA := parseWesternParts(a)
	studioB, yearB, monthB, dayB, okB := parseWesternParts(b)
	if !okA || !okB {
		return false
	}
	return strings.EqualFold(studioA, studioB) &&
		expandWesternYear(yearA) == expandWesternYear(yearB) &&
		monthA == monthB &&
		dayA == dayB
}

func Trim(s string) string {
	const maxExtLength = 7
	if ext := path.Ext(s); len(ext) < maxExtLength && !isWesternExt(s, ext) {
		s = s[:len(s)-len(ext)] // trim extension
	}
	s = regexp.MustCompile(`(?i)([a-z\d]+\.(?:com|net|top|xyz|tv))(?:[^a-z\d]|$)`).
		ReplaceAllString(s, "") // trim domain
	if ss := westernSceneRe.FindStringSubmatch(s); len(ss) > 0 {
		s = ss[1] // preserve dotted Western scene format Studio.YY.MM.DD(-C/-UC)
	} else if ss := regexp.MustCompile(`(?i)([a-z\d]+(?:[-_][a-z\d]{2,})+)`).FindStringSubmatch(s); len(ss) > 0 {
		s = ss[1] // first find number with dashes
	} else if ss = regexp.MustCompile(`(?i)((?:[a-z]+\d|\d+[a-z])[a-z\d]+)`).FindStringSubmatch(s); len(ss) > 1 {
		s = ss[1] // otherwise find number with alphas & digits
	}
	s = regexp.MustCompile(`(?i)^(?:f?hd|sd)[-_](.*$)`).
		ReplaceAllString(s, "${1}") // trim special prefixes
	s = regexp.MustCompile(`(?i)[-_.](dvd|iso|mkv|mp4|c?avi|\d*fps|whole|(f|hhb)?hd\d*|sd\d*|(?:360|480|720|1080|2160)[pi]|X1080X|uncensored|leak|[2468]ks?|[xh]26[45])+`).
		ReplaceAllString(s, "") // trim tags
	s = regexp.MustCompile(`(?i)(^|[-_\s]+)(carib(b?ean)?(com)?(pr)?|1?Pond?o?|10mu(sume)?|paco(paco)?(mama)?|mura(mura)?|Tokyo[-_\s]?Hot)([-_\s]+(?P<pattern>\d{4,}[-_]\d{2,}|[a-z]{1,4}\d{2,4})|$)`).
		ReplaceAllString(s, "${pattern}") // trim makers
	s = regexp.MustCompile(`^(?i)\s*(FC2[-_]?PPV)[-_]`).
		ReplaceAllString(s, "FC2-") // normalize fc2 prefixes
	for re := regexp.MustCompile(`(?i)([-_](c|uc|ch|cd\d{1,2}|` + restoreTags + `)|hhb\d*|ch|A|B|C|D)\s*$`); re.MatchString(s); {
		s = re.ReplaceAllString(s, "") // repeatedly trim suffixes
	}
	return strings.TrimSpace(s)
}

// IsUncensored returns true if the number is belonged to uncensored movie.
// It should be noted that this function is not accurate and can only be
// used to detect number of some certain movie studio.
func IsUncensored(s string) bool {
	return regexp.
		MustCompile(`^(?i)(\d{4,6}[-_]\d{2,3}|(cz|gedo|k|n|kb|se)\d{2,4}|(heyzo|xxx-av|heydouga|kin8)[-_].+)|([hc]0930|h4610|av9898|1000giri)[-_][a-z\d]+$`).
		MatchString(s)
}

// IsFC2 returns true if the number is fc2 video type.
func IsFC2(s string) bool {
	return regexp.
		MustCompile(`^(?i)FC2([-_]?PPV)?[-_]?\d+$`).
		MatchString(s)
}

// IsSpecial returns true if the number is special compare to other regular numbers.
func IsSpecial(s string) bool {
	if IsUncensored(s) || IsFC2(s) {
		return true
	}
	return regexp.
		MustCompile(`^(?i)(gcolle|getchu|gyutto|pcolle|mywife)[-_]?.+$`).
		MatchString(s)
}

// RequiresFaceDetection returns true if the movie cover
// requires face detection.
func RequiresFaceDetection(s string) bool {
	if IsSpecial(s) {
		return true
	}
	if regexp.MustCompile(`(?i)^\d+[a-z]+`).MatchString(s) {
		return true
	}
	if shiroutoRe.MatchString(s) {
		return true
	}
	return false
}
