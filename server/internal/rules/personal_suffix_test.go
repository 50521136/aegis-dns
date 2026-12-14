package rules

import (
	"hash/maphash"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/50521136/aegis-dns/server/internal/model"
)

func TestPersonalLiteralsCompact(t *testing.T) {
	rs, err := Build(Layers{SubBlock: []string{"ZZ.Example.", "ads.example", "ads.example", "bad domain", "local", "track*.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if rs.Stats != (Stats{SubBlock: 4}) || rs.subBlock.size != 3 {
		t.Fatalf("unexpected literal/glob counts: %+v", rs.Stats)
	}
	if cap(rs.subBlock.sorted) != 0 {
		t.Errorf("compiled literals still retain %d string headers", cap(rs.subBlock.sorted))
	}
	for _, q := range []string{"ads.example", "A.B.Ads.Example.", "zz.example", "local", "track1.test"} {
		if d := rs.Match(q, 28); d.Action != ActionBlock || d.Source != "sub_block" {
			t.Errorf("%q: %+v", q, d)
		}
	}
	for _, q := range []string{"", ".", "example", "notads.example", "ads.example.com", "a.local", "bad domain", "xtrack1.test"} {
		if d := rs.Match(q, 1); d.Action != ActionNone {
			t.Errorf("%q: %+v", q, d)
		}
	}
}

func TestPersonalEmptyAndWildcardOnly(t *testing.T) {
	empty, err := Build(Layers{SubAllow: []string{"", "bad domain", "127.0.0.1"}})
	if err != nil || !empty.Empty() || empty.Match("q.test", 1).Action != ActionNone {
		t.Fatalf("empty rules: %+v, %v", empty, err)
	}
	wild, err := Build(Layers{SubBlock: []string{"q*.test"}})
	if err != nil || wild.Stats != (Stats{SubBlock: 1}) || wild.Match("q.test", 1).Source != "sub_block" {
		t.Fatalf("wildcard rules: %+v, %v", wild, err)
	}
	if empty.subAllow != empty.subBlock || empty.subAllow != wild.subBlock || wild.subBlock.size != 0 {
		t.Error("empty literal sets still allocate per rule set")
	}
}

func TestPersonalLiteralsShareOnlyIdenticalDomains(t *testing.T) {
	global := BuildGlobal(&model.GlobalSnap{SubBlock: []string{"global.test", "shared.test"}})
	a, err := BuildWithGlobal(global, Layers{
		SubAllow:  []string{"a*.private.test", "SHARED.test.", "second.test", "shared.test", "bad domain"},
		UserRules: []model.Rule{{Kind: model.KindBlock, Pattern: "mine.test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildWithGlobal(nil, Layers{SubBlock: []string{"second.test", "shared.test", "b*.private.test"}})
	if err != nil {
		t.Fatal(err)
	}
	if a.subAllow != b.subBlock {
		t.Error("normalized literals were compiled twice")
	}
	if a.Stats != (Stats{UserBlock: 1, SubAllow: 3, GSubBlock: 2}) || b.Stats != (Stats{SubBlock: 3}) {
		t.Fatalf("stats crossed policy boundaries: %+v, %+v", a.Stats, b.Stats)
	}
	for _, tc := range []struct {
		q, sourceA, sourceB string
	}{
		{"www.shared.test", "sub_allow", "sub_block"},
		{"second.test", "sub_allow", "sub_block"},
		{"a1.private.test", "sub_allow", ""},
		{"b2.private.test", "", "sub_block"},
		{"global.test", "global_sub_block", ""},
		{"mine.test", "user_block", ""},
	} {
		if x, y := a.Match(tc.q, 1).Source, b.Match(tc.q, 1).Source; x != tc.sourceA || y != tc.sourceB {
			t.Errorf("%s sources = %q, %q", tc.q, x, y)
		}
	}
}

func TestPersonalLiteralsCollectAfterReload(t *testing.T) {
	build := func() weak.Pointer[suffixSet] {
		rs, err := Build(Layers{SubBlock: []string{"retired.tenant.example"}})
		if err != nil {
			t.Fatal(err)
		}
		return weak.Make(rs.subBlock)
	}
	old := build()
	runtime.GC()
	runtime.GC()
	if old.Value() != nil {
		t.Fatal("cache pinned a retired subscription")
	}
}

func TestPersonalSlotCollision(t *testing.T) {
	// Pigeonhole principle guarantees a collision without depending on the seed.
	var seen [len(personalCache)]string
	for i := range len(seen) + 1 {
		d := "tenant" + strconv.Itoa(i) + ".test"
		slot := maphash.String(personalSeed, d) % uint64(len(seen))
		if seen[slot] == "" {
			seen[slot] = d
			continue
		}
		other := seen[slot]
		a := personalSuffixes([]string{d})
		b := personalSuffixes([]string{other})
		if a == b || !a.contains(d) || a.contains(other) || !b.contains(other) || b.contains(d) {
			t.Fatal("a hash collision leaked domains between tenants")
		}
		return
	}
	t.Fatal("no collision")
}

func TestPersonalConcurrentBuild(t *testing.T) {
	maxDomain := strings.Repeat("a", 63) + strings.Repeat("."+strings.Repeat("b", 62), 3) + "c"
	domains := []string{"ONE.test.", "two.test", "one.test", maxDomain, maxDomain + "x"}
	original := slices.Clone(domains)
	var sets [8]*suffixSet
	var wg sync.WaitGroup
	for i := range sets {
		wg.Go(func() {
			s := personalSuffixes(domains)
			sets[i] = s
			if s.size != 3 || !s.contains("one.test") || !s.contains(maxDomain) || s.contains(maxDomain+"x") {
				t.Error("normalization or length boundary mismatch")
			}
		})
	}
	wg.Wait()
	for _, s := range sets {
		if s != sets[0] || !slices.Equal(domains, original) {
			t.Fatal("concurrent build duplicated storage or mutated input")
		}
	}
}

func TestPersonalOverflowFallback(t *testing.T) {
	domains := []string{"ONE.test.", "one.test", "two.test", "bad domain", "a*.test"}
	const limit = len("one.test") + len("two.test") + 2 // length bytes included
	packed := compilePersonalSuffixes(domains, uint64(limit))
	fallback := compilePersonalSuffixes(domains, uint64(limit-1))
	if packed.size != 2 || len(packed.data) != limit || len(fallback.sorted) != 2 || fallback.offsets != nil {
		t.Fatalf("unexpected storage at offset boundary: %+v, %+v", packed, fallback)
	}
	for _, q := range []string{"one.test", "x.two.test", "xone.test", "test", "abc.test", "bad domain"} {
		a, _, _ := packed.lookup(q, 1)
		b, _, _ := fallback.lookup(q, 1)
		if a != b {
			t.Errorf("%q: packed = %v, fallback = %v", q, a, b)
		}
	}
}

func TestPersonalRebuildScratch(t *testing.T) {
	const n = 32768
	domains := make([]string, n)
	for i := range domains {
		domains[i] = "d" + strconv.Itoa(i*7919%n) + ".example"
	}
	first := personalSuffixes(domains)
	domains[n/2] = strings.ToUpper(domains[n/2]) + "."
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	second := personalSuffixes(domains)
	runtime.ReadMemStats(&after)
	if first != second {
		t.Fatal("identical subscriptions not reused")
	}
	// A single noncanonical entry must not copy the whole header array.
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 5*n+(64<<10) {
		t.Fatalf("duplicate compilation allocated %d bytes for %d domains", allocated, n)
	}
}

func TestPersonalHighOverlap(t *testing.T) {
	const unique = 1024
	domains := make([]string, 16*unique)
	bytes := 0
	for i := range domains {
		domains[i] = "d" + strconv.Itoa(i%unique) + ".example"
		if i < unique {
			bytes += len(domains[i])
		}
	}
	s := personalSuffixes(domains)
	if s.size != unique {
		t.Fatalf("size = %d", s.size)
	}
	for _, d := range domains[:unique] {
		if !s.contains(d) || s.contains("x"+d) {
			t.Fatalf("incorrect exact match for %q", d)
		}
	}
	if cost := len(s.data) + 4*cap(s.offsets) - bytes; cost > 3*unique {
		t.Fatalf("index and delimiters cost %d bytes for %d distinct domains", cost, unique)
	}
}

const personalBenchSize = 1 << 16

// Each tenant gets separately allocated input strings in a permuted order,
// as when decoding a snapshot. The returned RuleSet is the only live output.
func buildPersonalBenchSet(b *testing.B, tenant int) *RuleSet {
	block := make([]string, personalBenchSize)
	for i := range block {
		block[i] = "d" + strconv.Itoa(i*7919%personalBenchSize) + ".site.example"
	}
	rs, err := BuildWithGlobal(nil, Layers{
		SubBlock:  block,
		UserRules: []model.Rule{{Kind: model.KindAllow, Pattern: "own" + strconv.Itoa(tenant) + ".example"}},
	})
	if err != nil || rs.Stats.SubBlock != len(block) {
		b.Fatalf("unexpected build: %v", err)
	}
	return rs
}

// Run one cold build per process with -benchtime=1x. live-B is the retained
// heap delta after GC. B/op also includes generation of the input strings.
func BenchmarkPersonalSuffixBuild(b *testing.B) {
	for _, tenants := range []int{1, 4} {
		b.Run(strconv.Itoa(tenants), func(b *testing.B) {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			sets := make([]*RuleSet, tenants)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				for i := range sets {
					sets[i] = buildPersonalBenchSet(b, i)
				}
			}
			runtime.GC()
			runtime.ReadMemStats(&after)
			runtime.KeepAlive(sets)
			b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)), "live-B")
		})
	}
}

func BenchmarkPersonalSuffixLookup(b *testing.B) {
	rs := buildPersonalBenchSet(b, 0)
	for _, tc := range []struct {
		name, prefix, suffix string
		want                 Action
	}{
		{"exact", "d", ".site.example", ActionBlock},
		{"subdomain", "x.d", ".site.example", ActionBlock},
		{"miss", "d", ".other.example", ActionNone},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var queries [4096]string
			for i := range queries {
				queries[i] = tc.prefix + strconv.Itoa(i*3571%personalBenchSize) + tc.suffix
			}
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if got := rs.Match(queries[i%len(queries)], 1).Action; got != tc.want {
					b.Fatalf("action = %v, want %v", got, tc.want)
				}
				i++
			}
		})
	}
}
