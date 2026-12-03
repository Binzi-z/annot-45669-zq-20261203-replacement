// Package rentalquote 实现器材租赁的固定版本选价后端：
// 在不可变报价版本与版本化周度次数账之上，求满足全部状态约束的最小应付方案，
// 并提供可独立回放的报价依据、事务化下单与快照核算。
package rentalquote

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// WeekOrigin 是周边界的全局锚点（第 0 周包含第 WeekOrigin 天）。
// 周以连续 7 天整数日编号划分，跨周边界的分段不能用周度次数抵扣。
const WeekOrigin = 0

// 固定编号字典序比较之外使用的常见错误。
var (
	ErrInvalidInput   = errors.New("rentalquote: 输入不合法")
	ErrNoFeasiblePlan = errors.New("rentalquote: 不存在满足约束的分段方案")
	ErrVersionStale   = errors.New("rentalquote: 报价版本或次数账视图已过期，须按新版本重新报价")
	ErrInsufficient   = errors.New("rentalquote: 周度次数余额不足，下单失败")
	ErrUnknownQuote   = errors.New("rentalquote: 未知报价单")
)

// floorDiv 是欧几里得整除，负的日编号也能得到稳定的周序号（向下取整）。
func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// WeekOf 返回某日编号所属的周序号；WeekOf(a)!=WeekOf(b) 即跨周边界。
func WeekOf(day int) int { return floorDiv(day-WeekOrigin, 7) }

// Offering 是固定报价版本中的一个可购分段（固定编号）。
type Offering struct {
	ID        string `json:"id"`
	Group     string `json:"group"`
	Days      int    `json:"days"`  // 分段占用的连续天数
	Cents     int    `json:"cents"` // 固定整数分价格
	ValidFrom int    `json:"validFrom"`
	ValidTo   int    `json:"validTo"` // 套餐有效期闭区间 [ValidFrom, ValidTo]
}

// ValidAt 判断该固定分段能否在 start 日开出（分段占据 [start, start+Days)）。
func (o Offering) ValidAt(start int) bool {
	return start >= o.ValidFrom && start+o.Days <= o.ValidTo+1
}

// Rules 是同组累计次数与跨组搭配的状态约束。
type Rules struct {
	// GroupCap 限制每个组在单个租期方案内最多出现的分段数；缺省视为不限。
	GroupCap map[string]int `json:"groupCap"`
	// Incompatible 中每一对组不得在同一方案内同时出现（内部存为无序键）。
	Incompatible []GroupPair `json:"incompatible"`
}

// GroupPair 表示两个不可搭配的组。
type GroupPair struct {
	A string `json:"a"`
	B string `json:"b"`
}

func (p GroupPair) key() string {
	a, b := p.A, p.B
	if a > b {
		a, b = b, a
	}
	return a + "\x00" + b
}

// Catalog 是一份不可变的固定报价版本。
type Catalog struct {
	Version   int        `json:"version"`
	Offerings []Offering `json:"offerings"`
	Rules     Rules      `json:"rules"`
	Digest    string     `json:"digest"`
}

// LedgerEntry 是客户已确认周度次数账中的一笔；一笔抵扣只能使用一次。
type LedgerEntry struct {
	ID     string `json:"id"`
	Week   int    `json:"week"`   // 可抵扣的周序号
	Count  int    `json:"count"`  // 该笔包含的次数
	Used   int    `json:"used"`   // 已被已确认订单消耗的次数
	Closed bool   `json:"closed"` // 冻结/对账关闭后不可再用
}

// Available 返回该笔剩余可用次数。
func (e LedgerEntry) Available() int { return e.Count - e.Used }

// Ledger 是周度次数账的一个事务视图版本。
type Ledger struct {
	Version int           `json:"version"`
	Entries []LedgerEntry `json:"entries"`
	Digest  string        `json:"digest"`
}

// CreditBalance 汇总某一周仍然可用的次数。
func (l *Ledger) CreditBalance(week int) int {
	total := 0
	for i := range l.Entries {
		e := &l.Entries[i]
		if e.Week == week && !e.Closed {
			total += e.Available()
		}
	}
	return total
}

// QuoteRequest 是一次选价请求；租期为 [Start, Start+Duration) 的连续整数日。
type QuoteRequest struct {
	CustomerID   string `json:"customerId"`
	Start        int    `json:"start"`
	Duration     int    `json:"duration"`
	CatalogVer   int    `json:"catalogVer"`
	LedgerVer    int    `json:"ledgerVer"`
	WeekOriginAt int    `json:"weekOriginAt,omitempty"` // 仅记录在快照中，引擎统一使用 WeekOrigin
}

// PlannedSegment 是方案中的一个开出的固定分段及其抵扣依据。
type PlannedSegment struct {
	OfferingID string `json:"offeringId"`
	Group      string `json:"group"`
	Start      int    `json:"start"`
	End        int    `json:"end"` // 半开区间右端
	Days       int    `json:"days"`
	GrossCents int    `json:"grossCents"`
	Week       int    `json:"week"` // 分段所在周；跨周时为 -1
	// Waived 表示该分段是否由一笔周度次数抵扣；跨周边界分段恒为 false。
	Waived bool `json:"waived"`
	// CreditEntryID 记录实际记账的次数账条目；回放时可逐笔核对。
	CreditEntryID string `json:"creditEntryId,omitempty"`
	PayCents      int    `json:"payCents"`
}

// Trace 是可独立回放的方案依据：携带完整输入快照与逐段决策。
// 仅凭 Trace + 对应 Catalog/Ledger 快照即可在任何进程中重算并核对。
type Trace struct {
	CatalogDigest string          `json:"catalogDigest"`
	LedgerDigest  string          `json:"ledgerDigest"`
	Request       QuoteRequest    `json:"request"`
	Offerings     []Offering      `json:"offerings"`
	Rules         Rules           `json:"rules"`
	Entries       []LedgerEntry   `json:"entries"`
	WeeklyBalance map[int]int     `json:"weeklyBalance"`
	Decisions     []TraceDecision `json:"decisions"`
	Stats         SolveStats      `json:"stats"`
}

// TraceDecision 解释一次状态迁移为何成立。
type TraceDecision struct {
	Position    int    `json:"position"`
	OfferingID  string `json:"offeringId"`
	Group       string `json:"group"`
	Start       int    `json:"start"`
	End         int    `json:"end"`
	ValidityOK  bool   `json:"validityOK"`
	SingleWeek  bool   `json:"singleWeek"`
	Week        int    `json:"week"`
	GrossCents  int    `json:"grossCents"`
	Waived      bool   `json:"waived"`
	CreditEntry string `json:"creditEntry,omitempty"`
	PayCents    int    `json:"payCents"`
	GroupUsed   int    `json:"groupUsed"` // 使用该组后的累计次数
}

// SolveStats 记录一次求解实际访问的状态规模，供回放与增量统计核对。
type SolveStats struct {
	StatesVisited      int `json:"statesVisited"`
	TransitionsTried   int `json:"transitionsTried"`
	TransitionsKept    int `json:"transitionsKept"`
	ReusedStates       int `json:"reusedStates"`       // 增量更正中直接复用的旧状态
	RecomputedStates   int `json:"recomputedStates"`   // 实际重算的状态数
	RecomputedSegments int `json:"recomputedSegments"` // 实际重算覆盖的位置（区段）数
	FromPosition       int `json:"fromPosition"`       // 增量更正起点；-1 表示全量
}

// Quote 是一次报价的完整快照与结论。
type Quote struct {
	Token         string           `json:"token"`
	CustomerID    string           `json:"customerId"`
	CatalogVer    int              `json:"catalogVer"`
	LedgerVer     int              `json:"ledgerVer"`
	CatalogDigest string           `json:"catalogDigest"`
	LedgerDigest  string           `json:"ledgerDigest"`
	Request       QuoteRequest     `json:"request"`
	Plan          []PlannedSegment `json:"plan"`
	GrossCents    int              `json:"grossCents"`
	WaivedCents   int              `json:"waivedCents"`
	PayCents      int              `json:"payCents"`
	SegmentCount  int              `json:"segmentCount"`
	Trace         Trace            `json:"trace"`
}

// CreditConsumption 记录订单对一笔次数账条目的消耗，回滚时按笔恢复。
type CreditConsumption struct {
	EntryID string `json:"entryId"`
	Week    int    `json:"week"`
	Count   int    `json:"count"`
}

// Order 是确认后的订单；内嵌报价时的完整快照，旧订单永远可按原快照核算。
type Order struct {
	ID             string              `json:"id"`
	QuoteToken     string              `json:"quoteToken"`
	CustomerID     string              `json:"customerId"`
	CatalogVer     int                 `json:"catalogVer"`
	LedgerVerAtUse int                 `json:"ledgerVerAtUse"`
	Consumptions   []CreditConsumption `json:"consumptions"`
	// 快照：即使后续规则/次数账被修改，核算仍基于以下内容。
	CatalogSnapshot Catalog `json:"catalogSnapshot"`
	LedgerSnapshot  Ledger  `json:"ledgerSnapshot"`
	Quote           Quote   `json:"quote"`
	PayCents        int     `json:"payCents"`
	Status          string  `json:"status"`
}

// ---- 规范化哈希：版本号即内容指纹，顺序无关字段先排序保证确定性 ----

func canonicalHash(v any) string {
	b, err := json.Marshal(canonical(v))
	if err != nil {
		panic(fmt.Errorf("rentalquote: 规范化哈希失败: %w", err))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// canonical 把带顺序歧义的结构转为按固定键排序的规范化形式。
func canonical(v any) any {
	switch t := v.(type) {
	case Catalog:
		off := make([]Offering, len(t.Offerings))
		copy(off, t.Offerings)
		sort.Slice(off, func(i, j int) bool { return off[i].ID < off[j].ID })
		return struct {
			Version   int        `json:"version"`
			Offerings []Offering `json:"offerings"`
			Rules     Rules      `json:"rules"`
		}{t.Version, off, canonicalRules(t.Rules)}
	case Rules:
		return canonicalRules(t)
	case Ledger:
		es := make([]LedgerEntry, len(t.Entries))
		copy(es, t.Entries)
		sort.Slice(es, func(i, j int) bool { return es[i].ID < es[j].ID })
		return struct {
			Version int           `json:"version"`
			Entries []LedgerEntry `json:"entries"`
		}{t.Version, es}
	default:
		return v
	}
}

func canonicalRules(r Rules) struct {
	GroupCap     map[string]int `json:"groupCap"`
	Incompatible []GroupPair    `json:"incompatible"`
} {
	caps := map[string]int{}
	for k, v := range r.GroupCap {
		caps[k] = v
	}
	pairs := make([]GroupPair, len(r.Incompatible))
	copy(pairs, r.Incompatible)
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].key() < pairs[j].key() })
	return struct {
		GroupCap     map[string]int `json:"groupCap"`
		Incompatible []GroupPair    `json:"incompatible"`
	}{caps, pairs}
}

// DigestCatalog 计算报价版本内容指纹（不含 Version 之外的易变状态）。
func DigestCatalog(c Catalog) string { return canonicalHash(c) }

// DigestLedger 计算次数账视图指纹，Used/Closed 变化会产生新指纹。
func DigestLedger(l Ledger) string { return canonicalHash(l) }

// Validate 对固定报价版本做基本完整性校验。
func (c Catalog) Validate() error {
	if len(c.Offerings) == 0 {
		return fmt.Errorf("%w: 报价版本 %d 没有任何固定分段", ErrInvalidInput, c.Version)
	}
	seen := map[string]bool{}
	for _, o := range c.Offerings {
		if o.ID == "" || seen[o.ID] {
			return fmt.Errorf("%w: 固定编号为空或重复: %q", ErrInvalidInput, o.ID)
		}
		seen[o.ID] = true
		if o.Group == "" {
			return fmt.Errorf("%w: 分段 %s 缺少组", ErrInvalidInput, o.ID)
		}
		if o.Days <= 0 || o.Cents < 0 || o.ValidTo < o.ValidFrom {
			return fmt.Errorf("%w: 分段 %s 数值不合法", ErrInvalidInput, o.ID)
		}
	}
	for _, p := range c.Rules.Incompatible {
		if p.A == "" || p.B == "" || p.A == p.B {
			return fmt.Errorf("%w: 非法的互斥组对 %+v", ErrInvalidInput, p)
		}
	}
	for g, cap := range c.Rules.GroupCap {
		if g == "" || cap <= 0 {
			return fmt.Errorf("%w: 组 %s 的次数上限不合法", ErrInvalidInput, g)
		}
	}
	return nil
}

// Validate 对次数账视图做完整性校验。
func (l Ledger) Validate() error {
	seen := map[string]bool{}
	for _, e := range l.Entries {
		if e.ID == "" || seen[e.ID] {
			return fmt.Errorf("%w: 次数账条目为空或重复: %q", ErrInvalidInput, e.ID)
		}
		seen[e.ID] = true
		if e.Count < 0 || e.Used < 0 || e.Used > e.Count {
			return fmt.Errorf("%w: 条目 %s 次数不合法", ErrInvalidInput, e.ID)
		}
	}
	return nil
}
