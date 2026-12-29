package actorprofile

import (
	"testing"
	"time"

	"github.com/metatube-community/metatube-sdk-go/model"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func TestStudioEvidenceUsesDistinctExactCredits(t *testing.T) {
	person := model.ActorInfo{ID: "xA", Provider: "JavDBActor", Name: "甲乙"}
	ref := model.ActorRef{Name: person.Name, ID: person.ID, Provider: person.Provider}
	a := model.MovieInfo{Provider: "JavDB", ID: "one", Number: "ABC-123", Maker: "SOD Create", Actors: []string{person.Name}, ActorRefs: []model.ActorRef{ref}, ReleaseDate: datatypes.Date(time.Date(2022, 4, 9, 0, 0, 0, 0, time.UTC))}
	b := a
	b.ID = "two"
	b.Number = "ABC-456"
	b.Maker = "SODクリエイト"
	b.Label = "SODstar"
	require.NotEmpty(t, sodCredits(person, []model.MovieInfo{a, b}, "ＳＯＤ star"))
	require.NotEmpty(t, sodCredits(person, []model.MovieInfo{a, b}, "SODクリエイト"))
	require.Empty(t, sodCredits(person, []model.MovieInfo{a, b}, "other"))
	require.Empty(t, sodCredits(person, []model.MovieInfo{b, b}, "SODstar"))
	require.True(t, compatibleDebut(person, []model.MovieInfo{a, b}, 2022, 4))
	require.False(t, compatibleDebut(person, []model.MovieInfo{a, b}, 2022, 5))
	for _, mutate := range []func(*model.MovieInfo){
		func(m *model.MovieInfo) { m.ID = a.ID },
		func(m *model.MovieInfo) { m.Number = a.Number },
		func(m *model.MovieInfo) { m.Actors = append(m.Actors, "丙") },
		func(m *model.MovieInfo) { m.Label = "" },
		func(m *model.MovieInfo) { m.ActorRefs = nil },
		func(m *model.MovieInfo) { other := ref; other.ID = "xa"; m.ActorRefs = []model.ActorRef{other} },
	} {
		candidate := b
		mutate(&candidate)
		require.Empty(t, sodCredits(person, []model.MovieInfo{a, candidate}, "SODstar"))
	}
}
