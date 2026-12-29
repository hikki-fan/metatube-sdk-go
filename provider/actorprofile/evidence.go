package actorprofile

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/metatube-community/metatube-sdk-go/model"
)

var originalNumber = regexp.MustCompile(`^[A-Z]+-[0-9]{3,}$`)

func compact(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, norm.NFKC.String(s))
}

// sodCredits requires distinct, single-actor credits for the exact JavDB identity.
// A SOD Star profile also needs a matching label, beyond the umbrella studio.
func sodCredits(a model.ActorInfo, movies []model.MovieInfo, studio string) string {
	if a.Provider != "JavDBActor" || a.ID == "" || compact(a.Name) == "" {
		return ""
	}
	want := strings.ToLower(compact(studio))
	star := want == "sodstar"
	if !star && want != "sodクリエイト" && want != "sodcreate" {
		return ""
	}
	var proof, second string
	var firstID, firstNumber string
	matchedLabel := false
	for _, m := range movies {
		if m.Provider != "JavDB" || m.ID == "" || !originalNumber.MatchString(m.Number) ||
			len(m.Actors) != 1 || m.Actors[0] != a.Name || len(m.ActorRefs) != 1 {
			continue
		}
		ref := m.ActorRefs[0]
		if ref.Provider != a.Provider || ref.Name != a.Name || ref.ID != a.ID {
			return ""
		}
		maker := strings.ToLower(compact(m.Maker))
		isStar := strings.ToLower(compact(m.Label)) == "sodstar" || maker == "sodstar"
		if !isStar && maker != "sodクリエイト" && maker != "sodcreate" {
			continue
		}
		credit := m.Number + "/" + m.ID
		if proof == "" {
			proof, firstID, firstNumber = credit, m.ID, m.Number
			matchedLabel = isStar
			continue
		}
		if firstNumber == m.Number || firstID == m.ID {
			continue
		}
		if second == "" || (isStar && !matchedLabel) {
			second = credit
			matchedLabel = matchedLabel || isStar
		}
	}
	if second == "" || star && !matchedLabel {
		return ""
	}
	return fmt.Sprintf("%s, %s (%s)", proof, second, want)
}

// Check the precision published by the source. Never synthesize a debut day.
func compatibleDebut(a model.ActorInfo, movies []model.MovieInfo, year, month int) bool {
	if year < 1900 || year > time.Now().Year() || month < 0 || month > 12 {
		return false
	}
	if d := time.Time(a.DebutDate); !d.IsZero() && (d.Year() != year || (month > 0 && int(d.Month()) != month)) {
		return false
	}
	for _, m := range movies {
		d := time.Time(m.ReleaseDate)
		if !d.IsZero() && (d.Year() < year || d.Year() == year && int(d.Month()) < month) {
			return false
		}
	}
	return true
}
