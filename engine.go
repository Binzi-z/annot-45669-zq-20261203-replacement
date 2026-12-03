package rentalquote

import (
	"fmt"
	"sort"
)

// SolveResult 是一次求解的结论与可回放依据。
type SolveResult struct {
	Plan        []PlannedSegment
	GrossCents  int
	WaivedCents int
	PayCents    int
	Trace       Trace
	Stats       SolveStats
}

// stateKey 用定长字节串编码“位置无关”的累计状态：
// [0,G) 各组是否已使用；[G,2G) 各组累计分段数；[2G] 位置所属周的已抵扣次数。
// 位置不进键，位置由 dpState 显式承载，因此同字节状态出现在不同位置时不会互相覆盖。
type stateKey string

// dpState 是全局 DP 表中的一个状态：某个位置上的某条累计状态及其最优到达路径。
type dpState struct {
	pos       int // 已覆盖到的位置（下一段的起始位）
	key       stateKey
	parentPos int
	parentKey stateKey
	lastOff   string
	lastGrp   string
	lastStart int
	lastEnd   int
	lastWeek  int
	lastWaive bool
	lastPay   int
	lastGross int
	cost      int // 累计应付整数分
	segments  int // 累计分段数
	// pathKey 是时间正序固定编号序列的增量编码（以 \x00 连接），
	// 使平局时的字典序比较退化为 O(1) 字符串比较，避免沿父链反复重算。
	pathKey string
}

// tableKey 是全局表的复合键：位置 + 累计状态。
type tableKey struct {
	pos int
	key stateKey
}

// Solver 持有一份固定报价版本与周度余额的只读上下文。
type Solver struct {
	catalog Catalog
	ledger  Ledger

	offerings []Offering          // 按固定编号排序，保证确定性
	groups    []string            // 组索引
	grpIndex  map[string]int      // 组 -> 索引
	caps      []int               // 每组上限，0 表示不限
	incompat  map[string]struct{} // 无序互斥组对键集合
	balance   map[int]int         // 每周可用次数
}

// NewSolver 基于不可变快照构造求解器。
func NewSolver(c Catalog, l Ledger) (*Solver, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	s := &Solver{catalog: c, ledger: l, grpIndex: map[string]int{}, balance: map[int]int{}}
	s.offerings = append(s.offerings, c.Offerings...)
	sort.Slice(s.offerings, func(i, j int) bool { return s.offerings[i].ID < s.offerings[j].ID })

	grpSet := map[string]struct{}{}
	for _, o := range s.offerings {
		grpSet[o.Group] = struct{}{}
	}
	for g := range grpSet {
		s.groups = append(s.groups, g)
	}
	sort.Strings(s.groups)
	for i, g := range s.groups {
		s.grpIndex[g] = i
	}
	s.caps = make([]int, len(s.groups))
	for i, g := range s.groups {
		s.caps[i] = c.Rules.GroupCap[g] // 缺省 0 = 不限
	}

	s.incompat = map[string]struct{}{}
	for _, p := range c.Rules.Incompatible {
		s.incompat[p.key()] = struct{}{}
	}

	// 每周可用余额聚合；状态只按“位置所属周”读取，无需周序号索引。
	for _, e := range l.Entries {
		if !e.Closed && e.Available() > 0 {
			s.balance[e.Week] += e.Available()
		}
	}
	return s, nil
}

func (s *Solver) groupBytes() int { return len(s.groups) }

// state 定长布局:
//
//	[0,G)   各组是否已使用（0/1）
//	[G,2G)  各组累计分段数
//	[2G]    位置所属周的已抵扣次数（跨入新周时由迁移逻辑清零）
//
// 历史周的抵扣数不会约束未来迁移，因此只保留“当前周”计数器，
// 状态空间与周数解耦。
const stateSuffixBytes = 1

func (s *Solver) emptyState() stateKey {
	return stateKey(make([]byte, 2*s.groupBytes()+stateSuffixBytes))
}

// waiverPos 是当前周已抵扣计数在状态键中的下标。
func (s *Solver) waiverPos() int { return 2 * s.groupBytes() }

// dpRun 是一次 DP 展开的全部产物，全量与增量路径共用。
type dpRun struct {
	table map[tableKey]*dpState
	byPos map[int][]stateKey // 每个位置上的状态键（已排序，确定遍历顺序）
	stats SolveStats
}

// Solve 在 [req.Start, req.Start+req.Duration) 上求最优方案。
func (s *Solver) Solve(req QuoteRequest) (*SolveResult, error) {
	if req.Duration <= 0 {
		return nil, fmt.Errorf("%w: 租期天数必须为正", ErrInvalidInput)
	}
	run, err := s.runDP(req, -1, nil)
	if err != nil {
		return nil, err
	}
	return s.finalize(req, run)
}

// runDP 按位置升序展开全局 DP。
// prefix 非空时为增量路径：prefix 中位置 < recomputeFrom 的状态直接复用，
// 从 recomputeFrom 起继续展开；stats 区分复用与实际重算的状态/区段。
func (s *Solver) runDP(req QuoteRequest, recomputeFrom int, prefix *dpRun) (*dpRun, error) {
	start := req.Start
	end := req.Start + req.Duration
	G := s.groupBytes()

	run := &dpRun{
		table: map[tableKey]*dpState{},
		byPos: map[int][]stateKey{},
	}
	stats := SolveStats{FromPosition: -1}

	// 初始化：全量从根状态开始；增量则把前缀状态整体搬入并从切点继续。
	var worklist []int
	enqueued := map[int]bool{}
	enqueue := func(pos int) {
		if !enqueued[pos] {
			enqueued[pos] = true
			worklist = append(worklist, pos)
		}
	}
	if prefix != nil && recomputeFrom > start {
		for tk, st := range prefix.table {
			if st.pos >= recomputeFrom {
				continue // 切点及之后的状态丢弃重算
			}
			cp := *st
			run.table[tk] = &cp
		}
		rootKey := s.emptyState()
		for pos, keys := range prefix.byPos {
			if pos >= recomputeFrom {
				continue
			}
			run.byPos[pos] = append([]stateKey(nil), keys...)
			for _, k := range keys {
				if !(pos == start && k == rootKey) {
					stats.ReusedStates++ // 根键不计入复用状态
				}
			}
			enqueue(pos) // 前缀位置作为展开源；其状态数只统计一次
		}
		stats.FromPosition = recomputeFrom
	} else {
		// 全量路径，或切点不晚于租期起点（前缀无可复用内容）：从根状态重新展开。
		root := s.emptyState()
		run.table[tableKey{pos: start, key: root}] = &dpState{pos: start, key: root, parentPos: -1}
		run.byPos[start] = []stateKey{root}
		enqueue(start)
	}

	for len(worklist) > 0 {
		// 每次取最小位置，保证父状态一定先于子状态定型。
		sort.Ints(worklist)
		pos := worklist[0]
		worklist = worklist[1:]
		if pos >= end {
			continue
		}
		keys := append([]stateKey(nil), run.byPos[pos]...)
		sortStateKeys(keys)
		for _, key := range keys {
			state := run.table[tableKey{pos: pos, key: key}]
			kb := []byte(key)
			for _, off := range s.offerings {
				stats.TransitionsTried++
				if pos+off.Days > end || !off.ValidAt(pos) {
					continue // 超出租期或不在套餐有效期内
				}
				gi := s.grpIndex[off.Group]

				// 同组累计次数上限。
				used := int(kb[G+gi])
				if cap := s.caps[gi]; cap > 0 && used+1 > cap {
					continue
				}
				// 跨组搭配限制：与任一已使用且互斥的组冲突。
				if s.hasIncompatible(off.Group, kb[:G]) {
					continue
				}

				// 抵扣选择：跨周分段恒不可抵扣；单周分段在周内余额充足时
				// 同时枚举“不抵扣”和“抵扣”两条迁移，使次数可留给同周更贵的分段。
				// 状态中只保留“位置所属周”的已抵扣计数；跨入新周时自动清零，
				// 因此状态空间不随周数增长。
				week := -1
				singleWeek := WeekOf(pos) == WeekOf(pos+off.Days-1)
				canWaive := false
				if singleWeek {
					week = WeekOf(pos)
					if bal, ok := s.balance[week]; ok && int(kb[s.waiverPos()]) < bal {
						canWaive = true
					}
				}
				choices := []bool{false}
				if canWaive {
					choices = append(choices, true)
				}
				nextPos := pos + off.Days
				sameWeek := WeekOf(nextPos) == WeekOf(pos)
				for _, waive := range choices {
					nkb := append([]byte(nil), kb...)
					nkb[gi] = 1
					nkb[G+gi]++
					// 新位置仍在同一周才延续计数，否则新周从 0 开始。
					if sameWeek {
						if waive {
							nkb[s.waiverPos()]++
						}
					} else {
						nkb[s.waiverPos()] = 0
					}
					nk := stateKey(nkb)
					pay := off.Cents
					if waive {
						pay = 0
					}
					tk := tableKey{pos: nextPos, key: nk}
					cand := &dpState{
						pos:       nextPos,
						key:       nk,
						parentPos: pos,
						parentKey: key,
						lastOff:   off.ID,
						lastGrp:   off.Group,
						lastStart: pos,
						lastEnd:   nextPos,
						lastWeek:  week,
						lastWaive: waive,
						lastPay:   pay,
						lastGross: off.Cents,
						cost:      state.cost + pay,
						segments:  state.segments + 1,
						pathKey:   state.pathKey + "\x00" + off.ID,
					}
					stats.TransitionsKept++
					if exist, ok := run.table[tk]; ok {
						if s.betterState(cand, exist) {
							run.table[tk] = cand
						}
					} else {
						run.table[tk] = cand
						run.byPos[nextPos] = append(run.byPos[nextPos], nk)
						enqueue(nextPos)
					}
				}
			}
		}
	}

	// 统计：根键不计入 StatesVisited；增量时区分复用与重算。
	total := 0
	for pos, keys := range run.byPos {
		if pos == start && len(keys) == 1 && keys[0] == s.emptyState() {
			continue
		}
		total += len(keys)
	}
	stats.StatesVisited = total
	stats.RecomputedStates = total - stats.ReusedStates
	stats.RecomputedSegments = s.recomputedSegmentCount(run, req, recomputeFrom)
	run.stats = stats
	if len(run.byPos[end]) == 0 {
		return run, fmt.Errorf("%w: 租期 %d..%d 无法被可行分段恰好覆盖", ErrNoFeasiblePlan, start, end)
	}
	return run, nil
}

// recomputedSegmentCount 统计增量重算实际触及的位置区段数（切点及之后出现过状态的位置）。
func (s *Solver) recomputedSegmentCount(run *dpRun, req QuoteRequest, recomputeFrom int) int {
	if recomputeFrom < 0 {
		n := 0
		for pos := range run.byPos {
			if pos != req.Start {
				n++
			}
		}
		return n
	}
	n := 0
	for pos := range run.byPos {
		if pos >= recomputeFrom {
			n++
		}
	}
	return n
}

// betterState 实现目标排序：应付整数分 -> 分段数 -> 固定编号序列字典序。
// 字典序由节点上增量维护的 pathKey 承载，比较为 O(1)。
func (s *Solver) betterState(cand, exist *dpState) bool {
	if cand.cost != exist.cost {
		return cand.cost < exist.cost
	}
	if cand.segments != exist.segments {
		return cand.segments < exist.segments
	}
	return cand.pathKey < exist.pathKey
}

// finalize 从终点位置的状态中选最优，还原方案并组装可回放结果。
func (s *Solver) finalize(req QuoteRequest, run *dpRun) (*SolveResult, error) {
	end := req.Start + req.Duration
	keys := append([]stateKey(nil), run.byPos[end]...)
	sortStateKeys(keys)
	var best *dpState
	for _, key := range keys {
		st := run.table[tableKey{pos: end, key: key}]
		if best == nil || s.betterState(st, best) {
			best = st
		}
	}
	plan, decisions := s.reconstruct(best, run.table)
	gross, waived := 0, 0
	for _, p := range plan {
		gross += p.GrossCents
		if p.Waived {
			waived += p.GrossCents
		}
	}
	s.assignCreditEntries(plan, decisions)

	trace := Trace{
		CatalogDigest: s.catalog.Digest,
		LedgerDigest:  s.ledger.Digest,
		Request:       req,
		Offerings:     append([]Offering(nil), s.catalog.Offerings...),
		Rules:         s.catalog.Rules,
		Entries:       append([]LedgerEntry(nil), s.ledger.Entries...),
		WeeklyBalance: cloneBalance(s.balance),
		Decisions:     decisions,
		Stats:         run.stats,
	}
	return &SolveResult{
		Plan:        plan,
		GrossCents:  gross,
		WaivedCents: waived,
		PayCents:    best.cost,
		Trace:       trace,
		Stats:       run.stats,
	}, nil
}

func (s *Solver) hasIncompatible(group string, usedFlags []byte) bool {
	for j, flag := range usedFlags {
		if flag != 1 {
			continue
		}
		other := s.groups[j]
		if _, bad := s.incompat[GroupPair{A: group, B: other}.key()]; bad {
			return true
		}
	}
	return false
}

// reconstruct 沿父链还原分段与逐段决策（恢复为时间正序）。
func (s *Solver) reconstruct(last *dpState, table map[tableKey]*dpState) ([]PlannedSegment, []TraceDecision) {
	var revPlan []PlannedSegment
	var revDec []TraceDecision
	st := last
	for st != nil && st.parentPos >= 0 {
		off := s.offeringByID(st.lastOff)
		p := PlannedSegment{
			OfferingID: off.ID,
			Group:      off.Group,
			Start:      st.lastStart,
			End:        st.lastEnd,
			Days:       off.Days,
			GrossCents: st.lastGross,
			Week:       st.lastWeek,
			Waived:     st.lastWaive,
			PayCents:   st.lastPay,
		}
		revPlan = append(revPlan, p)
		revDec = append(revDec, TraceDecision{
			Position:   st.lastStart,
			OfferingID: off.ID,
			Group:      off.Group,
			Start:      st.lastStart,
			End:        st.lastEnd,
			ValidityOK: off.ValidAt(st.lastStart),
			SingleWeek: st.lastWeek >= 0,
			Week:       st.lastWeek,
			GrossCents: st.lastGross,
			Waived:     st.lastWaive,
			PayCents:   st.lastPay,
			GroupUsed:  st.segments,
		})
		st = table[tableKey{pos: st.parentPos, key: st.parentKey}]
	}
	for i, j := 0, len(revPlan)-1; i < j; i, j = i+1, j-1 {
		revPlan[i], revPlan[j] = revPlan[j], revPlan[i]
		revDec[i], revDec[j] = revDec[j], revDec[i]
	}
	return revPlan, revDec
}

// assignCreditEntries 按周把抵扣确定性地落到具体次数账条目上
// （条目编号升序，先到先得），并同步回填 trace 决策。
func (s *Solver) assignCreditEntries(plan []PlannedSegment, decisions []TraceDecision) {
	remaining := map[string]int{}
	entryWeek := map[string]int{}
	var ids []string
	for _, e := range s.ledger.Entries {
		if !e.Closed && e.Available() > 0 {
			remaining[e.ID] = e.Available()
			entryWeek[e.ID] = e.Week
			ids = append(ids, e.ID)
		}
	}
	sort.Strings(ids)
	for i := range plan {
		p := &plan[i]
		if !p.Waived {
			continue
		}
		for _, id := range ids {
			if entryWeek[id] != p.Week || remaining[id] <= 0 {
				continue
			}
			p.CreditEntryID = id
			remaining[id]--
			break
		}
		if p.CreditEntryID == "" {
			// 理论不可达：DP 已保证周内抵扣数不超过余额。
			p.Waived = false
			p.PayCents = p.GrossCents
			decisions[i].Waived = false
			decisions[i].PayCents = p.GrossCents
			continue
		}
		decisions[i].CreditEntry = p.CreditEntryID
	}
}

func (s *Solver) offeringByID(id string) Offering {
	for _, o := range s.offerings {
		if o.ID == id {
			return o
		}
	}
	return Offering{}
}

func cloneBalance(m map[int]int) map[int]int {
	out := make(map[int]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// sortStateKeys 按字节序排序状态键，保证同位置处理与回放输出确定。
func sortStateKeys(keys []stateKey) {
	sort.Slice(keys, func(i, j int) bool {
		a, b := []byte(keys[i]), []byte(keys[j])
		n := len(a)
		if len(b) < n {
			n = len(b)
		}
		for k := 0; k < n; k++ {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return len(a) < len(b)
	})
}
