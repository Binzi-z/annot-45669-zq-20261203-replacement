package rentalquote

import "sort"

// OraclePlan 是穷举参考实现选出的方案，字段语义与引擎输出一一对应。
type OraclePlan struct {
	Plan        []PlannedSegment
	GrossCents  int
	WaivedCents int
	PayCents    int
	SegmentIDs  []string // 时间正序的固定编号序列，用于次级排序核对
}

// OracleSolve 用 DFS 枚举全部可行分段方案，并对每个方案穷举全部合法抵扣组合，
// 独立于引擎的动态规划实现，作为测试中的正确性基准。
//
// 枚举范围：
//   - 连续分段恰好覆盖 [start, start+duration)；
//   - 每段必须在套餐有效期内；
//   - 同组累计次数不超过上限；
//   - 互斥组对不得同时出现；
//   - 仅落在同一周内的分段可抵扣，且每周抵扣数不超过该周余额；
//   - 对同一分段集合，枚举“哪些单周分段被抵扣”的全部子集。
func OracleSolve(c Catalog, l Ledger, req QuoteRequest) (*OraclePlan, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	if req.Duration <= 0 {
		return nil, ErrInvalidInput
	}
	offerings := append([]Offering(nil), c.Offerings...)
	sort.Slice(offerings, func(i, j int) bool { return offerings[i].ID < offerings[j].ID })

	balance := map[int]int{}
	for _, e := range l.Entries {
		if !e.Closed {
			balance[e.Week] += e.Available()
		}
	}
	incompat := map[string]struct{}{}
	for _, p := range c.Rules.Incompatible {
		incompat[p.key()] = struct{}{}
	}

	oracle := &OraclePlan{PayCents: -1}
	state := oracleState{
		c:        c,
		offer:    offerings,
		balance:  balance,
		incompat: incompat,
		weekUsed: map[int]int{},
		groupCnt: map[string]int{},
		usedGrp:  map[string]bool{},
		best:     oracle,
	}
	state.dfs(req.Start, req.Start+req.Duration, nil)
	if oracle.PayCents < 0 {
		return nil, ErrNoFeasiblePlan
	}
	return oracle, nil
}

type oracleState struct {
	c        Catalog
	offer    []Offering
	balance  map[int]int
	incompat map[string]struct{}
	weekUsed map[int]int
	groupCnt map[string]int
	usedGrp  map[string]bool
	best     *OraclePlan
}

// dfs 在位置 pos 上枚举下一段，直到恰好到达 end。
func (st *oracleState) dfs(pos, end int, chosen []PlannedSegment) {
	if pos == end {
		st.evaluateWaives(chosen)
		return
	}
	for _, off := range st.offer {
		if pos+off.Days > end || !off.ValidAt(pos) {
			continue
		}
		if cap := st.c.Rules.GroupCap[off.Group]; cap > 0 && st.groupCnt[off.Group]+1 > cap {
			continue
		}
		bad := false
		for g := range st.usedGrp {
			if _, ok := st.incompat[GroupPair{A: off.Group, B: g}.key()]; ok {
				bad = true
				break
			}
		}
		if bad {
			continue
		}

		week := -1
		if WeekOf(pos) == WeekOf(pos+off.Days-1) {
			week = WeekOf(pos)
		}
		seg := PlannedSegment{
			OfferingID: off.ID,
			Group:      off.Group,
			Start:      pos,
			End:        pos + off.Days,
			Days:       off.Days,
			GrossCents: off.Cents,
			Week:       week,
			PayCents:   off.Cents,
		}
		st.groupCnt[off.Group]++
		st.usedGrp[off.Group] = true
		st.dfs(pos+off.Days, end, append(chosen, seg))
		st.groupCnt[off.Group]--
		if st.groupCnt[off.Group] == 0 {
			delete(st.usedGrp, off.Group)
		}
	}
}

// evaluateWaives 对一个完整分段方案枚举全部合法抵扣子集（按单周可抵扣段）。
func (st *oracleState) evaluateWaives(chosen []PlannedSegment) {
	var eligible []int // 可抵扣分段在 chosen 中的下标
	for i, p := range chosen {
		if p.Week >= 0 && st.balance[p.Week] > 0 {
			eligible = append(eligible, i)
		}
	}
	// 掩码枚举：n<=32 足以覆盖穷举测试中的小实例。
	n := len(eligible)
	if n > 32 {
		n = 32
	}
	for mask := 0; mask < (1 << n); mask++ {
		used := map[int]int{}
		ok := true
		for bit := 0; bit < n; bit++ {
			if mask&(1<<bit) == 0 {
				continue
			}
			p := chosen[eligible[bit]]
			used[p.Week]++
			if used[p.Week] > st.balance[p.Week] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		st.commit(chosen, eligible, mask)
	}
}

// commit 按某一抵扣掩码构造候选方案并与当前最优比较。
func (st *oracleState) commit(chosen []PlannedSegment, eligible []int, mask int) {
	plan := make([]PlannedSegment, len(chosen))
	copy(plan, chosen)
	waiveSet := map[int]bool{}
	for bit := range eligible {
		if mask&(1<<bit) != 0 {
			waiveSet[eligible[bit]] = true
		}
	}
	gross, waived, pay := 0, 0, 0
	ids := make([]string, len(plan))
	for i := range plan {
		p := &plan[i]
		ids[i] = p.OfferingID
		gross += p.GrossCents
		if waiveSet[i] {
			p.Waived = true
			p.PayCents = 0
			waived += p.GrossCents
		} else {
			p.Waived = false
			p.PayCents = p.GrossCents
		}
		pay += p.PayCents
	}
	cand := OraclePlan{
		Plan:        plan,
		GrossCents:  gross,
		WaivedCents: waived,
		PayCents:    pay,
		SegmentIDs:  ids,
	}
	if st.prefer(cand) {
		st.best.Plan = append([]PlannedSegment(nil), plan...)
		st.best.GrossCents = gross
		st.best.WaivedCents = waived
		st.best.PayCents = pay
		st.best.SegmentIDs = append([]string(nil), ids...)
	}
}

// prefer 与引擎目标排序一致：应付 -> 分段数 -> 固定编号字典序。
func (st *oracleState) prefer(cand OraclePlan) bool {
	b := st.best
	if b.PayCents < 0 {
		return true
	}
	if cand.PayCents != b.PayCents {
		return cand.PayCents < b.PayCents
	}
	if len(cand.SegmentIDs) != len(b.SegmentIDs) {
		return len(cand.SegmentIDs) < len(b.SegmentIDs)
	}
	for i := range cand.SegmentIDs {
		if cand.SegmentIDs[i] != b.SegmentIDs[i] {
			return cand.SegmentIDs[i] < b.SegmentIDs[i]
		}
	}
	return false
}
