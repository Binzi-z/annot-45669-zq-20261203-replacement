package rentalquote

import (
	"errors"
	"math/rand"
	"testing"
)

// TestSampleScenario 核对 task/sample.json：7 天租期、A=2天127分、B=3天201分、
// 第 0 周 1 次抵扣。引擎与穷举 oracle 互相印证费用与编号序列。
func TestSampleScenario(t *testing.T) {
	c := testCatalog(1,
		off("A", "A", 2, 127, 0, 20),
		off("B", "B", 3, 201, 0, 20),
	)
	l := ledgerWith(credit("w1", WeekOf(3), 1))
	req := reqOf(3, 7, 1, 1)

	res, err := mustSolver(t, c, l).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	ora, err := OracleSolve(c, l, req)
	if err != nil {
		t.Fatalf("OracleSolve: %v", err)
	}
	if res.PayCents != ora.PayCents {
		t.Fatalf("引擎应付 %d != 穷举应付 %d", res.PayCents, ora.PayCents)
	}
	assertStrings(t, "固定编号序列", idsOf(res.Plan), ora.SegmentIDs)
	// 恰好一笔分段被抵扣，且抵扣落在 w1 上。
	waived := 0
	for _, p := range res.Plan {
		if p.Waived {
			waived++
			if p.CreditEntryID != "w1" {
				t.Fatalf("抵扣条目 = %q, 期望 w1", p.CreditEntryID)
			}
		}
	}
	if waived != 1 {
		t.Fatalf("抵扣分段数 = %d, 期望 1", waived)
	}
	if res.WaivedCents <= 0 || res.GrossCents-res.WaivedCents != res.PayCents {
		t.Fatalf("费用勾稽错误: gross=%d waived=%d pay=%d", res.GrossCents, res.WaivedCents, res.PayCents)
	}
}

// TestIncompatibleOverlap 交叠搭配限制：互斥组不得同时出现。
func TestIncompatibleOverlap(t *testing.T) {
	// 4 天租期：X(组P,2天) 与 Y(组Q,2天) 互斥；Z(组P,4天) 可独立覆盖。
	c := Catalog{
		Offerings: []Offering{
			off("X", "P", 2, 100, 0, 10),
			off("Y", "Q", 2, 10, 0, 10),
			off("Z", "P", 4, 1000, 0, 10),
		},
		Rules: Rules{
			Incompatible: []GroupPair{{A: "P", B: "Q"}},
			GroupCap:     map[string]int{"Q": 1},
		},
	}
	l := Ledger{}
	req := reqOf(0, 4, 1, 1)

	// Q 同组上限 1 => Y+Y 被禁；互斥 => 不能与 X 混用；只能在 X+X 与 Z 间选，X+X=200 更便宜。
	res, err := mustSolver(t, c, l).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	assertStrings(t, "互斥+同组上限后的方案", idsOf(res.Plan), []string{"X", "X"})
	assertInt(t, "应付", res.PayCents, 200)

	// 再把 P 上限也设为 1 => X+X 不可行，只剩 Z。
	c.Rules.GroupCap["P"] = 1
	res, err = mustSolver(t, c, l).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	assertStrings(t, "双组上限后的方案", idsOf(res.Plan), []string{"Z"})

	// 穷举对照。
	ora, err := OracleSolve(c, l, req)
	if err != nil {
		t.Fatalf("OracleSolve: %v", err)
	}
	if ora.PayCents != res.PayCents {
		t.Fatalf("互斥场景引擎 %d != 穷举 %d", res.PayCents, ora.PayCents)
	}
}

// TestGroupCap 同组累计次数：超出上限的路径必须被剪枝。
func TestGroupCap(t *testing.T) {
	c := Catalog{
		Offerings: []Offering{
			off("A", "G", 1, 10, 0, 10),
			off("B", "G", 2, 15, 0, 10),
		},
		Rules: Rules{GroupCap: map[string]int{"G": 2}},
	}
	req := reqOf(0, 4, 1, 1)
	res, err := mustSolver(t, c, Ledger{}).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	// 上限 2 段：可行组合为 B+B（2 段，30 分）；A*4 需 4 段被禁。
	if len(res.Plan) != 2 {
		t.Fatalf("分段数 = %d, 期望 2: %v", len(res.Plan), idsOf(res.Plan))
	}
	assertInt(t, "应付", res.PayCents, 30)
}

// TestValidityWindow 套餐有效期：超出窗口的分段不可开出，衔接必须连续。
func TestValidityWindow(t *testing.T) {
	// A 仅在第 0~1 天有效（2 天段只能 start=0）；B 全窗口有效。
	c := testCatalog(1,
		off("A", "A", 2, 5, 0, 1),
		off("B", "B", 2, 100, 0, 10),
	)
	req := reqOf(0, 6, 1, 1)
	res, err := mustSolver(t, c, Ledger{}).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	// 唯一可行：A(0-2) + B + B；A 不可能出现在后续位置。
	assertStrings(t, "有效期约束方案", idsOf(res.Plan), []string{"A", "B", "B"})
	assertInt(t, "应付", res.PayCents, 205)

	// 窗口完全不覆盖租期 => 无解。
	c2 := testCatalog(1, off("A", "A", 2, 5, 10, 12))
	_, err = mustSolver(t, c2, Ledger{}).Solve(req)
	if !errors.Is(err, ErrNoFeasiblePlan) {
		t.Fatalf("期望 ErrNoFeasiblePlan，得到 %v", err)
	}
}

// TestCrossWeekBoundary 跨周边界：跨周分段 Week=-1 且不可抵扣。
func TestCrossWeekBoundary(t *testing.T) {
	// WeekOrigin=0：第 0 周为 [0,7)。start=5 的 3 天段 [5,8) 跨周。
	c := testCatalog(1, off("A", "A", 3, 100, 0, 20))
	// 第 0 周和第 1 周各给 2 次。
	l := ledgerWith(credit("w0", 0, 2), credit("w1", 1, 2))
	req := reqOf(5, 3, 1, 1)
	res, err := mustSolver(t, c, l).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if len(res.Plan) != 1 || res.Plan[0].Week != -1 || res.Plan[0].Waived {
		t.Fatalf("跨周分段应不可抵扣: %+v", res.Plan)
	}
	assertInt(t, "跨周应付", res.PayCents, 100)

	// 同一实例改为 start=4,duration=3：[4,7) 末日为第 6 天，仍落在第 0 周，可抵扣。
	req2 := reqOf(4, 3, 1, 1)
	res2, err := mustSolver(t, c, l).Solve(req2)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if !res2.Plan[0].Waived || res2.Plan[0].Week != 0 {
		t.Fatalf("单周分段应可抵扣: %+v", res2.Plan[0])
	}
	assertInt(t, "单周抵扣应付", res2.PayCents, 0)
}

// TestInsufficientCredits 额度不足：抵扣数受每周余额约束，超额部分正常付费。
func TestInsufficientCredits(t *testing.T) {
	c := testCatalog(1, off("A", "A", 1, 50, 0, 20))
	// 第 0 周只有 1 次，租期 5 天全在第 0 周 => 恰好 1 段免费，4 段付费。
	l := ledgerWith(credit("w0", 0, 1))
	req := reqOf(0, 5, 1, 1)
	res, err := mustSolver(t, c, l).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	waived, pay := 0, 0
	for _, p := range res.Plan {
		if p.Waived {
			waived++
		}
		pay += p.PayCents
	}
	if waived != 1 {
		t.Fatalf("抵扣数 = %d, 期望 1", waived)
	}
	assertInt(t, "应付", pay, 200)

	// 多笔条目：同周余额聚合，且每笔最多用自身次数。
	l2 := ledgerWith(credit("a", 0, 1), credit("b", 0, 1))
	res2, err := mustSolver(t, c, l2).Solve(req)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	used := map[string]int{}
	for _, p := range res2.Plan {
		if p.Waived {
			used[p.CreditEntryID]++
		}
	}
	if used["a"] != 1 || used["b"] != 1 {
		t.Fatalf("条目级抵扣分配错误: %v", used)
	}
}

// TestTieBreaking 相同费用的次级排序：分段数少优先，再按固定编号字典序。
func TestTieBreaking(t *testing.T) {
	// 4 天：A(2天,100) 与 B(2天,100) 同价；A+A、A+B、B+B、C(4天,200) 费用均为 200。
	// 分段数最少 => C（1 段）应胜出。
	c := testCatalog(1,
		off("A", "A", 2, 100, 0, 10),
		off("B", "B", 2, 100, 0, 10),
		off("C", "C", 4, 200, 0, 10),
	)
	res, err := mustSolver(t, c, Ledger{}).Solve(reqOf(0, 4, 1, 1))
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	assertStrings(t, "最少分段优先", idsOf(res.Plan), []string{"C"})

	// 去掉 C：A+A 与 B+B 等长等价，字典序 => A+A。
	c2 := testCatalog(1,
		off("B", "B", 2, 100, 0, 10),
		off("A", "A", 2, 100, 0, 10),
	)
	res2, err := mustSolver(t, c2, Ledger{}).Solve(reqOf(0, 4, 1, 1))
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	assertStrings(t, "固定编号字典序", idsOf(res2.Plan), []string{"A", "A"})
}

// TestExhaustiveAgainstOracle 随机小实例批量对照：引擎与穷举 oracle 的费用与编号序列必须一致。
func TestExhaustiveAgainstOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(20261204))
	feasible, compared := 0, 0
	for i := 0; i < 400; i++ {
		c, l, req := randomInstance(rng)
		res, err1 := mustSolver(t, c, l).Solve(req)
		ora, err2 := OracleSolve(c, l, req)
		if (err1 != nil) != (err2 != nil) {
			t.Fatalf("实例 %d 可行性分歧: engine=%v oracle=%v\ncatalog=%+v", i, err1, err2, c)
		}
		if err1 != nil {
			continue
		}
		feasible++
		if res.PayCents != ora.PayCents {
			t.Fatalf("实例 %d 费用分歧: engine=%d oracle=%d\ncatalog=%+v\nplan=%v",
				i, res.PayCents, ora.PayCents, c, idsOf(res.Plan))
		}
		assertStrings(t, "实例 "+itoa(i)+" 编号序列", idsOf(res.Plan), ora.SegmentIDs)
		// 抵扣笔数受每周余额约束。
		weekWaive := map[int]int{}
		for _, p := range res.Plan {
			if p.Waived {
				weekWaive[p.Week]++
			}
		}
		bal := map[int]int{}
		for _, e := range l.Entries {
			bal[e.Week] += e.Available()
		}
		for w, n := range weekWaive {
			if n > bal[w] {
				t.Fatalf("实例 %d 第 %d 周抵扣 %d 超过余额 %d", i, w, n, bal[w])
			}
		}
		compared++
	}
	t.Logf("随机对照: 400 个实例, %d 个可行实例全部一致", feasible)
	if compared < 50 {
		t.Fatalf("可行实例过少（%d），随机生成器需调整", compared)
	}
}
