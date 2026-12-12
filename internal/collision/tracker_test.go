package collision

import (
	"hash/fnv"
	"math/rand"
	"strconv"
	"testing"

	"github.com/arloliu/mebo/errs"
	"github.com/stretchr/testify/require"
)

// trackMetric replays the old one-shot TrackMetric behaviour (probe, then
// commit unless the probe found a duplicate name) on top of the Probe/Commit
// split that NumericEncoder/TextEncoder now call directly. It exists purely so
// these tests can express "track this (name, hash) pair" concisely; production
// code never calls it — see blob/numeric_encoder.go's AddMetric /
// blob/text_encoder.go's equivalent for the real call sites.
func trackMetric(tracker *Tracker, name string, hash uint64) error {
	dupName, _, err := tracker.Probe(name, hash)
	if err != nil {
		return err
	}
	if dupName {
		return errs.ErrMetricAlreadyStarted
	}

	tracker.Commit(name, hash)

	return nil
}

func TestNewTracker(t *testing.T) {
	tracker := NewTracker()

	require.NotNil(t, tracker)
	require.Equal(t, 0, tracker.Count())
	require.False(t, tracker.HasCollision())
	require.Empty(t, tracker.GetMetricNames())
}

func TestTracker_ProbeCommit_Success(t *testing.T) {
	tracker := NewTracker()

	// Track first metric
	err := trackMetric(tracker, "cpu.usage", 0x1234567890abcdef)
	require.NoError(t, err)
	require.Equal(t, 1, tracker.Count())
	require.False(t, tracker.HasCollision())
	require.Equal(t, []string{"cpu.usage"}, tracker.GetMetricNames())

	// Track second metric
	err = trackMetric(tracker, "mem.usage", 0xfedcba0987654321)
	require.NoError(t, err)
	require.Equal(t, 2, tracker.Count())
	require.False(t, tracker.HasCollision())
	require.Equal(t, []string{"cpu.usage", "mem.usage"}, tracker.GetMetricNames())
}

func TestTracker_Probe_EmptyName(t *testing.T) {
	tracker := NewTracker()

	dupName, prospectiveCollision, err := tracker.Probe("", 0x1234567890abcdef)

	require.ErrorIs(t, err, errs.ErrInvalidMetricName)
	require.False(t, dupName)
	require.False(t, prospectiveCollision)
	require.Equal(t, 0, tracker.Count())
	require.False(t, tracker.HasCollision())
}

func TestTracker_ProbeCommit_Collision(t *testing.T) {
	tracker := NewTracker()

	// Track first metric
	err := trackMetric(tracker, "cpu.usage", 0x1234567890abcdef)
	require.NoError(t, err)
	require.False(t, tracker.HasCollision())

	// Probe reports the prospective collision before any mutation happens.
	dupName, prospectiveCollision, err := tracker.Probe("cpu.idle", 0x1234567890abcdef)
	require.NoError(t, err)
	require.False(t, dupName)
	require.True(t, prospectiveCollision)
	require.False(t, tracker.HasCollision()) // Probe never mutates.

	// Track second metric with same hash but different name.
	// This should NOT return error - collision is handled automatically.
	err = trackMetric(tracker, "cpu.idle", 0x1234567890abcdef)
	require.NoError(t, err)
	require.True(t, tracker.HasCollision())
	require.Equal(t, 2, tracker.Count()) // Both metrics tracked
	require.Equal(t, []string{"cpu.usage", "cpu.idle"}, tracker.GetMetricNames())
}

func TestTracker_ProbeCommit_Duplicate(t *testing.T) {
	tracker := NewTracker()

	// Track first metric
	err := trackMetric(tracker, "cpu.usage", 0x1234567890abcdef)
	require.NoError(t, err)

	// Probe the same metric again (same name, same hash) - reported as a
	// duplicate without mutating the tracker.
	dupName, prospectiveCollision, err := tracker.Probe("cpu.usage", 0x1234567890abcdef)
	require.NoError(t, err)
	require.True(t, dupName)
	require.False(t, prospectiveCollision)

	// The one-shot helper surfaces that as ErrMetricAlreadyStarted, same as
	// the production Probe-then-reject call sites.
	err = trackMetric(tracker, "cpu.usage", 0x1234567890abcdef)
	require.ErrorIs(t, err, errs.ErrMetricAlreadyStarted)
	require.False(t, tracker.HasCollision()) // Not a collision, just duplicate
	require.Equal(t, 1, tracker.Count())     // Only tracked once
}

func TestTracker_GetMetricNames_PreservesOrder(t *testing.T) {
	tracker := NewTracker()

	metrics := []struct {
		name string
		hash uint64
	}{
		{"cpu.usage", 0x0001},
		{"mem.usage", 0x0002},
		{"disk.usage", 0x0003},
		{"net.usage", 0x0004},
	}

	for _, m := range metrics {
		err := trackMetric(tracker, m.name, m.hash)
		require.NoError(t, err)
	}

	names := tracker.GetMetricNames()
	require.Equal(t, 4, len(names))
	require.Equal(t, "cpu.usage", names[0])
	require.Equal(t, "mem.usage", names[1])
	require.Equal(t, "disk.usage", names[2])
	require.Equal(t, "net.usage", names[3])
}

func TestTracker_Reset(t *testing.T) {
	tracker := NewTracker()

	// Track some metrics
	_ = trackMetric(tracker, "cpu.usage", 0x1234567890abcdef)
	_ = trackMetric(tracker, "mem.usage", 0xfedcba0987654321)
	require.Equal(t, 2, tracker.Count())

	// Reset
	tracker.Reset()

	require.Equal(t, 0, tracker.Count())
	require.False(t, tracker.HasCollision())
	require.Empty(t, tracker.GetMetricNames())

	// Should be able to track new metrics after reset
	err := trackMetric(tracker, "disk.usage", 0x1111111111111111)
	require.NoError(t, err)
	require.Equal(t, 1, tracker.Count())
	require.Equal(t, []string{"disk.usage"}, tracker.GetMetricNames())
}

func TestTracker_Reset_PreservesCapacity(t *testing.T) {
	tracker := NewTracker()

	// Track many metrics to allocate capacity
	for i := range 100 {
		_ = trackMetric(tracker, "metric"+strconv.Itoa(i), uint64(i))
	}

	initialCap := cap(tracker.metricNamesList)

	// Reset should preserve capacity
	tracker.Reset()

	require.Equal(t, 0, len(tracker.metricNamesList))
	require.GreaterOrEqual(t, cap(tracker.metricNamesList), initialCap)
}

func TestTracker_HasCollision_AfterCollision(t *testing.T) {
	tracker := NewTracker()

	// Track first metric
	_ = trackMetric(tracker, "cpu.usage", 0x1234567890abcdef)
	require.False(t, tracker.HasCollision())

	// Trigger collision
	_ = trackMetric(tracker, "cpu.idle", 0x1234567890abcdef)
	require.True(t, tracker.HasCollision())

	// Collision flag persists
	_ = trackMetric(tracker, "mem.usage", 0xfedcba0987654321)
	require.True(t, tracker.HasCollision())
}

func TestTracker_MultipleCollisions(t *testing.T) {
	tracker := NewTracker()

	// Track first metric
	err := trackMetric(tracker, "metric1", 0x0001)
	require.NoError(t, err)

	// First collision - should not return error
	err = trackMetric(tracker, "metric2", 0x0001)
	require.NoError(t, err)
	require.True(t, tracker.HasCollision())

	// Second collision (different hash) - should not return error
	err = trackMetric(tracker, "metric3", 0x0002)
	require.NoError(t, err)
	err = trackMetric(tracker, "metric4", 0x0002)
	require.NoError(t, err)
	require.True(t, tracker.HasCollision())

	// Should have all 4 metrics tracked
	require.Equal(t, 4, tracker.Count())
}

// referenceTracker is the tracker as it was while it put every name into a set from the first name on.
// The tests below hold Tracker to its answers.
type referenceTracker struct {
	metricNames     map[uint64]string
	seenNames       map[string]struct{}
	metricNamesList []string
	hasCollision    bool
}

func newReferenceTracker() *referenceTracker {
	return &referenceTracker{
		metricNames:     make(map[uint64]string),
		seenNames:       make(map[string]struct{}),
		metricNamesList: make([]string, 0),
	}
}

func (t *referenceTracker) Probe(name string, hash uint64) (dupName bool, prospectiveCollision bool, err error) {
	if name == "" {
		return false, false, errs.ErrInvalidMetricName
	}

	if _, seen := t.seenNames[name]; seen {
		return true, false, nil
	}

	if existingName, exists := t.metricNames[hash]; exists && existingName != name {
		prospectiveCollision = true
	}

	return false, prospectiveCollision, nil
}

func (t *referenceTracker) Commit(name string, hash uint64) {
	if existingName, exists := t.metricNames[hash]; exists && existingName != name {
		t.hasCollision = true
	}

	t.metricNames[hash] = name
	t.seenNames[name] = struct{}{}
	t.metricNamesList = append(t.metricNamesList, name)
}

func (t *referenceTracker) Reset() {
	clear(t.metricNames)
	clear(t.seenNames)
	t.metricNamesList = t.metricNamesList[:0]
	t.hasCollision = false
}

// trackerTestHash gives a name one of space hashes, so that names share a hash as often as the test wants.
// Like a metric ID, it depends on the name alone.
func trackerTestHash(name string, space uint64) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))

	return h.Sum64()%space + 1
}

// trackerPair drives a Tracker and the reference with the same calls and compares every answer.
type trackerPair struct {
	t       *testing.T
	tracker *Tracker
	ref     *referenceTracker
	space   uint64
}

// probe asks both trackers about name and returns what they agree on.
func (p *trackerPair) probe(name string) (dupName bool, prospectiveCollision bool) {
	p.t.Helper()
	hash := trackerTestHash(name, p.space)
	wantDup, wantProspective, wantErr := p.ref.Probe(name, hash)
	dupName, prospectiveCollision, err := p.tracker.Probe(name, hash)
	require.Equal(p.t, wantErr, err, "Probe(%q) error", name)
	require.Equal(p.t, wantDup, dupName, "Probe(%q) duplicate", name)
	require.Equal(p.t, wantProspective, prospectiveCollision, "Probe(%q) prospective collision", name)

	return dupName, prospectiveCollision
}

// add probes name and commits it to both trackers unless they report a duplicate, then compares their state.
func (p *trackerPair) add(name string) (dupName bool) {
	p.t.Helper()
	dupName, _ = p.probe(name)
	if !dupName {
		hash := trackerTestHash(name, p.space)
		p.ref.Commit(name, hash)
		p.tracker.Commit(name, hash)
	}
	p.same()

	return dupName
}

func (p *trackerPair) reset() {
	p.t.Helper()
	p.ref.Reset()
	p.tracker.Reset()
	p.same()
}

func (p *trackerPair) same() {
	p.t.Helper()
	require.Equal(p.t, p.ref.hasCollision, p.tracker.HasCollision(), "collision flag")
	require.Equal(p.t, len(p.ref.metricNamesList), p.tracker.Count(), "count")
	require.Equal(p.t, p.ref.metricNamesList, p.tracker.GetMetricNames(), "ordered names")
}

// sharedHashNames returns count names that trackerTestHash maps to one hash out of space, in the order found.
func sharedHashNames(t *testing.T, space uint64, count int) []string {
	t.Helper()
	byHash := make(map[uint64][]string)
	for i := range 10_000 {
		name := "metric." + strconv.Itoa(i)
		hash := trackerTestHash(name, space)
		byHash[hash] = append(byHash[hash], name)
		if len(byHash[hash]) == count {
			return byHash[hash]
		}
	}
	require.FailNow(t, "no hash shared by enough names")

	return nil
}

// TestTracker_RemembersNamesLikeReference checks the names a tracker has to remember by more than their hash:
// a name stays a duplicate when another name has taken its hash, whenever it was committed.
func TestTracker_RemembersNamesLikeReference(t *testing.T) {
	const space = 8
	shared := sharedHashNames(t, space, 3)
	// Two more names on a second hash, which no name of shared has.
	other := make([]string, 0, 2)
	for i := 0; len(other) < 2; i++ {
		name := "other." + strconv.Itoa(i)
		if trackerTestHash(name, space) == trackerTestHash("other.0", space) &&
			trackerTestHash(name, space) != trackerTestHash(shared[0], space) {
			other = append(other, name)
		}
		require.Less(t, i, 10_000, "no second hash found")
	}

	tests := []struct {
		name  string
		steps func(t *testing.T, p *trackerPair)
	}{
		{"a new tracker, and one reset before its first name", func(t *testing.T, p *trackerPair) {
			p.same()
			p.reset()
			require.False(t, p.add(shared[0]))
		}},
		{"a name seen again before any hash is shared", func(t *testing.T, p *trackerPair) {
			require.False(t, p.add(shared[0]))
			require.True(t, p.add(shared[0]))
			require.False(t, p.tracker.HasCollision())
		}},
		{"a name whose hash a later name took", func(t *testing.T, p *trackerPair) {
			require.False(t, p.add(shared[0]))
			require.False(t, p.add(shared[1]))
			require.True(t, p.tracker.HasCollision())
			require.True(t, p.add(shared[0]))
			require.True(t, p.add(shared[1]))
		}},
		{"a name committed before the first shared hash, and replaced after it", func(t *testing.T, p *trackerPair) {
			require.False(t, p.add(shared[0]))
			require.False(t, p.add(other[0]))
			require.False(t, p.add(other[1])) // the first shared hash
			require.False(t, p.add(shared[1]))
			require.True(t, p.add(shared[0]))
			require.True(t, p.add(other[0]))
		}},
		{"a name committed after the first shared hash, and replaced later", func(t *testing.T, p *trackerPair) {
			require.False(t, p.add(other[0]))
			require.False(t, p.add(other[1])) // the first shared hash
			require.False(t, p.add(shared[0]))
			require.False(t, p.add(shared[1]))
			require.True(t, p.add(shared[0]))
		}},
		{"three names on one hash", func(t *testing.T, p *trackerPair) {
			for _, name := range shared {
				require.False(t, p.add(name))
			}
			for _, name := range shared {
				require.True(t, p.add(name))
			}
		}},
		{"reset forgets the names and the shared hash", func(t *testing.T, p *trackerPair) {
			require.False(t, p.add(shared[0]))
			require.False(t, p.add(shared[1]))
			p.reset()
			require.False(t, p.tracker.HasCollision())
			dupName, prospective := p.probe(shared[0])
			require.False(t, dupName)
			require.False(t, prospective)
			require.False(t, p.add(other[0]))
			require.False(t, p.add(shared[1]))
			require.False(t, p.tracker.HasCollision())
			require.False(t, p.add(shared[0])) // a hash is shared again
			require.True(t, p.tracker.HasCollision())
			require.True(t, p.add(shared[1]))
			require.True(t, p.add(other[0]))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.steps(t, &trackerPair{t: t, tracker: NewTracker(), ref: newReferenceTracker(), space: space})
		})
	}
}

// TestTracker_MatchesReference replays random sequences of names, repeats and resets on a Tracker and on the reference.
// The fewer hashes the names have to share, the more of them collide.
func TestTracker_MatchesReference(t *testing.T) {
	tests := []struct {
		name  string
		space uint64
		names int
	}{
		{"every name shares one hash", 1, 12},
		{"few hashes", 4, 40},
		{"about one name per hash", 64, 64},
		{"no shared hash", 1 << 62, 64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(20261211))
			p := &trackerPair{t: t, tracker: NewTracker(), ref: newReferenceTracker(), space: tt.space}
			p.same()
			duplicates := 0
			for range 20_000 {
				if rng.Intn(60) == 0 {
					p.reset()

					continue
				}
				if p.add("svid." + strconv.Itoa(rng.Intn(tt.names))) {
					duplicates++
				}
			}
			require.Positive(t, duplicates, "the sequence must repeat names")
		})
	}
}
