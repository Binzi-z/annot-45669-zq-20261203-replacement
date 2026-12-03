package rentalquote

import (
	"math/rand"
	"testing"
)

// helpers: 构造小实例的公共工具，供多个测试复用。

func testCatalog(version int, offs ...Offering) Catalog {
	return Catalog{Version: version, Offerings: offs}
}

func off(id, group string, days, cents, from, to int) Offering {
	return Offering{ID: id, Group: group, Days: days, Cents: cents, ValidFrom: from, ValidTo: to}
}

func ledgerWith(entries ...LedgerEntry) Ledger {
	return Ledger{Entries: entries}
}

func credit(id string, week, count int) LedgerEntry {
	return LedgerEntry{ID: id, Week: week, Count: count}
}

func reqOf(start, duration int, cVer, lVer int) QuoteRequest {
	return QuoteRequest{CustomerID: "c1", Start: start, Duration: duration, CatalogVer: cVer, LedgerVer: lVer}
}

// mustSolver 构造求解器，测试中输入均为合法数据，失败即终止。
func mustSolver(t *testing.T, c Catalog, l Ledger) *Solver {
	t.Helper()
	s, err := NewSolver(c, l)
	if err != nil {
		t.Fatalf("NewSolver: %v", err)
	}
	return s
}

// idsOf 提取方案的固定编号序列。
func idsOf(plan []PlannedSegment) []string {
	out := make([]string, len(plan))
	for i, p := range plan {
		out[i] = p.OfferingID
	}
	return out
}

func assertInt(t *testing.T, name string, got, want int) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %d, 期望 %d", name, got, want)
	}
}

func assertStrings(t *testing.T, name string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s 长度 = %d, 期望 %d（实际 %v）", name, len(got), len(want), got)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s[%d] = %q, 期望 %q（实际 %v）", name, i, got[i], want[i], got)
		}
	}
}

// ---- 随机小实例生成：用于引擎 vs 穷举 oracle 的批量对照 ----

// randomInstance 在受限空间内生成随机实例，保证穷举规模可控（租期 <= 8、编号 <= 5）。
func randomInstance(rng *rand.Rand) (Catalog, Ledger, QuoteRequest) {
	nOff := 2 + rng.Intn(4) // 2..5 个固定编号
	groups := []string{"G1", "G2", "G3"}
	var offs []Offering
	ids := []string{}
	for i := 0; i < nOff; i++ {
		id := string(rune('A' + i))
		ids = append(ids, id)
		days := 1 + rng.Intn(3) // 1..3 天
		cents := 10 + rng.Intn(300)
		from := -2 + rng.Intn(3)
		to := 20 + rng.Intn(10)
		grp := groups[rng.Intn(len(groups))]
		offs = append(offs, off(id, grp, days, cents, from, to))
	}
	c := Catalog{Offerings: offs}

	// 随机同组上限。
	if rng.Intn(2) == 0 {
		c.Rules.GroupCap = map[string]int{}
		for _, g := range groups {
			if rng.Intn(2) == 0 {
				c.Rules.GroupCap[g] = 1 + rng.Intn(2)
			}
		}
	}
	// 随机互斥对。
	if rng.Intn(2) == 0 {
		a, b := groups[rng.Intn(3)], groups[rng.Intn(3)]
		if a != b {
			c.Rules.Incompatible = []GroupPair{{A: a, B: b}}
		}
	}

	// 随机次数账：覆盖第 0~2 周，每周 0..2 次。
	var entries []LedgerEntry
	seq := 0
	for w := 0; w <= 2; w++ {
		k := rng.Intn(3)
		for j := 0; j < k; j++ {
			entries = append(entries, credit(
				"e"+itoa(seq), w, 1+rng.Intn(2),
			))
			seq++
		}
	}
	start := rng.Intn(4) // 0..3，覆盖周边界
	duration := 2 + rng.Intn(7)
	return c, ledgerWith(entries...), reqOf(start, duration, 1, 1)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
