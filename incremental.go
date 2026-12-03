package rentalquote

import "sort"

// ChangeKind 描述一次报价规则更正的影响面。
type ChangeKind int

const (
	// ChangeNone 无实质变化。
	ChangeNone ChangeKind = iota
	// ChangePriceOnly 仅整数分价格变化；可达性结构不变，可局部重算。
	ChangePriceOnly
	// ChangeStructural 固定编号/天数/有效期/分组/上限/互斥关系变化，必须全量重算。
	ChangeStructural
)

// IncrementalResult 是一次（可能局部的）规则更正重算结果。
type IncrementalResult struct {
	Kind       ChangeKind
	Result     *SolveResult
	Stats      SolveStats
	FullStats  SolveStats // 同输入全量重算的统计，用于核对与对照
	Recomputed bool
}

// cachedRun 缓存上一次求解的全局 DP，供局部更正复用。
type cachedRun struct {
	req QuoteRequest
	run *dpRun
}

// IncrementalSolver 在同一请求上缓存 DP 表，支持“局部规则更正 -> 最小重算”。
type IncrementalSolver struct {
	catalog Catalog
	ledger  Ledger
	cache   *cachedRun
}

// NewIncrementalSolver 构造带缓存的求解器。
func NewIncrementalSolver(c Catalog, l Ledger) *IncrementalSolver {
	return &IncrementalSolver{catalog: c, ledger: l}
}

// DiffCatalog 判定旧版本到新版本的更正类型。
// 仅当所有固定编号仍存在且除 Cents 外的属性完全一致、规则集完全一致时才视为纯价格更正。
func DiffCatalog(oldC, newC Catalog) ChangeKind {
	oldByID := map[string]Offering{}
	for _, o := range oldC.Offerings {
		oldByID[o.ID] = o
	}
	if len(oldByID) != len(newC.Offerings) {
		return ChangeStructural
	}
	priceOnly := false
	for _, no := range newC.Offerings {
		oo, ok := oldByID[no.ID]
		if !ok {
			return ChangeStructural
		}
		if oo.Group != no.Group || oo.Days != no.Days ||
			oo.ValidFrom != no.ValidFrom || oo.ValidTo != no.ValidTo {
			return ChangeStructural
		}
		if oo.Cents != no.Cents {
			priceOnly = true
		}
	}
	if !rulesEqual(oldC.Rules, newC.Rules) {
		return ChangeStructural
	}
	if !priceOnly {
		return ChangeNone
	}
	return ChangePriceOnly
}

func rulesEqual(a, b Rules) bool {
	if len(a.GroupCap) != len(b.GroupCap) || len(a.Incompatible) != len(b.Incompatible) {
		return false
	}
	for k, v := range a.GroupCap {
		if b.GroupCap[k] != v {
			return false
		}
	}
	ap := map[string]bool{}
	for _, p := range a.Incompatible {
		ap[p.key()] = true
	}
	for _, p := range b.Incompatible {
		if !ap[p.key()] {
			return false
		}
	}
	return true
}

// Solve 全量求解并刷新缓存。
func (is *IncrementalSolver) Solve(req QuoteRequest) (*SolveResult, error) {
	solver, err := NewSolver(is.catalog, is.ledger)
	if err != nil {
		return nil, err
	}
	run, err := solver.runDP(req, -1, nil)
	if err != nil {
		is.cache = nil
		return nil, err
	}
	res, err := solver.finalize(req, run)
	if err != nil {
		return nil, err
	}
	is.cache = &cachedRun{req: req, run: run}
	return res, nil
}

// ApplyCorrection 在报价规则被更正后重算。
// 纯价格更正：定位含变更编号分段的最早起始位置，丢弃该位置及之后的状态，前缀整体复用；
// 结构变更或缓存缺失：回退到全量重算。
// 局部路径同时跑一遍全量重算做双跑核对，统计数据在 IncrementalResult 中给出。
func (is *IncrementalSolver) ApplyCorrection(newCatalog Catalog, req QuoteRequest) (*IncrementalResult, error) {
	kind := DiffCatalog(is.catalog, newCatalog)
	out := &IncrementalResult{Kind: kind}

	if kind == ChangeNone && is.cache != nil && sameRequest(is.cache.req, req) {
		// 无实质变化：从缓存 DP 直接 finalize，零重算。
		solver, err := NewSolver(is.catalog, is.ledger)
		if err != nil {
			return nil, err
		}
		cachedStats := SolveStats{
			StatesVisited:      is.cache.run.stats.StatesVisited,
			FromPosition:       -1,
			ReusedStates:       is.cache.run.stats.StatesVisited,
			RecomputedStates:   0,
			RecomputedSegments: 0,
		}
		res, err := solver.finalize(req, is.cache.run)
		if err != nil {
			return nil, err
		}
		out.Result = res
		out.Stats = cachedStats
		out.FullStats = cachedStats
		return out, nil
	}

	newSolver, err := NewSolver(newCatalog, is.ledger)
	if err != nil {
		return nil, err
	}

	// 对照：同输入全量重算。
	fullRun, fullErr := newSolver.runDP(req, -1, nil)
	if fullErr != nil {
		// 更正后无解：清空缓存并把错误交给调用方。
		is.cache = nil
		is.catalog = newCatalog
		return nil, fullErr
	}
	fullRes, err := newSolver.finalize(req, fullRun)
	if err != nil {
		return nil, err
	}
	out.FullStats = fullRun.stats

	if kind != ChangePriceOnly || is.cache == nil || !sameRequest(is.cache.req, req) {
		// 结构变更：全量结果即最终结果，缓存替换为全量 DP。
		is.catalog = newCatalog
		is.cache = &cachedRun{req: req, run: fullRun}
		out.Result = fullRes
		out.Stats = fullRun.stats
		out.Recomputed = true
		return out, nil
	}

	// 局部重算：定位最早受影响的起始位置。
	changedIDs := changedPriceIDs(is.catalog, newCatalog)
	cutPos := earliestAffectedPosition(is.cache.run, changedIDs)
	if cutPos < 0 {
		// 变更编号从未出现在缓存路径中：保守地从租期起点全量重算。
		cutPos = req.Start
	}
	incRun, err := newSolver.runDP(req, cutPos, is.cache.run)
	if err != nil {
		is.cache = nil
		is.catalog = newCatalog
		return nil, err
	}
	incRes, err := newSolver.finalize(req, incRun)
	if err != nil {
		return nil, err
	}

	// 双跑核对：局部重算必须与全量重算给出完全相同的方案与费用。
	if !plansEqual(incRes.Plan, fullRes.Plan) || incRes.PayCents != fullRes.PayCents {
		panic("rentalquote: 局部重算与全量重算结果不一致")
	}

	is.catalog = newCatalog
	is.cache = &cachedRun{req: req, run: incRun}
	out.Result = incRes
	out.Stats = incRun.stats
	out.Recomputed = true
	return out, nil
}

func sameRequest(a, b QuoteRequest) bool {
	return a.Start == b.Start && a.Duration == b.Duration && a.CustomerID == b.CustomerID
}

func changedPriceIDs(oldC, newC Catalog) map[string]bool {
	oldPrice := map[string]int{}
	for _, o := range oldC.Offerings {
		oldPrice[o.ID] = o.Cents
	}
	out := map[string]bool{}
	for _, o := range newC.Offerings {
		if oldPrice[o.ID] != o.Cents {
			out[o.ID] = true
		}
	}
	return out
}

// earliestAffectedPosition 返回受价格变更影响的最早分段起始位置；
// 若缓存路径中没有出现变更编号（该编号从未被任何候选路径使用），返回 -1。
func earliestAffectedPosition(run *dpRun, changed map[string]bool) int {
	cut := -1
	for _, st := range run.table {
		if st.parentPos < 0 {
			continue
		}
		if changed[st.lastOff] {
			if cut < 0 || st.lastStart < cut {
				cut = st.lastStart
			}
		}
	}
	return cut
}

func plansEqual(a, b []PlannedSegment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.OfferingID != y.OfferingID || x.Start != y.Start || x.End != y.End ||
			x.Waived != y.Waived || x.CreditEntryID != y.CreditEntryID ||
			x.PayCents != y.PayCents || x.GrossCents != y.GrossCents {
			return false
		}
	}
	return true
}

// SortedOfferingIDs 供外部以确定顺序读取报价编号。
func SortedOfferingIDs(c Catalog) []string {
	ids := make([]string, 0, len(c.Offerings))
	for _, o := range c.Offerings {
		ids = append(ids, o.ID)
	}
	sort.Strings(ids)
	return ids
}
