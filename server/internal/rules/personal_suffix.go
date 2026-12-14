package rules

import (
	"hash/maphash"
	"math"
	"sort"
	"strings"
	"sync"
	"weak"
)

// 固定槽数限制元数据，弱引用允许最后一个 RuleSet 释放时整份订阅一起回收。
// 仅构建时按槽加锁，查询只读。缓存中没有租户、动作、通配符或全局策略。
var personalCache [1024]struct {
	sync.Mutex
	set weak.Pointer[suffixSet]
}

var personalSeed = maphash.MakeSeed()
var emptyPersonal suffixSet

// 平均每桶 4 条，每条约 1 字节索引 + 1 字节长度。最后一项是结束偏移量。
func newBuckets(n int) []uint32 { return make([]uint32, (n+3)/4+1) }

// 构建期间链表用从 1 开始的下标，0 表示链尾。只给发生规范化的条目
// 按页分配字符串头，避免因为一个大写域名就复制整个输入切片。
const domainPageSize = 256

type suffixBuilder struct {
	raw     []string
	changed []*[domainPageSize]string
	heads   []uint32
	next    []uint32
}

func (b *suffixBuilder) domain(id uint32) string {
	i := id - 1
	if b.changed != nil {
		if page := b.changed[i/domainPageSize]; page != nil && page[i%domainPageSize] != "" {
			return page[i%domainPageSize]
		}
	}
	return b.raw[i]
}

func (b *suffixBuilder) add(i int, d string, hash uint64) bool {
	bucket := hash % uint64(len(b.heads)-1)
	for id := b.heads[bucket]; id != 0; id = b.next[id-1] {
		if b.domain(id) == d {
			return false
		}
	}
	if d != b.raw[i] {
		if b.changed == nil {
			b.changed = make([]*[domainPageSize]string, (len(b.raw)+domainPageSize-1)/domainPageSize)
		}
		p := i / domainPageSize
		if b.changed[p] == nil {
			b.changed[p] = new([domainPageSize]string)
		}
		b.changed[p][i%domainPageSize] = d
	}
	b.next[i], b.heads[bucket] = b.heads[bucket], uint32(i+1)
	return true
}

func personalSuffixes(domains []string) *suffixSet {
	// 链表下标和字节偏移必须可用 uint32 表示，Builder.Grow 还要求能转成 int。
	return compilePersonalSuffixes(domains, min(math.MaxUint32, math.MaxInt))
}

func compilePersonalSuffixes(domains []string, limit uint64) *suffixSet {
	if len(domains) == 0 {
		return &emptyPersonal
	}
	if uint64(len(domains)) > limit {
		return unpackedSuffixes(domains)
	}
	b := suffixBuilder{raw: domains, heads: newBuckets(len(domains)), next: make([]uint32, len(domains))}
	var total, key uint64
	var size int
	for i, raw := range domains {
		if isGlobPattern(raw) {
			continue
		}
		d, err := normalizeDomain(raw)
		if err != nil {
			continue
		}
		h := maphash.String(personalSeed, d)
		if !b.add(i, d, h) {
			continue
		}
		total += uint64(len(d)) + 1
		if total > limit {
			return unpackedSuffixes(domains)
		}
		key += h // 与输入顺序和重复次数无关
		size++
	}
	if size == 0 {
		return &emptyPersonal
	}
	slot := &personalCache[key%uint64(len(personalCache))]
	slot.Lock()
	defer slot.Unlock()
	if old := slot.set.Value(); old != nil && old.size == size && b.equalDomains(old) {
		return old
	}
	s := b.pack(size, int(total))
	slot.set = weak.Make(s)
	return s
}

func (b *suffixBuilder) pack(size, total int) *suffixSet {
	// 大量重复的输入按去重后的规模重新分桶，不长期保留稀疏索引。
	if len(b.heads)-1 > (size+1)/2 {
		small := newBuckets(size)
		for _, id := range b.heads {
			for id != 0 {
				bucket := maphash.String(personalSeed, b.domain(id)) % uint64(len(small)-1)
				next := b.next[id-1]
				b.next[id-1], small[bucket] = small[bucket], id
				id = next
			}
		}
		b.heads = small
	}
	// 链头原地改成偏移量。normalizeDomain 保证每条域名长度在 1 到 253 之间。
	var data strings.Builder
	data.Grow(total)
	for i, id := range b.heads {
		b.heads[i] = uint32(data.Len())
		for ; id != 0; id = b.next[id-1] {
			d := b.domain(id)
			data.WriteByte(byte(len(d)))
			data.WriteString(d)
		}
	}
	return &suffixSet{data: data.String(), offsets: b.heads, size: size}
}

func unpackedSuffixes(domains []string) *suffixSet {
	s := newSuffixSet()
	s.add(domains)
	s.finish()
	return s
}

// 哈希只选槽，两个集合均去重且条数相等时，仍须验证每一个完整域名。
func (b *suffixBuilder) equalDomains(s *suffixSet) bool {
	for _, id := range b.heads {
		for ; id != 0; id = b.next[id-1] {
			if !s.contains(b.domain(id)) {
				return false
			}
		}
	}
	return true
}

func (s *suffixSet) contains(d string) bool {
	if s.offsets == nil {
		i := sort.SearchStrings(s.sorted, d)
		return i < len(s.sorted) && s.sorted[i] == d
	}
	i := maphash.String(personalSeed, d) % uint64(len(s.offsets)-1)
	bucket := s.data[s.offsets[i]:s.offsets[i+1]]
	for len(bucket) != 0 {
		end := 1 + int(bucket[0])
		if bucket[1:end] == d {
			return true
		}
		bucket = bucket[end:]
	}
	return false
}
