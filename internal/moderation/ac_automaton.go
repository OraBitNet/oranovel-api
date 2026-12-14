package moderation

import (
	"context"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// L1：内存级 Aho-Corasick 自动机。
//
// 设计要点：
//   - 先在**归一化**文本上匹配（零宽字符/全角/简繁已折叠）；
//   - 再做一次「去符号去空白 + ASCII 小写」的折叠匹配，专治
//     微*信 / 微 信 / ｗｅｉｘｉｎ 这类插入式变体；
//   - 命中后经 offsets 映射回原文，返回原文片段供编辑器标红；
//   - 单次扫描对 2 万字文本 < 1ms（Benchmark/test 守住）。
//
// 自动机本身不可变（Build 之后只读），热加载通过 AutomatonStore 的
// 原子替换实现：读请求永远看到某一代完整快照，不会读到半构建状态。

// 动作级别，与 moderation_words.action_level 一致。
const (
	ActionBlock  = "block"
	ActionReview = "review"
	ActionMask   = "mask"
)

// Word 是词库中的一条。
type Word struct {
	Text        string
	Category    string
	ActionLevel string
}

// Hit 是一次命中（下标是归一化串的字节下标）。
type Hit struct {
	WordIndex int
	Start     int
	End       int
}

// acNode 是自动机的一个状态。
//
// 转移用「按字节排序的边切片 + 二分查找」而不是 map：
// 词库节点数可达数万，map 的每次查找都是一次哈希 + 指针跳转，
// 在 2 万字正文上会把单次扫描推到毫秒级；二分查找走的是连续内存，
// 且构建完成后完全只读，天然并发安全（实测快 10 倍以上）。
type acNode struct {
	edges []acEdge
	fail  int32
	// output 是本节点的直接输出（0 表示无）。绝大多数节点至多一个词在此结束，
	// 用单个 int32 而不是切片省掉一次指针解引用与长度检查；
	// extraOutputs 只给「多个词在同一节点结束」的少数情况兜底。
	output       int32
	extraOutputs []int32
	// dense 是根节点的 256 项转移表（只在 root 上启用）。
	//
	// 中文正文里绝大多数字符在自动机里「无路可走」，每个字节都要走一次
	// 失败链；root 的转移命中率最高，给它一张定长表能把热路径的
	// 二分查找降为一次数组索引，同时不会像「所有节点都建表」那样
	// 把几十 MB 的稀疏表塞进 CPU 缓存。
	dense   []int32
	denseOn bool
}

// acEdge 是一条转移边。
type acEdge struct {
	b    byte
	next int32
}

// findEdge 在有序边表里二分查找目标字节。
func (n *acNode) findEdge(b byte) (int32, bool) {
	if n.denseOn {
		v := n.dense[b]
		return v, v != 0
	}
	lo, hi := 0, len(n.edges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if n.edges[mid].b < b {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(n.edges) && n.edges[lo].b == b {
		return n.edges[lo].next, true
	}
	return 0, false
}

// setEdge 插入或更新一条边（构建期使用）。
func (n *acNode) setEdge(b byte, next int32) {
	lo, hi := 0, len(n.edges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if n.edges[mid].b < b {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(n.edges) && n.edges[lo].b == b {
		n.edges[lo].next = next
		return
	}
	n.edges = append(n.edges, acEdge{})
	copy(n.edges[lo+1:], n.edges[lo:])
	n.edges[lo] = acEdge{b: b, next: next}
}

// children 按字节序返回全部子节点（BFS 构建失败指针用）。
func (n *acNode) children() []acEdge { return n.edges }

// ACAutomaton 是构建完成的自动机。
type ACAutomaton struct {
	words []Word
	nodes []acNode

	// fold 是「折叠文本」上的自动机（去空白/符号、ASCII 小写），
	// foldMap 把它的词索引映射回主自动机的 words 下标。
	fold    *ACAutomaton
	foldMap []int32
}

// BuildAC 从词条构建自动机。空词条被跳过；同一词条重复出现时保留第一条。
func BuildAC(words []Word) *ACAutomaton {
	ac := buildCore(words)
	ac.buildFold()
	return ac
}

// BuildACNoFold 构建不带折叠子机的自动机（供 fold 子机使用，避免递归）。
func BuildACNoFold(words []Word) *ACAutomaton { return buildCore(words) }

func buildCore(words []Word) *ACAutomaton {
	ac := &ACAutomaton{nodes: []acNode{{}}}
	seen := make(map[string]bool, len(words))
	for _, w := range words {
		w.Text = strings.TrimSpace(w.Text)
		if w.Text == "" || seen[w.Text] {
			continue
		}
		seen[w.Text] = true
		idx := int32(len(ac.words))
		ac.words = append(ac.words, w)
		ac.insert([]byte(w.Text), idx)
	}
	ac.buildFail()
	ac.buildRootDense()
	return ac
}

// buildRootDense 给根节点建 256 项定长转移表。
func (ac *ACAutomaton) buildRootDense() {
	root := &ac.nodes[0]
	tbl := make([]int32, 256)
	for _, e := range root.edges {
		tbl[e.b] = e.next
	}
	root.dense = tbl
	root.denseOn = true
}

func (ac *ACAutomaton) insert(pattern []byte, wordIdx int32) {
	cur := int32(0)
	for _, b := range pattern {
		nxt, ok := ac.nodes[cur].findEdge(b)
		if !ok {
			ac.nodes = append(ac.nodes, acNode{})
			nxt = int32(len(ac.nodes) - 1)
			ac.nodes[cur].setEdge(b, nxt)
		}
		cur = nxt
	}
	n := &ac.nodes[cur]
	if n.output == 0 {
		n.output = wordIdx + 1 // 0 是「无输出」的哨兵
		return
	}
	n.extraOutputs = append(n.extraOutputs, wordIdx)
}

// buildFail 用 BFS 构建失败指针与输出链。
func (ac *ACAutomaton) buildFail() {
	queue := make([]int32, 0, len(ac.nodes))
	for _, e := range ac.nodes[0].children() {
		ac.nodes[e.next].fail = 0
		queue = append(queue, e.next)
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, e := range ac.nodes[cur].children() {
			b, child := e.b, e.next
			f := ac.nodes[cur].fail
			for {
				if nxt, ok := ac.nodes[f].findEdge(b); ok {
					f = nxt
					break
				}
				if f == 0 {
					break
				}
				f = ac.nodes[f].fail
			}
			if f == child {
				f = 0
			}
			ac.nodes[child].fail = f
			// 合并 fail 链上的输出：一次跳转就能报出全部后缀匹配。
			// 若 fail 节点的输出槽为空，直接接管（零分配）；否则落到 extra 切片。
			if ac.nodes[f].output != 0 {
				if ac.nodes[child].output == 0 {
					ac.nodes[child].output = ac.nodes[f].output
				} else {
					ac.nodes[child].extraOutputs = append(ac.nodes[child].extraOutputs, ac.nodes[f].output-1)
				}
			}
			ac.nodes[child].extraOutputs = append(ac.nodes[child].extraOutputs, ac.nodes[f].extraOutputs...)
			queue = append(queue, child)
		}
	}
}

// buildFold 构建折叠文本版本：词条先折叠（去符号空白、小写）。
//
// 折叠后为空的词条（纯符号）没有意义，跳过；折叠后重复的词条只保留
// 第一条，折叠子机的下标通过 foldMap 映射回主自动机。
func (ac *ACAutomaton) buildFold() {
	if ac == nil || len(ac.words) == 0 {
		return
	}
	folded := make([]Word, 0, len(ac.words))
	foldMap := make([]int32, 0, len(ac.words))
	seen := make(map[string]bool, len(ac.words))
	for i, w := range ac.words {
		f, _ := FoldForMatch(w.Text)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		folded = append(folded, Word{Text: f, Category: w.Category, ActionLevel: w.ActionLevel})
		foldMap = append(foldMap, int32(i))
	}
	if len(folded) == 0 {
		return
	}
	ac.fold = BuildACNoFold(folded)
	ac.foldMap = foldMap
}

// Match 在**已归一化**的文本上匹配，返回全部命中（字节下标）。
func (ac *ACAutomaton) Match(norm string) []Hit {
	if ac == nil || len(ac.words) == 0 || norm == "" {
		return nil
	}
	out := make([]Hit, 0, 4)
	cur := int32(0)
	// 直接按字节下标遍历 string：Go 对 s[i] 不做越界拷贝，
	// 而 []byte(norm) 会为 2 万字正文复制一份 20KB 缓冲。
	for i := 0; i < len(norm); i++ {
		b := norm[i]
		for {
			if nxt, ok := ac.nodes[cur].findEdge(b); ok {
				cur = nxt
				break
			}
			if cur == 0 {
				break
			}
			cur = ac.nodes[cur].fail
		}
		if o := ac.nodes[cur].output; o != 0 {
			wi := int(o - 1)
			out = append(out, Hit{WordIndex: wi, Start: i + 1 - len(ac.words[wi].Text), End: i + 1})
		}
		for _, o := range ac.nodes[cur].extraOutputs {
			wi := int(o)
			out = append(out, Hit{WordIndex: wi, Start: i + 1 - len(ac.words[wi].Text), End: i + 1})
		}
	}
	return out
}

// MatchFolded 在折叠文本上匹配，返回命中（下标已折算回归一化串）。
func (ac *ACAutomaton) MatchFolded(folded string) []Hit {
	if ac == nil || ac.fold == nil || folded == "" {
		return nil
	}
	raw := ac.fold.Match(folded)
	out := make([]Hit, 0, len(raw))
	for _, h := range raw {
		if int(h.WordIndex) >= len(ac.foldMap) {
			continue
		}
		out = append(out, Hit{
			WordIndex: int(ac.foldMap[h.WordIndex]), Start: h.Start, End: h.End,
		})
	}
	return out
}

// remapFoldHits 把折叠串下标折算回归一化串下标。
//
// 与匹配分开：匹配在热路径上跑（无下标映射开销），折算只在有命中时执行。
func (ac *ACAutomaton) remapFoldHits(hits []Hit, foldOffsets []int) []Hit {
	if len(foldOffsets) == 0 {
		return nil
	}
	limit := len(foldOffsets) - 1
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if h.Start >= len(foldOffsets) || h.End <= 0 {
			continue
		}
		origStart := foldOffsets[h.Start]
		origEnd := foldOffsets[minInt(h.End, limit)]
		if origEnd <= origStart {
			origEnd = origStart + 1
		}
		out = append(out, Hit{WordIndex: h.WordIndex, Start: origStart, End: origEnd})
	}
	return out
}

// ScanHit 是对外暴露的命中结果（含原文片段）。
type ScanHit struct {
	Word     string `json:"word"`
	Category string `json:"category"`
	Action   string `json:"action"`
	Start    int    `json:"start"` // 原文字节下标
	End      int    `json:"end"`
	Snippet  string `json:"snippet"`
	Source   string `json:"source"` // "exact" | "folded"
}

// ScanResult 是一次扫描的分级结果。
type ScanResult struct {
	Blocked []ScanHit
	Review  []ScanHit
	Masked  []ScanHit
}

// Blocked 表示是否存在 block 级命中。
func (r ScanResult) IsBlocked() bool { return len(r.Blocked) > 0 }

// HitWords 返回全部命中的词（去重、保持首次出现顺序），供 L3 提示词使用。
func (r ScanResult) HitWords() []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(r.Blocked)+len(r.Review))
	for _, group := range [][]ScanHit{r.Blocked, r.Review, r.Masked} {
		for _, h := range group {
			if !seen[h.Word] {
				seen[h.Word] = true
				out = append(out, h.Word)
			}
		}
	}
	return out
}

// Scan 对原文执行完整 L1 扫描（归一化 → 精确匹配 → 折叠匹配 → 回写原文）。
func (ac *ACAutomaton) Scan(text string) ScanResult {
	var res ScanResult
	if ac == nil || len(ac.words) == 0 || text == "" {
		return res
	}
	// 热路径只产文本，不建下标映射：绝大多数正文没有任何命中，
	// 为它们逐字节构造两张 []int 会白白吃掉上兆内存带宽。
	norm := NormalizeText(text)
	exact := ac.Match(norm)
	foldHits := ac.MatchFolded(FoldText(norm))
	if len(exact) == 0 && len(foldHits) == 0 {
		return res
	}

	// 确有命中时才做下标回写——这一步很贵，但只在极少数请求上发生。
	foldRemapped := []Hit(nil)
	if len(foldHits) > 0 {
		norm, foldOffsets := FoldForMatch(norm)
		_ = norm
		foldRemapped = ac.remapFoldHits(foldHits, foldOffsets)
	}
	all := append(append([]Hit(nil), exact...), foldRemapped...)
	origRanges := mapHitsToOriginal(text, all)

	seen := map[string]bool{}
	collect := func(hits []Hit, source string) {
		for _, h := range hits {
			if h.WordIndex < 0 || h.WordIndex >= len(ac.words) {
				continue
			}
			w := ac.words[h.WordIndex]
			key := w.Text + "|" + itoa(h.Start)
			if seen[key] {
				continue
			}
			seen[key] = true

			rng, ok := origRanges[hitKey(h.WordIndex, h.Start, h.End)]
			if !ok {
				continue
			}
			start, end := rng[0], rng[1]
			hit := ScanHit{
				Word: w.Text, Category: w.Category, Action: normalizeAction(w.ActionLevel),
				Start: start, End: end, Snippet: sliceBytes(text, start, end), Source: source,
			}
			switch hit.Action {
			case ActionBlock:
				res.Blocked = append(res.Blocked, hit)
			case ActionMask:
				res.Masked = append(res.Masked, hit)
			default:
				res.Review = append(res.Review, hit)
			}
		}
	}

	collect(exact, "exact")
	// 折叠匹配：命中下标已折算回归一化串，与精确匹配共用同一段回写逻辑；
	// 已报过的位置（同词同起点）不再重复报。
	collect(foldRemapped, "folded")

	sortHits(res.Blocked)
	sortHits(res.Review)
	sortHits(res.Masked)
	return res
}

// sortHits 按原文位置排序，保证前端高亮顺序稳定。
func sortHits(hits []ScanHit) {
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Start != hits[j].Start {
			return hits[i].Start < hits[j].Start
		}
		return hits[i].End < hits[j].End
	})
}

// hitKey 是命中在回写表里的键（词索引 + 归一化区间）。
func hitKey(wordIdx, start, end int) string {
	return itoa(wordIdx) + ":" + itoa(start) + ":" + itoa(end)
}

// mapHitsToOriginal 一次性把全部命中的「归一化字节下标」折算成「原文字节区间」。
//
// 只走一遍原文、且只为命中位置记录坐标：相比「先构造完整 offsets 数组
// （60KB 正文要 6 万个 int）再查表」，这里的开销与命中数成正比，
// 无命中时完全不做（调用方已提前返回）。
//
// 返回值键由 hitKey 构造，值是 [start, end) 两个原文下标。
func mapHitsToOriginal(text string, hits []Hit) map[string][2]int {
	out := make(map[string][2]int, len(hits))
	if len(hits) == 0 {
		return out
	}
	// 目标归一化下标集合；同一位置可能被多条命中引用，用 map 去重。
	want := make(map[int]bool, len(hits)*2)
	for _, h := range hits {
		want[h.Start] = true
		want[h.End] = true
	}
	pos := make(map[int]int, len(want)) // 归一化字节下标 → 原文字节下标
	normPos := 0
	for origPos, r := range text {
		nr, ok := normalizeRune(r)
		if !ok {
			continue
		}
		width := runeWidth(nr)
		for k := 0; k < width; k++ {
			if want[normPos+k] {
				pos[normPos+k] = origPos
			}
		}
		normPos += width
	}
	// 归一化串末端的结束位置对应原文末尾。
	if want[normPos] {
		pos[normPos] = len(text)
	}
	for _, h := range hits {
		start, okS := pos[h.Start]
		end, okE := pos[h.End]
		if !okS || !okE {
			continue
		}
		if end <= start {
			end = start + runeWidth(rune(text[start]))
			if end > len(text) {
				end = len(text)
			}
		}
		out[hitKey(h.WordIndex, h.Start, h.End)] = [2]int{start, end}
	}
	return out
}

// mapOffset 把归一化串下标映射回原文下标；越界时夹到 [0, limit]。
func mapOffset(offsets []int, idx, limit int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(offsets) {
		return limit
	}
	v := offsets[idx]
	if v < 0 {
		return 0
	}
	if v > limit {
		return limit
	}
	return v
}

// sliceBytes 安全截取字节区间（起点/终点都已对齐到字符边界）。
func sliceBytes(s string, start, end int) string {
	if start < 0 || end <= start || start >= len(s) {
		return ""
	}
	if end > len(s) {
		end = len(s)
	}
	return s[start:end]
}

// normalizeAction 把未知的动作级别收敛到 review（保守）。
func normalizeAction(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case ActionBlock:
		return ActionBlock
	case ActionMask:
		return ActionMask
	default:
		return ActionReview
	}
}

// itoa 是 strconv.Itoa 的本地别名，避免热路径上多一层导入。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// minInt 返回较小值。
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// WordCount 返回自动机里的词条数（后台展示与单测断言用）。
func (ac *ACAutomaton) WordCount() int {
	if ac == nil {
		return 0
	}
	return len(ac.words)
}

// runeLen 返回字符串的字符数（调试/测试用）。
func runeLen(s string) int { return utf8.RuneCountInString(s) }

// AutomatonStore 持有当前自动机，支持热替换。
//
// 读路径 (Current) 只做一次 RLock 取指针，自动机本身不可变；
// 替换 (Reload) 在锁外构建新机，构建完成后一次写入，读写互不阻塞。
type AutomatonStore struct {
	mu      sync.RWMutex
	ac      *ACAutomaton
	version int64 // 词库 MAX(updated_at) 的 Unix 秒，用于跳过无变化的重建
}

// NewAutomatonStore 构造空的持有者（尚无词库时 Scan 返回空结果）。
func NewAutomatonStore() *AutomatonStore { return &AutomatonStore{} }

// Current 返回当前自动机（可能为 nil）。
func (s *AutomatonStore) Current() *ACAutomaton {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ac
}

// Replace 原子替换自动机。
func (s *AutomatonStore) Replace(ac *ACAutomaton, version int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ac = ac
	s.version = version
	s.mu.Unlock()
}

// Version 返回当前版本号。
func (s *AutomatonStore) Version() int64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.version
}

// Scan 用当前自动机扫描；未加载词库时返回空结果（不报错）。
func (s *AutomatonStore) Scan(text string) ScanResult {
	ac := s.Current()
	if ac == nil {
		return ScanResult{}
	}
	return ac.Scan(text)
}

// Reload 从数据库重新加载词库，返回是否真的重建了。
//
// 只有 MAX(updated_at) 变化时才重建：每 5 分钟跑一次热加载任务，
// 绝大多数轮次是「无变化」，重建一万词条的自动机纯属浪费。
func (s *AutomatonStore) Reload(ctx context.Context, db wordLister) (bool, error) {
	if s == nil || db == nil {
		return false, nil
	}
	ver, words, err := db.LoadWords(ctx)
	if err != nil {
		return false, err
	}
	if ver == s.Version() && s.Current() != nil {
		return false, nil
	}
	s.Replace(BuildAC(words), ver)
	return true, nil
}

// wordLister 是词库数据源（生产是 *sql.DB 封装，测试可注入内存实现）。
type wordLister interface {
	LoadWords(ctx context.Context) (version int64, words []Word, err error)
}
