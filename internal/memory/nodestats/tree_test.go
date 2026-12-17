package nodestats

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// planted is n members around each of the given centres in dim dimensions,
// Gaussian noise of standard deviation sd per component, ids "<g>-<i>" with g
// the centre's index. The members are interleaved, so no group is contiguous.
func planted(centres [][]float32, n, dim int, sd float64, seed uint64) []Member {
	rng := rand.New(rand.NewPCG(seed, 11))
	var ms []Member
	for i := 0; i < n; i++ {
		for g, c := range centres {
			v := make(Vector, dim)
			for d := range v {
				if d < len(c) {
					v[d] = c[d]
				}
				v[d] += float32(rng.NormFloat64() * sd)
			}
			ms = append(ms, Member{fmt.Sprintf("%d-%04d", g, i), v})
		}
	}
	return ms
}

// axis is the unit vector along d, padded to dim.
func axis(d, dim int) []float32 {
	v := make([]float32, dim)
	v[d] = 1
	return v
}

// groupOf is the planted group of an id from planted.
func groupOf(id string) string { g, _, _ := strings.Cut(id, "-"); return g }

// sameGroup reports whether every id has the same planted group, and which.
func sameGroup(ids []string) (string, bool) {
	g := groupOf(ids[0])
	for _, id := range ids {
		if groupOf(id) != g {
			return "", false
		}
	}
	return g, true
}

// checkPartition fails unless every member sits once in a leaf's Members or a
// Loose list.
func checkPartition(t *testing.T, tr Tree, n int) {
	t.Helper()
	seen := map[string]int{}
	var walk func(nd TreeNode)
	walk = func(nd TreeNode) {
		for _, id := range nd.Loose {
			seen[id]++
		}
		if len(nd.Children) == 0 && nd.Level > 0 {
			for _, id := range nd.Members {
				seen[id]++
			}
		}
		total := len(nd.Loose)
		for _, c := range nd.Children {
			total += len(c.Members)
			walk(c)
		}
		if len(nd.Children) > 0 && total != len(nd.Members) {
			t.Errorf("node %q: children + loose hold %d, members %d", nd.Key, total, len(nd.Members))
		}
	}
	walk(tr.Root)
	if len(seen) != n {
		t.Errorf("%d members placed, want %d", len(seen), n)
	}
	for id, c := range seen {
		if c != 1 {
			t.Errorf("member %s placed %d times", id, c)
		}
	}
}

func TestClusterTree_PlantedGroupsAreKeptWhole(t *testing.T) {
	dim := 8
	ms := planted([][]float32{axis(0, dim), axis(1, dim), axis(2, dim)}, 60, dim, 0.08, 1)
	opts := DefaultTreeOptions(1)
	tr, err := ClusterTree(context.Background(), ms, opts)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Root.K != 3 || len(tr.Root.Children) != 3 {
		t.Fatalf("k %d, kept %d (tried %+v); want 3 and 3", tr.Root.K, len(tr.Root.Children), tr.Root.Tried)
	}
	groups := map[string]bool{}
	for _, c := range tr.Root.Children {
		g, ok := sameGroup(c.Members)
		if !ok || len(c.Members) != 60 {
			t.Errorf("cluster %s mixes groups or has %d members", c.Key, len(c.Members))
		}
		groups[g] = true
		if c.Stability < 0.99 || c.Recurrence != opts.Runs-1 {
			t.Errorf("cluster %s stability %.3f recurrence %d; want ~1 and %d", c.Key, c.Stability, c.Recurrence, opts.Runs-1)
		}
		if c.Level != 1 || c.Spread() <= 0 {
			t.Errorf("cluster %s level %d spread %v", c.Key, c.Level, c.Spread())
		}
	}
	if len(groups) != 3 || tr.Coverage != 1 || tr.Found[0] != 3 || tr.Kept[0] != 3 || len(tr.Root.Loose) != 0 {
		t.Errorf("groups %v coverage %v found %v kept %v loose %d", groups, tr.Coverage, tr.Found, tr.Kept, len(tr.Root.Loose))
	}
	checkPartition(t, tr, len(ms))
}

// TestClusterTree_ClustersWholeInEveryRunAreKeptWhenKIsTooLarge — three
// groups at k=4: one group is cut, and each re-clustering cuts one group too.
// The two clusters that are whole groups are kept, because a re-clustering's
// pieces lying inside them add back up to them. The cut group is never kept as
// two clusters and never mixed with another: it is loose, or kept as one
// cluster holding most of it when the cut only peeled a few members off its
// edge. A plain best-match Jaccard kept at most one group here (coverage 0 to
// 0.33 over seeds).
//
// The peeled case is not new with greedy seeding: over 20 seeds at k=4..6,
// plain k-means++ kept such a core (46 to 59 of 60) about as often (24 times
// against greedy's 21), and neither ever kept a group as two clusters
// (2026-12-17).
func TestClusterTree_ClustersWholeInEveryRunAreKeptWhenKIsTooLarge(t *testing.T) {
	dim := 16
	ms := planted([][]float32{axis(0, dim), axis(1, dim), axis(2, dim)}, 60, dim, 0.08, 1)
	for seed := uint64(0); seed < 6; seed++ {
		opts := DefaultTreeOptions(seed)
		opts.K = []int{4}
		tr, err := ClusterTree(context.Background(), ms, opts)
		if err != nil {
			t.Fatal(err)
		}
		whole, perGroup := 0, map[string]int{}
		for _, c := range tr.Root.Children {
			g, ok := sameGroup(c.Members)
			if !ok {
				t.Errorf("seed %d: kept cluster %s mixes groups", seed, c.Key)
				continue
			}
			perGroup[g]++
			switch {
			case len(c.Members) == 60:
				whole++
			case 4*len(c.Members) < 3*60:
				t.Errorf("seed %d: kept cluster %s is a piece of group %s (%d of 60)", seed, c.Key, g, len(c.Members))
			}
		}
		for g, n := range perGroup {
			if n > 1 {
				t.Errorf("seed %d: group %s kept as %d clusters", seed, g, n)
			}
		}
		if whole < 2 {
			t.Errorf("seed %d: %d whole groups kept (loose %d); want the 2 uncut groups", seed, whole, len(tr.Root.Loose))
		}
		checkPartition(t, tr, len(ms))
	}
}

// twelveGroups is twelve well-separated planted groups of 60 in dim dimensions.
func twelveGroups(dim int, sd float64) []Member {
	var centres [][]float32
	for g := 0; g < 12; g++ {
		centres = append(centres, axis(g, dim))
	}
	return planted(centres, 60, dim, sd, 1)
}

// TestClusterTree_TwelveGroupsAreEachKeptWhole — twelve well-separated planted
// groups, ten seeds: the silhouette chooses k=12 and every group is a kept
// cluster of its own. With plain k-means++ (one candidate per centre, as kmeans)
// a run at k=12 could end with two groups merged and one cut: the silhouette
// then chose k=13 (seeds 6, 7), and a re-clustering that merged two groups cost
// both their clusters (seeds 8, 9 kept 10).
func TestClusterTree_TwelveGroupsAreEachKeptWhole(t *testing.T) {
	ms := twelveGroups(16, 0.08)
	for seed := uint64(0); seed < 10; seed++ {
		tr, err := ClusterTree(context.Background(), ms, DefaultTreeOptions(seed))
		if err != nil {
			t.Fatal(err)
		}
		whole := map[string]bool{}
		for _, c := range tr.Root.Children {
			if g, ok := sameGroup(c.Members); ok && len(c.Members) == 60 {
				whole[g] = true
			}
		}
		if tr.Root.K != 12 || len(whole) != 12 || len(tr.Root.Children) != 12 {
			t.Errorf("seed %d: k %d, kept %d, whole groups %d (loose %d); want k=12 and all 12 groups kept whole",
				seed, tr.Root.K, len(tr.Root.Children), len(whole), len(tr.Root.Loose))
		}
		checkPartition(t, tr, len(ms))
	}
}

// TestClusterTree_TwelveGroupsAreNotTakenForEleven — the k-too-few case: on
// noisier groups in 32 dimensions plain k-means++ ended the k=12 run in a local
// optimum often enough that the silhouette chose k=11 (seeds 0, 1, 2, 3, 9; k=13 on seed 4),
// merging two groups and keeping 3 or 4 of the twelve. Greedy seeding finds
// k=12 on every seed.
func TestClusterTree_TwelveGroupsAreNotTakenForEleven(t *testing.T) {
	ms := twelveGroups(32, 0.1)
	for seed := uint64(0); seed < 10; seed++ {
		tr, err := ClusterTree(context.Background(), ms, DefaultTreeOptions(seed))
		if err != nil {
			t.Fatal(err)
		}
		if tr.Root.K != 12 {
			t.Errorf("seed %d: k %d (tried %+v); want 12", seed, tr.Root.K, tr.Root.Tried)
		}
	}
}

func TestClusterTree_FixedKOverridesTheSilhouette(t *testing.T) {
	dim := 8
	ms := planted([][]float32{axis(0, dim), axis(1, dim), axis(2, dim)}, 60, dim, 0.08, 1)
	opts := DefaultTreeOptions(1)
	opts.K = []int{2}
	tr, err := ClusterTree(context.Background(), ms, opts)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Root.K != 2 || len(tr.Root.Tried) != 1 {
		t.Errorf("k %d tried %+v; want only k=2", tr.Root.K, tr.Root.Tried)
	}
}

func TestClusterTree_NestedGroupsMakeTwoLevels(t *testing.T) {
	dim := 8
	sub := func(top, side int) []float32 {
		v := axis(top, dim)
		v[side] = 0.6
		return v
	}
	ms := planted([][]float32{sub(0, 2), sub(0, 3), sub(1, 4), sub(1, 5)}, 40, dim, 0.04, 2)
	opts := DefaultTreeOptions(2)
	// Level 1 is pinned: the four groups are separated enough that the
	// silhouette prefers k=4 there; this test is about the second level.
	opts.Levels, opts.K = 2, []int{2}
	tr, err := ClusterTree(context.Background(), ms, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Root.Children) != 2 {
		t.Fatalf("level 1 kept %d (tried %+v); want 2", len(tr.Root.Children), tr.Root.Tried)
	}
	for _, top := range tr.Root.Children {
		if len(top.Children) != 2 {
			t.Errorf("cluster %s has %d children (tried %+v); want 2", top.Key, len(top.Children), top.Tried)
			continue
		}
		for _, c := range top.Children {
			if _, ok := sameGroup(c.Members); !ok || len(c.Members) != 40 || c.Level != 2 {
				t.Errorf("cluster %s: %d members, level %d, one group %v", c.Key, len(c.Members), c.Level, ok)
			}
			if c.Key[:len(top.Key)+1] != top.Key+"." {
				t.Errorf("child key %q under %q", c.Key, top.Key)
			}
		}
	}
	if tr.Kept[1] != 4 {
		t.Errorf("kept per level %v; want [2 4]", tr.Kept)
	}
	checkPartition(t, tr, len(ms))
}

// TestClusterTree_NoiseKeepsNothing — k-means partitions structureless members
// anyway; none of its clusters recurs across subsamples, so every member is
// loose and coverage is 0.
func TestClusterTree_NoiseKeepsNothing(t *testing.T) {
	for _, n := range []int{200, 600} {
		for seed := uint64(0); seed < 5; seed++ {
			tr, err := ClusterTree(context.Background(), noise(n, 16), DefaultTreeOptions(seed))
			if err != nil {
				t.Fatal(err)
			}
			if tr.Root.K == 0 {
				t.Fatalf("precondition: noise n=%d was clustered", n)
			}
			if len(tr.Root.Children) != 0 || tr.Coverage != 0 || len(tr.Root.Loose) != n {
				t.Errorf("noise n=%d seed %d: kept %d coverage %v loose %d", n, seed, len(tr.Root.Children), tr.Coverage, len(tr.Root.Loose))
			}
		}
	}
}

func TestClusterTree_SameSeedSameTree(t *testing.T) {
	dim := 8
	ms := planted([][]float32{axis(0, dim), axis(1, dim), axis(2, dim), axis(3, dim)}, 50, dim, 0.2, 3)
	opts := DefaultTreeOptions(5)
	opts.Levels = 2
	a, err := ClusterTree(context.Background(), ms, opts)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := ClusterTree(context.Background(), ms, opts)
	if !reflect.DeepEqual(a, b) {
		t.Error("two calls with one seed differ")
	}
}

// TestClusterTree_SampledNodeRoutesEveryMember — above SampleCap only a sample
// is clustered, but every member is routed: each sits once in a cluster or the
// loose bucket, and Route agrees with where it sits.
func TestClusterTree_SampledNodeRoutesEveryMember(t *testing.T) {
	dim := 8
	ms := planted([][]float32{axis(0, dim), axis(1, dim), axis(2, dim), axis(3, dim)}, 2500, dim, 0.1, 4)
	opts := DefaultTreeOptions(4)
	opts.SampleCap = 500
	tr, err := ClusterTree(context.Background(), ms, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Root.Children) != 4 {
		t.Fatalf("kept %d (tried %+v); want 4", len(tr.Root.Children), tr.Root.Tried)
	}
	checkPartition(t, tr, len(ms))
	where := map[string]int{}
	for ci, c := range tr.Root.Children {
		if len(c.Members) != 2500 {
			t.Errorf("cluster %s has %d members, want 2500", c.Key, len(c.Members))
		}
		for _, id := range c.Members {
			where[id] = ci
		}
	}
	for _, m := range ms[:200] {
		path, loose, err := tr.Route(m.Vec)
		if err != nil || loose || len(path) != 1 || path[0] != where[m.ID] {
			t.Fatalf("Route(%s) = %v loose %v err %v; it sits in %d", m.ID, path, loose, err, where[m.ID])
		}
	}
}

func TestClusterTree_BudgetEndingAfterLevelOneTruncates(t *testing.T) {
	dim := 8
	sub := func(top, side int) []float32 {
		v := axis(top, dim)
		v[side] = 0.6
		return v
	}
	ms := planted([][]float32{sub(0, 2), sub(0, 3), sub(1, 4), sub(1, 5)}, 40, dim, 0.04, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := DefaultTreeOptions(2)
	opts.Levels, opts.K = 3, []int{2}
	opts.afterLevel = func(level int) {
		if level == 1 {
			cancel()
		}
	}
	tr, err := ClusterTree(ctx, ms, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !tr.Truncated || len(tr.Root.Children) != 2 {
		t.Fatalf("truncated %v, level 1 kept %d; want true and 2", tr.Truncated, len(tr.Root.Children))
	}
	for _, c := range tr.Root.Children {
		if !c.Truncated || len(c.Children) != 0 {
			t.Errorf("cluster %s truncated %v children %d; want an unclustered leaf", c.Key, c.Truncated, len(c.Children))
		}
	}
	checkPartition(t, tr, len(ms))

	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := ClusterTree(done, ms, opts); !errors.Is(err, context.Canceled) {
		t.Errorf("a budget ended before level 1: err %v, want context.Canceled", err)
	}
}

func TestClusterTree_TooFewMembersIsALooseLeaf(t *testing.T) {
	ms := planted([][]float32{axis(0, 4), axis(1, 4)}, 5, 4, 0.05, 1)
	tr, err := ClusterTree(context.Background(), ms, DefaultTreeOptions(1))
	if err != nil {
		t.Fatal(err)
	}
	if tr.Root.K != 0 || len(tr.Root.Loose) != len(ms) || tr.Coverage != 0 {
		t.Errorf("k %d loose %d coverage %v; want an unclustered root", tr.Root.K, len(tr.Root.Loose), tr.Coverage)
	}
	if _, loose, err := tr.Route(ms[0].Vec); err != nil || !loose {
		t.Errorf("Route on a leaf root: loose %v err %v", loose, err)
	}
}

func TestClusterTree_RefusesBadInput(t *testing.T) {
	good := DefaultTreeOptions(1)
	bad := []func(o *TreeOptions){
		func(o *TreeOptions) { o.Levels = 0 },
		func(o *TreeOptions) { o.Levels = TreeMaxLevels + 1 },
		func(o *TreeOptions) { o.K = []int{3, 3} },
		func(o *TreeOptions) { o.K = []int{1} },
		func(o *TreeOptions) { o.TopKMax = 1 },
		func(o *TreeOptions) { o.SubKMin = 1 },
		func(o *TreeOptions) { o.MinSize = 2 },
		func(o *TreeOptions) { o.Runs = 1 },
		func(o *TreeOptions) { o.MinJaccard = 0 },
		func(o *TreeOptions) { o.SubsampleFraction = 1 },
		func(o *TreeOptions) { o.SampleCap = 10 },
		func(o *TreeOptions) { o.MaxIterations = 0 },
	}
	for i, f := range bad {
		o := good
		f(&o)
		if _, err := ClusterTree(context.Background(), noise(30, 4), o); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("case %d: err %v, want ErrInvalidArgument", i, err)
		}
	}
	dup := []Member{{"a", Vector{1, 0}}, {"a", Vector{0, 1}}}
	if _, err := ClusterTree(context.Background(), dup, good); !errors.Is(err, ErrDuplicateID) {
		t.Errorf("duplicate id: %v", err)
	}
	mixed := []Member{{"a", Vector{1, 0}}, {"b", Vector{0, 1, 0}}}
	if _, err := ClusterTree(context.Background(), mixed, good); !errors.Is(err, ErrDimensionMismatch) {
		t.Errorf("mixed dimension: %v", err)
	}
	zero := []Member{{"a", Vector{0, 0}}}
	if _, err := ClusterTree(context.Background(), zero, good); !errors.Is(err, ErrZeroVector) {
		t.Errorf("zero vector: %v", err)
	}
}

// BenchmarkClusterTree20k768 is the op's worst case at a common embedding
// dimension: 20,000 members, three levels, the sample cap. Not run in CI; its
// time goes in the PR body to show the two-minute budget holds.
func BenchmarkClusterTree20k768(b *testing.B) {
	dim := 768
	var centres [][]float32
	for g := 0; g < 8; g++ {
		centres = append(centres, axis(g, dim))
	}
	ms := planted(centres, 2500, dim, 0.03, 9)
	opts := DefaultTreeOptions(1)
	opts.Levels = 3
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr, err := ClusterTree(context.Background(), ms, opts)
		if err != nil {
			b.Fatal(err)
		}
		if i == 0 {
			b.ReportMetric(tr.Coverage, "coverage")
		}
	}
}

func idsSorted(ms []Member) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	sort.Strings(out)
	return out
}

func TestClusterTree_RootHoldsEveryMember(t *testing.T) {
	ms := noise(50, 4)
	tr, err := ClusterTree(context.Background(), ms, DefaultTreeOptions(1))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tr.Root.Members, idsSorted(ms)) {
		t.Error("root members are not every member, sorted")
	}
}

// BenchmarkClusterTree20k768Noise is the slow case: no structure, so every k
// runs long and nothing is kept for a second level.
func BenchmarkClusterTree20k768Noise(b *testing.B) {
	ms := noise(20000, 768)
	opts := DefaultTreeOptions(1)
	opts.Levels = 3
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ClusterTree(context.Background(), ms, opts); err != nil {
			b.Fatal(err)
		}
	}
}
