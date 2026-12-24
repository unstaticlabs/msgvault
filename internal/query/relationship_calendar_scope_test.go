package query

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The rank, population and temperature of a calendar compare a person with
// others. For a limited caller, the others are those of the visible sources.
func TestScopedRelationshipCalendarRanksWithinVisibleSources(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t).WithRelationshipIndex()
	first := b.AddSource("first@example.test")
	second := b.AddSource("second@example.test")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	b.AddOwnerParticipant(first, owner)
	b.AddOwnerParticipant(second, owner)
	people := map[string]int64{}
	add := func(source int64, name string, messages int) {
		if people[name] == 0 {
			people[name] = b.AddParticipant(name+"@example.test", "example.test", name)
		}
		for i := range messages {
			at := time.Date(2025, 3, 1+i, 12, 0, 0, 0, time.UTC)
			id := b.AddMessage(MessageOpt{SourceID: source, Subject: "Synthetic", SentAt: at})
			b.AddFrom(id, people[name], name)
			b.AddTo(id, owner, "Owner")
		}
	}
	add(first, "quiet", 1)
	add(first, "shared", 3)
	add(second, "shared", 4)
	add(second, "busy", 9)
	engine := b.BuildEngine()

	for _, tc := range []struct {
		name             string
		visible          []int64
		person           string
		rank, population int64
		temperature      int
	}{
		{"whole archive", nil, "quiet", 3, 3, 0},
		{"first source", []int64{first}, "quiet", 2, 2, 0},
		{"second source", []int64{second}, "busy", 1, 2, 100},
		{"both sources", []int64{first, second}, "quiet", 3, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			var analyzer RelationshipCalendarAnalyzer = engine
			if tc.visible != nil {
				scoped, ok := NewScopedEngine(engine, tc.visible).(RelationshipCalendarAnalyzer)
				require.True(ok)
				analyzer = scoped
			}
			response, err := analyzer.RelationshipCalendar(t.Context(), RelationshipCalendarRequest{CanonicalID: people[tc.person], Year: 2025})
			require.NoError(err)
			assert.Equal(tc.rank, response.Current.Rank)
			assert.Equal(tc.population, response.Current.Population)
			assert.Equal(tc.temperature, response.Current.Temperature)
			require.Len(response.Annual, 1)
			assert.Equal(2025, response.Annual[0].Year)
			assert.Equal(tc.rank, response.Annual[0].Rank)
			assert.Equal(tc.population, response.Annual[0].Population)
			assert.Equal(tc.temperature, response.Annual[0].Temperature)
			assert.Equal(tc.temperature, response.PeakTemperature)
			assert.Equal(2025, response.PeakYear)
		})
	}

	// Every source visible gives the published values, also the signals.
	request := RelationshipCalendarRequest{CanonicalID: people["shared"], Year: 2025}
	published, err := engine.RelationshipCalendar(t.Context(), request)
	require.NoError(t, err)
	scoped, ok := NewScopedEngine(engine, []int64{first, second}).(RelationshipCalendarAnalyzer)
	require.True(t, ok)
	computed, err := scoped.RelationshipCalendar(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, published, computed)
}
