package nodestats

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
)

// Tree defaults (RFC HU P5, implementation plan section 3b, ruled 2026-12-14).
const (
	// TreeMaxLevels is the deepest tree ClusterTree builds.
	TreeMaxLevels = 3
	// TreeTopKMin and TreeTopKMax bound the clusters tried at level 1. The RFC
	// names 4..20; the floor is 2 because a corpus of three topics, forced into
	// four clusters, kept a third of its documents at best (planted groups,
	// 2026-12-14), while noise kept nothing at either floor.
	TreeTopKMin = 2
	TreeTopKMax = 20
	// TreeSubKMin and TreeSubKMax bound the clusters tried below level 1.
	TreeSubKMin = 2
	TreeSubKMax = 8
	// TreeMinSize is the smallest cluster kept as a node.
	TreeMinSize = 10
	// TreeRuns is how many clusterings judge a cluster's stability: the
	// reference and TreeRuns-1 re-clusterings of subsamples.
	TreeRuns = 5
	// TreeSampleCap is the most members a node clusters; the rest are routed to
	// the nearest centre. Spherical k-means over 4000 members at a typical
	// embedding dimension tries 17 values of k and reruns 4 times within the
	// op's two minutes; over 20,000 it does not.
	TreeSampleCap = 4000
)

// The PCG streams of a node's draws, offset by the node's ordinal (its place in
// breadth-first order) so no two nodes and no two purposes share a stream.
const (
	treeKStream      = 1 << 40
	treeRerunStream  = 2 << 40
	treeSampleStream = 3 << 40
)

// TreeOptions configures ClusterTree. Start from DefaultTreeOptions.
type TreeOptions struct {
	// Seed seeds every random draw; the same seed on the same input gives the
	// same tree.
	Seed uint64
	// Levels is how deep the tree goes, 1..TreeMaxLevels.
	Levels int
	// K fixes the number of clusters per level (K[0] for level 1); a missing
	// entry or 0 chooses it by silhouette.
	K []int
	// TopKMin..TopKMax bound the k tried at level 1, SubKMin..SubKMax below it.
	// Neither is tried above a node's members / MinSize.
	TopKMin, TopKMax, SubKMin, SubKMax int
	// MinSize is the smallest cluster kept; smaller ones go to the parent's
	// Loose.
	MinSize int
	// Runs is the reference clustering plus Runs-1 re-clusterings of a
	// SubsampleFraction of the node's sample, all at the chosen k.
	Runs int
	// MinJaccard is the Jaccard index a cluster needs with its best match in
	// every re-clustering to be kept.
	MinJaccard float64
	// SubsampleFraction is the share of the sample each re-clustering sees, in
	// (0, 1).
	SubsampleFraction float64
	// SampleCap is the most members a node clusters.
	SampleCap int
	// MaxIterations bounds each k-means run.
	MaxIterations int

	// afterLevel, when set, is called once each level is finished (tests).
	afterLevel func(level int)
}

// DefaultTreeOptions returns the defaults above with the given seed and one
// level.
func DefaultTreeOptions(seed uint64) TreeOptions {
	return TreeOptions{
		Seed:              seed,
		Levels:            1,
		TopKMin:           TreeTopKMin,
		TopKMax:           TreeTopKMax,
		SubKMin:           TreeSubKMin,
		SubKMax:           TreeSubKMax,
		MinSize:           TreeMinSize,
		Runs:              TreeRuns,
		MinJaccard:        RecurJaccard,
		SubsampleFraction: SplitSubsampleFraction,
		SampleCap:         TreeSampleCap,
		MaxIterations:     SplitMaxIterations,
	}
}

func (o TreeOptions) validate() error {
	switch {
	case o.Levels < 1 || o.Levels > TreeMaxLevels:
		return fmt.Errorf("%w: Levels = %d, need 1..%d", ErrInvalidArgument, o.Levels, TreeMaxLevels)
	case len(o.K) > o.Levels:
		return fmt.Errorf("%w: K has %d entries for %d levels", ErrInvalidArgument, len(o.K), o.Levels)
	case o.TopKMin < 2 || o.TopKMax < o.TopKMin:
		return fmt.Errorf("%w: TopKMin..TopKMax = %d..%d", ErrInvalidArgument, o.TopKMin, o.TopKMax)
	case o.SubKMin < 2 || o.SubKMax < o.SubKMin:
		return fmt.Errorf("%w: SubKMin..SubKMax = %d..%d", ErrInvalidArgument, o.SubKMin, o.SubKMax)
	case o.MinSize < MinMembers:
		return fmt.Errorf("%w: MinSize = %d, need >= %d", ErrInvalidArgument, o.MinSize, MinMembers)
	case o.Runs < 2:
		return fmt.Errorf("%w: Runs = %d, need >= 2", ErrInvalidArgument, o.Runs)
	case !(o.MinJaccard > 0 && o.MinJaccard <= 1):
		return fmt.Errorf("%w: MinJaccard = %v", ErrInvalidArgument, o.MinJaccard)
	case !(o.SubsampleFraction > 0 && o.SubsampleFraction < 1):
		return fmt.Errorf("%w: SubsampleFraction = %v", ErrInvalidArgument, o.SubsampleFraction)
	case o.SampleCap < 2*o.MinSize:
		return fmt.Errorf("%w: SampleCap = %d < 2 x MinSize", ErrInvalidArgument, o.SampleCap)
	case o.MaxIterations < 1:
		return fmt.Errorf("%w: MaxIterations = %d", ErrInvalidArgument, o.MaxIterations)
	}
	for i, k := range o.K {
		if k < 0 || k == 1 {
			return fmt.Errorf("%w: K[%d] = %d, need 0 or >= 2", ErrInvalidArgument, i, k)
		}
	}
	return nil
}

// TreeNode is one node of a cluster tree. The root (Level 0, Key "") holds every
// member; a node at level L >= 1 is a cluster of its parent, its Key the
// 1-based positions from the root joined by dots ("2", "2.1").
//
// Members are every member routed to the node, its children's and its Loose
// included, sorted. Children are the clusters kept, largest first (ties by
// first member); Loose are the members routed to a cluster that was not kept
// (unstable, or smaller than MinSize), sorted. A node with no Children is a
// leaf; a leaf root has every member in Loose.
//
// Stability is the mean, over the re-clusterings, of the Jaccard index of the
// cluster with its best match (taken over the members the re-clustering saw);
// Recurrence counts the re-clusterings where it reached MinJaccard. A cluster
// is kept when Recurrence is Runs-1. Both are 0 on the root.
//
// K, Silhouette and Tried describe how the node itself was clustered: the k
// chosen (0 when it was not clustered), the simplified silhouette at that k on
// the node's sample, and every k tried. A node below level 1 whose clustering
// kept fewer than two clusters is a leaf, and keeps K and Tried for the record.
// Truncated is set on a node the time budget left unclustered.
type TreeNode struct {
	Key        string
	Level      int
	Members    []string
	Centroid   Centroid
	Stability  float64
	Recurrence int
	K          int
	Silhouette float64
	Tried      []KScore
	Children   []TreeNode
	Loose      []string
	Truncated  bool

	// centers are the node's reference centres (unit vectors), child maps each
	// centre to its index in Children, or -1 for a cluster not kept. Both are
	// nil on a leaf.
	centers [][]float64
	child   []int
}

// Spread is the node's spread (see Centroid.Spread).
func (n TreeNode) Spread() float64 { return n.Centroid.Spread() }

// Tree is the outcome of ClusterTree. Found and Kept count, per level (index 0
// for level 1), the clusters the k-means runs made and the ones kept as nodes.
// Coverage is the share of all members in a kept level-1 cluster. Truncated:
// ctx ended after level 1, so the deeper levels are incomplete.
type Tree struct {
	Root      TreeNode
	Found     []int
	Kept      []int
	Coverage  float64
	Truncated bool
}

// treePoints is the members as given: each float32 vector with the inverse of
// its length, so a dot product with a unit centre is a cosine without a float64
// copy of every member (20,000 members of dimension 768 would be 120 MB).
type treePoints struct {
	ids []string
	vec []Vector
	inv []float64
}

func newTreePoints(members []Member) (treePoints, error) {
	p := treePoints{ids: make([]string, len(members)), vec: make([]Vector, len(members)), inv: make([]float64, len(members))}
	seen := make(map[string]struct{}, len(members))
	dim := 0
	for i, m := range members {
		if _, dup := seen[m.ID]; dup {
			return treePoints{}, fmt.Errorf("%w: %q", ErrDuplicateID, m.ID)
		}
		seen[m.ID] = struct{}{}
		if len(m.Vec) == 0 {
			return treePoints{}, fmt.Errorf("member %q: %w", m.ID, ErrEmpty)
		}
		if i == 0 {
			dim = len(m.Vec)
		} else if len(m.Vec) != dim {
			return treePoints{}, fmt.Errorf("member %q: %w: got %d, want %d", m.ID, ErrDimensionMismatch, len(m.Vec), dim)
		}
		var ss float64
		for _, x := range m.Vec {
			f := float64(x)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return treePoints{}, fmt.Errorf("member %q: %w", m.ID, ErrNonFinite)
			}
			ss += f * f
		}
		if ss == 0 {
			return treePoints{}, fmt.Errorf("member %q: %w", m.ID, ErrZeroVector)
		}
		p.ids[i], p.vec[i], p.inv[i] = m.ID, m.Vec, 1/math.Sqrt(ss)
	}
	return p, nil
}

// unitOf is member i as a float64 unit vector.
func (p treePoints) unitOf(i int) []float64 {
	u := make([]float64, len(p.vec[i]))
	for d, x := range p.vec[i] {
		u[d] = float64(x) * p.inv[i]
	}
	return u
}

// cos is the cosine of member i with unit centre c.
func (p treePoints) cos(i int, c []float64) float64 {
	var s float64
	for d, x := range p.vec[i] {
		s += float64(x) * c[d]
	}
	return s * p.inv[i]
}

func (p treePoints) idsOf(idx []int) []string {
	out := make([]string, len(idx))
	for j, i := range idx {
		out[j] = p.ids[i]
	}
	sort.Strings(out)
	return out
}

func (p treePoints) centroidOf(idx []int) (Centroid, error) {
	var s Sum
	for _, i := range idx {
		s.addUnit(p.unitOf(i))
	}
	return s.Centroid()
}

// ClusterTree clusters members into a tree of up to Levels levels, breadth
// first. Each node clusters a seeded sample of at most SampleCap of its members
// with spherical k-means (as Split), k fixed by K or chosen by the highest
// silhouette in the level's range (ties to the smaller k). It then re-clusters
// Runs-1 seeded subsamples of that sample at the same k, and keeps a cluster
// when its best match in every re-clustering has a Jaccard index of at least
// MinJaccard — the recurrence rule of RecurringGroups, at a fixed k. Every
// member of the node, sampled or not, is then routed to the nearest reference
// centre; the members of a cluster not kept, or of one with fewer than MinSize
// members, go to the node's Loose. A kept cluster with at least
// max(2 x MinSize, 20) members is clustered again at the next level.
//
// ctx is checked between levels and between Lloyd iterations. When it ends
// during level 1 ClusterTree returns its error; when it ends later the tree
// built so far is returned with Truncated set, the unfinished nodes left leaves.
func ClusterTree(ctx context.Context, members []Member, opts TreeOptions) (Tree, error) {
	if err := opts.validate(); err != nil {
		return Tree{}, err
	}
	p, err := newTreePoints(members)
	if err != nil {
		return Tree{}, err
	}
	all := make([]int, len(members))
	for i := range all {
		all[i] = i
	}
	t := Tree{Found: make([]int, opts.Levels), Kept: make([]int, opts.Levels)}
	t.Root.Members = p.idsOf(all)
	if len(all) > 0 {
		t.Root.Centroid, _ = p.centroidOf(all)
	}

	type job struct {
		node *TreeNode
		idx  []int
	}
	frontier := []job{{&t.Root, all}}
	ord := uint64(0)
	for level := 1; level <= opts.Levels && len(frontier) > 0; level++ {
		var next []job
		i := 0
		for ; i < len(frontier); i++ {
			j := frontier[i]
			if err := ctx.Err(); err != nil {
				if level == 1 {
					return Tree{}, err
				}
				t.Truncated = true
				break
			}
			ord++
			groups, err := clusterTreeNode(ctx, p, j.node, j.idx, level, ord, opts)
			if err != nil {
				if ctx.Err() == nil {
					return Tree{}, err
				}
				if level == 1 {
					return Tree{}, ctx.Err()
				}
				t.Truncated = true
				break
			}
			t.Found[level-1] += j.node.K
			t.Kept[level-1] += len(j.node.Children)
			for c := range j.node.Children {
				if len(groups[c]) >= max(2*opts.MinSize, 20) {
					next = append(next, job{&j.node.Children[c], groups[c]})
				}
			}
		}
		if t.Truncated {
			// Every node of this level not yet clustered, and the children
			// already queued for the next, is left a leaf by the budget.
			for _, rest := range frontier[i:] {
				rest.node.Truncated = true
			}
			for _, rest := range next {
				rest.node.Truncated = true
			}
			break
		}
		if opts.afterLevel != nil {
			opts.afterLevel(level)
		}
		frontier = next
	}

	if len(t.Root.Children) == 0 {
		t.Root.Loose = t.Root.Members
	}
	if n := len(members); n > 0 {
		covered := 0
		for _, c := range t.Root.Children {
			covered += len(c.Members)
		}
		t.Coverage = float64(covered) / float64(n)
	}
	return t, nil
}

// clusterTreeNode clusters one node (see ClusterTree), filling its K,
// Silhouette, Tried, Children, Loose, centers and child, and returns the member
// indices of each child, index-aligned with Children. A node too small to
// cluster, or whose members hold too few distinct directions, is left a leaf.
func clusterTreeNode(ctx context.Context, p treePoints, node *TreeNode, idx []int, level int, ord uint64, o TreeOptions) ([][]int, error) {
	kMin, kMax := o.SubKMin, o.SubKMax
	if level == 1 {
		kMin, kMax = o.TopKMin, o.TopKMax
	}
	if level-1 < len(o.K) && o.K[level-1] > 0 {
		kMin, kMax = o.K[level-1], o.K[level-1]
	}
	kMax = min(kMax, len(idx)/o.MinSize)
	if len(idx) < 2*o.MinSize || kMax < kMin {
		return nil, nil
	}

	sample := idx
	if len(idx) > o.SampleCap {
		rng := rand.New(rand.NewPCG(o.Seed, treeSampleStream+ord))
		pick := rng.Perm(len(idx))[:o.SampleCap]
		sort.Ints(pick)
		sample = make([]int, len(pick))
		for i, q := range pick {
			sample[i] = idx[q]
		}
	}
	us := make([][]float64, len(sample))
	for i, q := range sample {
		us[i] = p.unitOf(q)
	}

	var labels []int
	var centers [][]float64
	for k := kMin; k <= kMax && k <= len(us); k++ {
		rng := rand.New(rand.NewPCG(o.Seed, treeKStream+ord<<8+uint64(k)))
		l, c, err := treeKmeans(ctx, us, k, rng, o.MaxIterations)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		s := silhouette(us, l, c)
		node.Tried = append(node.Tried, KScore{K: k, Silhouette: s})
		if labels == nil || s > node.Silhouette {
			node.K, node.Silhouette, labels, centers = k, s, l, c
		}
	}
	if labels == nil {
		return nil, nil
	}

	best, err := treeStability(ctx, us, labels, node.K, ord, o)
	if err != nil {
		return nil, err
	}

	groups := make([][]int, len(centers))
	for _, i := range idx {
		bl, bs := 0, math.Inf(-1)
		for j, c := range centers {
			if s := p.cos(i, c); s > bs {
				bl, bs = j, s
			}
		}
		groups[bl] = append(groups[bl], i)
	}

	type kept struct {
		center int
		ids    []string
	}
	var keep []kept
	var loose []int
	for c, g := range groups {
		recur := 0
		for _, jac := range best[c] {
			if jac >= o.MinJaccard {
				recur++
			}
		}
		if recur == o.Runs-1 && len(g) >= o.MinSize {
			keep = append(keep, kept{c, p.idsOf(g)})
		} else {
			loose = append(loose, g...)
		}
	}
	if level > 1 && len(keep) < 2 {
		return nil, nil
	}
	sort.Slice(keep, func(a, b int) bool {
		x, y := keep[a], keep[b]
		if len(x.ids) != len(y.ids) {
			return len(x.ids) > len(y.ids)
		}
		return x.ids[0] < y.ids[0]
	})

	node.centers, node.child = centers, make([]int, len(centers))
	for j := range node.child {
		node.child[j] = -1
	}
	out := make([][]int, len(keep))
	node.Children = make([]TreeNode, len(keep))
	for ci, kc := range keep {
		node.child[kc.center] = ci
		out[ci] = groups[kc.center]
		ch := &node.Children[ci]
		ch.Key = strconv.Itoa(ci + 1)
		if node.Key != "" {
			ch.Key = node.Key + "." + ch.Key
		}
		ch.Level, ch.Members = level, kc.ids
		ch.Centroid, _ = p.centroidOf(out[ci])
		var sum float64
		for _, jac := range best[kc.center] {
			sum += jac
		}
		ch.Stability = sum / float64(len(best[kc.center]))
		ch.Recurrence = o.Runs - 1
	}
	if len(loose) > 0 {
		node.Loose = p.idsOf(loose)
	}
	return out, nil
}

// treeStability re-clusters Runs-1 seeded subsamples of the node's sample at k
// and returns, for each reference cluster, its best-match Jaccard index in each
// re-clustering (over the members that re-clustering saw). A re-clustering that
// fails (too few distinct directions) gives every cluster 0 there.
func treeStability(ctx context.Context, us [][]float64, ref []int, k int, ord uint64, o TreeOptions) ([][]float64, error) {
	best := make([][]float64, k)
	m := int(math.Round(o.SubsampleFraction * float64(len(us))))
	for r := 1; r < o.Runs; r++ {
		rng := rand.New(rand.NewPCG(o.Seed, treeRerunStream+ord<<8+uint64(r)))
		pick := rng.Perm(len(us))[:m]
		sort.Ints(pick)
		sub := make([][]float64, m)
		for i, q := range pick {
			sub[i] = us[q]
		}
		labels, _, err := treeKmeans(ctx, sub, k, rng, o.MaxIterations)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			for c := range best {
				best[c] = append(best[c], 0)
			}
			continue
		}
		cont := make([][]int, k)
		for c := range cont {
			cont[c] = make([]int, k)
		}
		refSize, subSize := make([]int, k), make([]int, k)
		for i, q := range pick {
			cont[ref[q]][labels[i]]++
			refSize[ref[q]]++
			subSize[labels[i]]++
		}
		for c, b := range splitTolerantJaccard(cont, refSize, subSize) {
			best[c] = append(best[c], b)
		}
	}
	return best, nil
}

// Route walks v down t from the root to the deepest kept cluster nearest it at
// each level, and returns the path as child indices (path[0] indexes
// Root.Children). loose is true when v stops at a cluster that was not kept, in
// which case path ends at the node whose Loose it would join (an empty path is
// the root's Loose). A leaf at the end of the path is not loose.
func (t Tree) Route(v Vector) (path []int, loose bool, err error) {
	node := &t.Root
	if node.centers == nil {
		return nil, true, nil
	}
	u, err := unit(v, len(node.centers[0]))
	if err != nil {
		return nil, false, err
	}
	for node.centers != nil {
		bl, bs := 0, math.Inf(-1)
		for j, c := range node.centers {
			if s := dot(u, c); s > bs {
				bl, bs = j, s
			}
		}
		c := node.child[bl]
		if c < 0 {
			return path, true, nil
		}
		path = append(path, c)
		node = &node.Children[c]
	}
	return path, false, nil
}

// splitTolerantJaccard scores each reference cluster c against one
// re-clustering, given their contingency table (cont[c][h] members in both c and
// re-clustered group h) and both sides' sizes. The re-clustered groups lying
// mostly inside c (more than half their members) are joined, and c scores the
// Jaccard index with that union, or with its best single group when that is
// higher.
//
// A plain best-match Jaccard counts a cluster as gone whenever a re-clustering
// at the same k cuts it in two to make room elsewhere. Measured on planted groups
// (2026-12-14), the silhouette choosing one k too many (7 for 6 groups) then cost
// 5 of 6 clusters that were whole in every run. Joining the pieces keeps them;
// the cluster that was itself cut still fails, since neither half holds most of
// a whole group.
func splitTolerantJaccard(cont [][]int, refSize, subSize []int) []float64 {
	k := len(refSize)
	inter, joined := make([]int, k), make([]int, k)
	for h := range subSize {
		c, top := 0, -1
		for r := 0; r < k; r++ {
			if cont[r][h] > top {
				c, top = r, cont[r][h]
			}
		}
		if 2*top > subSize[h] {
			inter[c] += top
			joined[c] += subSize[h]
		}
	}
	out := make([]float64, k)
	for c := 0; c < k; c++ {
		if union := refSize[c] + joined[c] - inter[c]; inter[c] > 0 && union > 0 {
			out[c] = float64(inter[c]) / float64(union)
		}
		for h := range subSize {
			if union := refSize[c] + subSize[h] - cont[c][h]; union > 0 {
				out[c] = math.Max(out[c], float64(cont[c][h])/float64(union))
			}
		}
	}
	return out
}

// treeKmeans is spherical k-means seeded by greedy k-means++: each centre after
// the first is the best of 2+ln(k) candidates drawn by D² weight, the one that
// lowers the seeding potential most. It fails with ErrDegenerate when the
// points hold fewer than k distinct directions.
//
// Plain k-means++ (kmeans) draws one candidate per centre. Over a dozen
// well-separated groups it put two seeds in one group often enough that a run
// at the right k ended in a local optimum with two groups merged: the
// silhouette then chose a wrong k, and a re-clustering that merged two groups
// cost both their clusters (planted groups, 2026-12-17).
func treeKmeans(ctx context.Context, us [][]float64, k int, rng *rand.Rand, maxIter int) ([]int, [][]float64, error) {
	n := len(us)
	if n < k {
		return nil, nil, ErrTooFewMembers
	}
	trials := 2 + int(math.Log(float64(k)))
	centers := make([][]float64, 0, k)
	first := us[rng.IntN(n)]
	centers = append(centers, append([]float64(nil), first...))
	// best[i] is member i's highest cosine with a chosen centre; w[i] its D².
	best, w := make([]float64, n), make([]float64, n)
	var total float64
	for i, u := range us {
		best[i] = dot(u, first)
		d := math.Max(0, 1-best[i])
		w[i] = d * d
		total += w[i]
	}
	cand := make([]float64, n)
	for len(centers) < k {
		if total <= 1e-18 {
			return nil, nil, ErrDegenerate
		}
		pick, pickPot := -1, math.Inf(1)
		var pickSims []float64
		for t := 0; t < trials; t++ {
			r := rng.Float64() * total
			c := -1
			for i, x := range w {
				if x == 0 {
					continue
				}
				c = i
				r -= x
				if r < 0 {
					break
				}
			}
			var pot float64
			for i, u := range us {
				cand[i] = dot(u, us[c])
				d := math.Max(0, 1-math.Max(best[i], cand[i]))
				pot += d * d
			}
			if pot < pickPot {
				pick, pickPot = c, pot
				pickSims = append(pickSims[:0], cand...)
			}
		}
		centers = append(centers, append([]float64(nil), us[pick]...))
		total = 0
		for i := range us {
			best[i] = math.Max(best[i], pickSims[i])
			d := math.Max(0, 1-best[i])
			w[i] = d * d
			total += w[i]
		}
	}
	return lloyd(ctx, us, centers, maxIter)
}
