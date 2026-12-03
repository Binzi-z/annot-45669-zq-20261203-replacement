package rentalquote

import (
	"math/rand"
	"testing"
)

// TestDiffCatalogKinds 规则更正分类：纯价格、结构变更、无变化。
func TestDiffCatalogKinds(t *testing.T) {
	oldC := testCatalog(1,
		off("A", "G1", 2, 100, 0, 10),
		off("B", "G2", 3, 200, 0, 10),
	)
	priceOnly := testCatalog(2,
		off("A", "G1", 2, 90, 0, 10),
		off("B", "G2", 3, 200, 0, 10),
	)
	if got := DiffCatalog(oldC, priceOnly); got != ChangePriceOnly {
		t.Fatalf("纯价格更正分类 = %v, 期望 ChangePriceOnly", got)
	}
	structural := testCatalog(2,
		off("A", "G1", 2, 90, 0, 10),
		off("B", "G2", 4, 200, 0, 10), // 天数变化
	)
	if got := DiffCatalog(oldC, structural); got != ChangeStructural {
		t.Fatalf("天数变化分类 = %v, 期望 ChangeStructural", got)
	}
	if got := DiffCatalog(oldC, oldC); got != ChangeNone {
		t.Fatalf("相同版本分类 = %v, 期望 ChangeNone", got)
	}
	// 新增固定编号属于结构变更。
	withNew := testCatalog(2,
		off("A", "G1", 2, 100, 0, 10),
		off("B", "G2", 3, 200, 0, 10),
		off("C", "G3", 1, 50, 0, 10),
	)
	if got := DiffCatalog(oldC, withNew); got != ChangeStructural {
		t.Fatalf("新增编号分类 = %v, 期望 ChangeStructural", got)
	}
}

// TestIncrementalPriceCorrection 纯价格更正：局部重算与全量重算结果一致，
// 且复用了切点之前的状态（重算状态数严格小于全量状态数）。
func TestIncrementalPriceCorrection(t *testing.T) {
	// D 仅在第 8 天起有效，改 D 的价格时切点必然落在租期后半段，前缀可复用。
	c := testCatalog(1,
		off("A", "G1", 2, 100, 0, 60),
		off("B", "G2", 3, 150, 0, 60),
		off("C", "G3", 1, 60, 0, 60),
		off("D", "G4", 2, 200, 8, 60),
	)
	l := ledgerWith(credit("w0", 0, 2), credit("w1", 1, 2))
	req := reqOf(0, 12, 1, 1)

	inc := NewIncrementalSolver(c, l)
	base, err := inc.Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}

	// 仅修改 D 的价格（D 最早只能从位置 8 开出）。
	newC := testCatalog(2,
		off("A", "G1", 2, 100, 0, 60),
		off("B", "G2", 3, 150, 0, 60),
		off("C", "G3", 1, 60, 0, 60),
		off("D", "G4", 2, 5, 8, 60),
	)
	out, err := inc.ApplyCorrection(newC, req)
	if err != nil {
		t.Fatalf("ApplyCorrection: %v", err)
	}
	if out.Kind != ChangePriceOnly {
		t.Fatalf("更正类型 = %v, 期望 ChangePriceOnly", out.Kind)
	}
	if out.Stats.ReusedStates <= 0 {
		t.Fatalf("纯价格更正应复用前缀状态，ReusedStates=%d", out.Stats.ReusedStates)
	}
	if out.Stats.FromPosition < 8 {
		t.Fatalf("切点应不早于 D 的最早生效位 8，得到 %d", out.Stats.FromPosition)
	}
	if out.Stats.RecomputedStates >= out.FullStats.StatesVisited {
		t.Fatalf("局部重算状态数 %d 应小于全量 %d",
			out.Stats.RecomputedStates, out.FullStats.StatesVisited)
	}
	if out.Stats.RecomputedSegments >= out.FullStats.RecomputedSegments {
		t.Fatalf("局部重算区段数 %d 应小于全量 %d",
			out.Stats.RecomputedSegments, out.FullStats.RecomputedSegments)
	}
	// 降价后方案费用应不高于原方案。
	if out.Result.PayCents > base.PayCents {
		t.Fatalf("降价后费用 %d 高于原价 %d", out.Result.PayCents, base.PayCents)
	}

	// 若变更编号在位置 0 即可开出，切点退化为租期起点，此时必须等价于全量重算且结果仍正确。
	newC2 := testCatalog(2,
		off("A", "G1", 2, 90, 0, 60),
		off("B", "G2", 3, 150, 0, 60),
		off("C", "G3", 1, 60, 0, 60),
		off("D", "G4", 2, 200, 8, 60),
	)
	out2, err := inc.ApplyCorrection(newC2, req)
	if err != nil {
		t.Fatalf("ApplyCorrection(全量退化): %v", err)
	}
	if out2.Stats.ReusedStates != 0 || out2.Stats.FromPosition != -1 {
		t.Fatalf("切点=起点时应等价全量重算: reused=%d from=%d（from=-1 表示全量）", out2.Stats.ReusedStates, out2.Stats.FromPosition)
	}
	if out2.Result.PayCents != fullSolvePay(t, newC2, l, req) {
		t.Fatalf("全量退化路径与独立求解费用不一致")
	}
}

// TestIncrementalStructuralFallback 结构变更必须全量重算。
func TestIncrementalStructuralFallback(t *testing.T) {
	// 8 天租期：A(2天) 可行；结构变更为 A(4天) 后 A*2 仍可行。
	c := testCatalog(1, off("A", "G1", 2, 100, 0, 60))
	req := reqOf(0, 8, 1, 1)
	inc := NewIncrementalSolver(c, Ledger{})
	if _, err := inc.Solve(req); err != nil {
		t.Fatalf("Solve: %v", err)
	}
	newC := testCatalog(2, off("A", "G1", 4, 100, 0, 60)) // 天数变化
	out, err := inc.ApplyCorrection(newC, req)
	if err != nil {
		t.Fatalf("ApplyCorrection: %v", err)
	}
	if out.Kind != ChangeStructural || out.Stats.ReusedStates != 0 {
		t.Fatalf("结构变更应全量重算: kind=%v reused=%d", out.Kind, out.Stats.ReusedStates)
	}
	if out.Result.PayCents != fullSolvePay(t, newC, Ledger{}, req) {
		t.Fatalf("结构变更后费用与独立求解不一致")
	}
}

// TestLargeInstanceCorrectionStats 在大型实例上统计一次局部规则更正
// 实际重算的区段数与状态数，并核对与全量重算方案一致。
func TestLargeInstanceCorrectionStats(t *testing.T) {
	rng := rand.New(rand.NewSource(424242))
	const nOff = 12
	var offs []Offering
	groups := []string{"G1", "G2", "G3", "G4"}
	for i := 0; i < nOff; i++ {
		id := "O" + itoa(i)
		grp := groups[i%len(groups)]
		days := 1 + rng.Intn(4) // 1..4 天
		cents := 20 + rng.Intn(400)
		// 末两个编号只在租期后半段生效，保证改价切点明确落在中段。
		from := 0
		if i >= nOff-2 {
			from = 30
		}
		offs = append(offs, off(id, grp, days, cents, from, 400))
	}
	c := Catalog{
		Offerings: offs,
		Rules: Rules{
			GroupCap: map[string]int{"G1": 8, "G2": 8, "G3": 8, "G4": 8},
		},
	}
	// 次数额度收紧：每周至多 1 次，保证存在实际付费且改价可能影响最优方案。
	var entries []LedgerEntry
	seq := 0
	for w := 0; w < 12; w++ {
		entries = append(entries, credit("e"+itoa(seq), w, 1))
		seq++
	}
	l := ledgerWith(entries...)
	req := reqOf(0, 60, 1, 1)

	inc := NewIncrementalSolver(c, l)
	base, err := inc.Solve(req)
	if err != nil {
		t.Fatalf("大型实例 Solve: %v", err)
	}
	if base.PayCents <= 0 {
		t.Fatalf("测试前提失效：费用应大于 0，得到 %d", base.PayCents)
	}

	// 仅更正后半段编号 O10 的价格（O10 最早只能从位置 30 开出）。
	newC := Catalog{Offerings: append([]Offering(nil), c.Offerings...), Rules: c.Rules}
	target := nOff - 2
	newC.Offerings[target].Cents = newC.Offerings[target].Cents + 1
	out, err := inc.ApplyCorrection(newC, req)
	if err != nil {
		t.Fatalf("ApplyCorrection: %v", err)
	}
	if out.Kind != ChangePriceOnly {
		t.Fatalf("应为纯价格更正，得到 %v", out.Kind)
	}
	t.Logf("大型实例 (租期=%d天, 固定编号=%d):", req.Duration, nOff)
	t.Logf("  全量重算: 状态=%d 迁移尝试=%d 区段=%d",
		out.FullStats.StatesVisited, out.FullStats.TransitionsTried, out.FullStats.RecomputedSegments)
	t.Logf("  局部更正: 复用状态=%d 重算状态=%d 重算区段=%d 起点位置=%d",
		out.Stats.ReusedStates, out.Stats.RecomputedStates, out.Stats.RecomputedSegments, out.Stats.FromPosition)
	t.Logf("  状态复用率: %.1f%%", 100*float64(out.Stats.ReusedStates)/float64(out.Stats.StatesVisited))
	t.Logf("  原方案费用=%d 更正后费用=%d", base.PayCents, out.Result.PayCents)

	if out.Stats.FromPosition < 30 {
		t.Fatalf("切点应不早于 O10 生效位 30，得到 %d", out.Stats.FromPosition)
	}
	if out.Stats.ReusedStates == 0 {
		t.Fatalf("局部更正未复用任何前缀状态")
	}
	if out.Stats.RecomputedStates >= out.FullStats.StatesVisited {
		t.Fatalf("局部重算状态数 %d 应严格小于全量 %d",
			out.Stats.RecomputedStates, out.FullStats.StatesVisited)
	}
	if out.Stats.RecomputedSegments >= out.FullStats.RecomputedSegments {
		t.Fatalf("局部重算区段数 %d 应严格小于全量 %d",
			out.Stats.RecomputedSegments, out.FullStats.RecomputedSegments)
	}
	// 双跑核对已在 ApplyCorrection 内 panic 保护；这里再显式比对一次。
	if out.Result.PayCents != fullSolvePay(t, newC, l, req) {
		t.Fatalf("局部结果与独立全量求解费用不一致")
	}
}

func fullSolvePay(t *testing.T, c Catalog, l Ledger, req QuoteRequest) int {
	t.Helper()
	s, err := NewSolver(c, l)
	if err != nil {
		t.Fatalf("NewSolver: %v", err)
	}
	res, err := s.Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	return res.PayCents
}

// TestIncrementalOracleParity 多次随机价格更正后，增量结果始终与穷举 oracle 一致。
func TestIncrementalOracleParity(t *testing.T) {
	rng := rand.New(rand.NewSource(777))
	for iter := 0; iter < 60; iter++ {
		c, l, req := randomInstance(rng)
		inc := NewIncrementalSolver(c, l)
		if _, err := inc.Solve(req); err != nil {
			continue // 无解实例跳过
		}
		// 随机挑一个编号改价，保持结构不变。
		newC := Catalog{Offerings: append([]Offering(nil), c.Offerings...), Rules: c.Rules}
		idx := rng.Intn(len(newC.Offerings))
		newC.Offerings[idx].Cents = 1 + rng.Intn(400)
		out, err := inc.ApplyCorrection(newC, req)
		if err != nil {
			// 更正后无解：oracle 也应无解。
			if _, oerr := OracleSolve(newC, l, req); oerr == nil {
				t.Fatalf("迭代 %d: 增量报无解但 oracle 有解", iter)
			}
			continue
		}
		ora, err := OracleSolve(newC, l, req)
		if err != nil {
			t.Fatalf("迭代 %d: oracle 无解但增量有解: %v", iter, err)
		}
		if out.Result.PayCents != ora.PayCents {
			t.Fatalf("迭代 %d: 增量费用 %d != oracle %d", iter, out.Result.PayCents, ora.PayCents)
		}
		assertStrings(t, "迭代 "+itoa(iter), idsOf(out.Result.Plan), ora.SegmentIDs)
	}
}
