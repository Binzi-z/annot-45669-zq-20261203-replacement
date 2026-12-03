package rentalquote

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Reservation 是一次下单事务中对周度次数的预留。
// 预留即占用余额（其他并发确认可见），提交后转为订单，回滚则按笔恢复。
type Reservation struct {
	ID           string              `json:"id"`
	QuoteToken   string              `json:"quoteToken"`
	CustomerID   string              `json:"customerId"`
	Consumptions []CreditConsumption `json:"consumptions"`
	// Reversed 记录每笔消耗对应的旧 Used 值，回滚时原样恢复。
	Reversed  map[string]int `json:"reversed"`
	LedgerVer int            `json:"ledgerVer"` // 预留产生的次数账版本
	Status    string         `json:"status"`    // reserved | committed | rolledback
}

// ReconciliationReport 是用订单内嵌快照重新求解后的核对结论。
type ReconciliationReport struct {
	OK                 bool             `json:"ok"`
	OrderID            string           `json:"orderId"`
	ExpectedPayCents   int              `json:"expectedPayCents"`
	RecomputedPayCents int              `json:"recomputedPayCents"`
	RecomputedPlan     []PlannedSegment `json:"recomputedPlan"`
	Mismatches         []string         `json:"mismatches"`
}

// persistedData 是可选文件持久化的完整状态镜像。
type persistedData struct {
	Catalogs     map[int]Catalog        `json:"catalogs"`
	Ledgers      map[int]Ledger         `json:"ledgers"`
	CatalogHead  int                    `json:"catalogHead"`
	LedgerHead   int                    `json:"ledgerHead"`
	Quotes       map[string]Quote       `json:"quotes"`
	Orders       map[string]Order       `json:"orders"`
	Reservations map[string]Reservation `json:"reservations"`
	Counters     map[string]int         `json:"counters"`
}

// Store 是进程内的版本化存储；互斥锁把报价/确认串行化，
// 使“报价与确认之间规则被改、次数被另单消耗”表现为可检测的版本冲突。
type Store struct {
	mu sync.Mutex

	catalogs map[int]Catalog
	ledgers  map[int]Ledger
	quotes   map[string]*Quote
	orders   map[string]*Order
	reservs  map[string]*Reservation

	catalogHead int
	ledgerHead  int
	counters    map[string]int

	persistPath string
}

// NewStore 创建空存储；persistPath 为空则纯内存。
func NewStore(persistPath string) (*Store, error) {
	s := &Store{
		catalogs: map[int]Catalog{},
		ledgers:  map[int]Ledger{},
		quotes:   map[string]*Quote{},
		orders:   map[string]*Order{},
		reservs:  map[string]*Reservation{},
		counters: map[string]int{},
	}
	if persistPath != "" {
		if err := s.load(persistPath); err != nil {
			return nil, err
		}
		s.persistPath = persistPath
	}
	return s, nil
}

func (s *Store) nextID(kind string) string {
	s.counters[kind]++
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", kind, s.counters[kind])))
	return kind + "-" + hex.EncodeToString(sum[:6])
}

// ---- 报价版本与次数账版本 ----

// PutCatalog 写入一份新的不可变报价版本，版本号自动递增，返回带指纹的副本。
func (s *Store) PutCatalog(c Catalog) (Catalog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := c.Validate(); err != nil {
		return Catalog{}, err
	}
	s.catalogHead++
	c.Version = s.catalogHead
	c.Digest = DigestCatalog(c)
	s.catalogs[c.Version] = c
	if err := s.save(); err != nil {
		return Catalog{}, err
	}
	return c, nil
}

// PutLedger 写入次数账的新事务视图（调用方给出完整条目，含已消耗数），版本号自动递增。
func (s *Store) PutLedger(l Ledger) (Ledger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := l.Validate(); err != nil {
		return Ledger{}, err
	}
	s.ledgerHead++
	l.Version = s.ledgerHead
	l.Digest = DigestLedger(l)
	s.ledgers[l.Version] = l
	if err := s.save(); err != nil {
		return Ledger{}, err
	}
	return l, nil
}

// Catalog 返回指定版本的不可变报价快照。
func (s *Store) Catalog(version int) (Catalog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.catalogs[version]
	if !ok {
		return Catalog{}, fmt.Errorf("%w: 报价版本 %d", ErrVersionStale, version)
	}
	return c, nil
}

// Ledger 返回指定版本的次数账事务视图。
func (s *Store) Ledger(version int) (Ledger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.ledgers[version]
	if !ok {
		return Ledger{}, fmt.Errorf("%w: 次数账版本 %d", ErrVersionStale, version)
	}
	return l, nil
}

// Heads 返回当前最新版本号。
func (s *Store) Heads() (catalogVer, ledgerVer int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.catalogHead, s.ledgerHead
}

// ---- 报价 ----

// CreateQuote 绑定报价版本与次数账视图求解；报价单内嵌完整快照，可独立回放。
func (s *Store) CreateQuote(req QuoteRequest) (*Quote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.catalogs[req.CatalogVer]
	if !ok {
		return nil, fmt.Errorf("%w: 报价版本 %d 不存在", ErrVersionStale, req.CatalogVer)
	}
	l, ok := s.ledgers[req.LedgerVer]
	if !ok {
		return nil, fmt.Errorf("%w: 次数账版本 %d 不存在", ErrVersionStale, req.LedgerVer)
	}
	solver, err := NewSolver(c, l)
	if err != nil {
		return nil, err
	}
	res, err := solver.Solve(req)
	if err != nil {
		return nil, err
	}
	token := s.nextID("quote")
	q := &Quote{
		Token:         token,
		CustomerID:    req.CustomerID,
		CatalogVer:    c.Version,
		LedgerVer:     l.Version,
		CatalogDigest: c.Digest,
		LedgerDigest:  l.Digest,
		Request:       req,
		Plan:          res.Plan,
		GrossCents:    res.GrossCents,
		WaivedCents:   res.WaivedCents,
		PayCents:      res.PayCents,
		SegmentCount:  len(res.Plan),
		Trace:         res.Trace,
	}
	s.quotes[token] = q
	if err := s.save(); err != nil {
		return nil, err
	}
	return cloneQuote(q), nil
}

// Quote 读取不可变报价单。
func (s *Store) Quote(token string) (*Quote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.quotes[token]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownQuote, token)
	}
	return cloneQuote(q), nil
}

// ReplayQuote 仅凭报价单内嵌快照重新求解并逐项核对，给出可独立回放的依据。
func (s *Store) ReplayQuote(token string) (*Quote, *SolveResult, error) {
	s.mu.Lock()
	q, ok := s.quotes[token]
	s.mu.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", ErrUnknownQuote, token)
	}
	c := Catalog{Version: q.CatalogVer, Offerings: q.Trace.Offerings, Rules: q.Trace.Rules, Digest: q.CatalogDigest}
	l := Ledger{Version: q.LedgerVer, Entries: q.Trace.Entries, Digest: q.LedgerDigest}
	if DigestCatalog(c) != q.CatalogDigest || DigestLedger(l) != q.LedgerDigest {
		return nil, nil, fmt.Errorf("rentalquote: 回放快照指纹不匹配，报价单已损坏")
	}
	solver, err := NewSolver(c, l)
	if err != nil {
		return nil, nil, err
	}
	res, err := solver.Solve(q.Request)
	if err != nil {
		return nil, nil, err
	}
	if res.PayCents != q.PayCents || !plansEqual(res.Plan, q.Plan) {
		return nil, res, fmt.Errorf("rentalquote: 回放结果与报价单不一致")
	}
	return cloneQuote(q), res, nil
}

// ---- 确认下单（预留 -> 提交/回滚）----

// planConsumptions 从报价方案中按条目汇总抵扣消耗。
func planConsumptions(plan []PlannedSegment) ([]CreditConsumption, error) {
	byEntry := map[string]*CreditConsumption{}
	var order []string
	for _, p := range plan {
		if !p.Waived {
			continue
		}
		if p.CreditEntryID == "" {
			return nil, fmt.Errorf("rentalquote: 分段 %s 标记抵扣但缺少记账条目", p.OfferingID)
		}
		c, ok := byEntry[p.CreditEntryID]
		if !ok {
			c = &CreditConsumption{EntryID: p.CreditEntryID, Week: p.Week}
			byEntry[p.CreditEntryID] = c
			order = append(order, p.CreditEntryID)
		}
		c.Count++
	}
	sort.Strings(order)
	out := make([]CreditConsumption, 0, len(order))
	for _, id := range order {
		out = append(out, *byEntry[id])
	}
	return out, nil
}

// Reserve 为报价单预留周度次数：校验版本视图未过期，随后在新次数账版本上占用余额。
// 任一校验失败则不产生任何变更（失败即回滚语义）。
func (s *Store) Reserve(quoteToken string) (*Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	q, ok := s.quotes[quoteToken]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownQuote, quoteToken)
	}
	// 确认必须绑定报价时的版本视图：规则被改或次数账被另单消耗都会在此暴露。
	if s.catalogHead != q.CatalogVer {
		return nil, fmt.Errorf("%w: 报价 %s 绑定报价版本 %d，当前为 %d", ErrVersionStale, quoteToken, q.CatalogVer, s.catalogHead)
	}
	if s.ledgerHead != q.LedgerVer {
		return nil, fmt.Errorf("%w: 报价 %s 绑定次数账版本 %d，当前为 %d", ErrVersionStale, quoteToken, q.LedgerVer, s.ledgerHead)
	}
	cons, err := planConsumptions(q.Plan)
	if err != nil {
		return nil, err
	}

	cur := s.ledgers[s.ledgerHead]
	next := Ledger{Version: cur.Version, Entries: append([]LedgerEntry(nil), cur.Entries...)}
	idx := map[string]int{}
	for i := range next.Entries {
		idx[next.Entries[i].ID] = i
	}
	reversed := map[string]int{}
	// 先全部校验再落账，保证失败时零变更。
	for _, c := range cons {
		i, ok := idx[c.EntryID]
		if !ok {
			return nil, fmt.Errorf("%w: 次数账条目 %s 已不存在", ErrInsufficient, c.EntryID)
		}
		e := &next.Entries[i]
		if e.Closed {
			return nil, fmt.Errorf("%w: 条目 %s 已冻结", ErrInsufficient, e.ID)
		}
		if e.Available() < c.Count {
			return nil, fmt.Errorf("%w: 条目 %s 需要 %d 次，剩余 %d 次", ErrInsufficient, e.ID, c.Count, e.Available())
		}
		reversed[e.ID] = e.Used
	}
	for _, c := range cons {
		e := &next.Entries[idx[c.EntryID]]
		e.Used += c.Count
	}
	s.ledgerHead++
	next.Version = s.ledgerHead
	next.Digest = DigestLedger(next)
	s.ledgers[next.Version] = next

	r := &Reservation{
		ID:           s.nextID("resv"),
		QuoteToken:   quoteToken,
		CustomerID:   q.CustomerID,
		Consumptions: cons,
		Reversed:     reversed,
		LedgerVer:    next.Version,
		Status:       "reserved",
	}
	s.reservs[r.ID] = r
	if err := s.save(); err != nil {
		return nil, err
	}
	cloned := *r
	return &cloned, nil
}

// Commit 提交预留，生成内嵌完整快照的订单。
func (s *Store) Commit(reservationID string) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	r, ok := s.reservs[reservationID]
	if !ok {
		return nil, fmt.Errorf("rentalquote: 未知预留 %s", reservationID)
	}
	if r.Status != "reserved" {
		return nil, fmt.Errorf("rentalquote: 预留 %s 状态为 %s，不可提交", reservationID, r.Status)
	}
	q := s.quotes[r.QuoteToken]
	order := &Order{
		ID:              s.nextID("ord"),
		QuoteToken:      q.Token,
		CustomerID:      q.CustomerID,
		CatalogVer:      q.CatalogVer,
		LedgerVerAtUse:  r.LedgerVer,
		Consumptions:    append([]CreditConsumption(nil), r.Consumptions...),
		CatalogSnapshot: s.catalogs[q.CatalogVer],
		LedgerSnapshot:  s.ledgers[q.LedgerVer],
		Quote:           *cloneQuote(q),
		PayCents:        q.PayCents,
		Status:          "confirmed",
	}
	r.Status = "committed"
	s.orders[order.ID] = order
	if err := s.save(); err != nil {
		return nil, err
	}
	return cloneOrder(order), nil
}

// Rollback 回滚预留：按笔恢复次数账并产生新版本，预留标记为已回滚。
func (s *Store) Rollback(reservationID string) (Ledger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	r, ok := s.reservs[reservationID]
	if !ok {
		return Ledger{}, fmt.Errorf("rentalquote: 未知预留 %s", reservationID)
	}
	if r.Status != "reserved" {
		return Ledger{}, fmt.Errorf("rentalquote: 预留 %s 状态为 %s，不可回滚", reservationID, r.Status)
	}
	cur := s.ledgers[s.ledgerHead]
	next := Ledger{Version: cur.Version, Entries: append([]LedgerEntry(nil), cur.Entries...)}
	idx := map[string]int{}
	for i := range next.Entries {
		idx[next.Entries[i].ID] = i
	}
	for _, c := range r.Consumptions {
		e := &next.Entries[idx[c.EntryID]]
		e.Used -= c.Count
		if e.Used < 0 {
			e.Used = 0
		}
	}
	s.ledgerHead++
	next.Version = s.ledgerHead
	next.Digest = DigestLedger(next)
	s.ledgers[next.Version] = next
	r.Status = "rolledback"
	if err := s.save(); err != nil {
		return Ledger{}, err
	}
	return next, nil
}

// Confirm 是预留+提交的一步式事务；任何中间失败都保证次数账无残留占用。
func (s *Store) Confirm(quoteToken string) (*Order, error) {
	r, err := s.Reserve(quoteToken)
	if err != nil {
		return nil, err
	}
	o, err := s.Commit(r.ID)
	if err != nil {
		// 提交失败：立即释放已预留次数。
		if _, rbErr := s.Rollback(r.ID); rbErr != nil {
			return nil, fmt.Errorf("rentalquote: 提交失败且回滚失败: %v / %v", err, rbErr)
		}
		return nil, err
	}
	return o, nil
}

// Order 读取订单。
func (s *Store) Order(id string) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[id]
	if !ok {
		return nil, fmt.Errorf("rentalquote: 未知订单 %s", id)
	}
	return cloneOrder(o), nil
}

// ReconcileOrder 用订单内嵌的原快照重新求解并核对，旧订单始终可如此核算。
func (s *Store) ReconcileOrder(id string) (*ReconciliationReport, error) {
	s.mu.Lock()
	o, ok := s.orders[id]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("rentalquote: 未知订单 %s", id)
	}
	solver, err := NewSolver(o.CatalogSnapshot, o.LedgerSnapshot)
	if err != nil {
		return nil, err
	}
	res, err := solver.Solve(o.Quote.Request)
	if err != nil {
		return nil, err
	}
	rep := &ReconciliationReport{
		OrderID:            id,
		ExpectedPayCents:   o.PayCents,
		RecomputedPayCents: res.PayCents,
		RecomputedPlan:     res.Plan,
	}
	if res.PayCents != o.PayCents {
		rep.Mismatches = append(rep.Mismatches, fmt.Sprintf("应付不一致: 订单 %d vs 重算 %d", o.PayCents, res.PayCents))
	}
	if !plansEqual(res.Plan, o.Quote.Plan) {
		rep.Mismatches = append(rep.Mismatches, "分段方案或抵扣明细与原快照不一致")
	}
	rep.OK = len(rep.Mismatches) == 0
	return rep, nil
}

// ---- 快照辅助 ----

func cloneQuote(q *Quote) *Quote {
	b, _ := json.Marshal(q)
	var c Quote
	_ = json.Unmarshal(b, &c)
	return &c
}

func cloneOrder(o *Order) *Order {
	b, _ := json.Marshal(o)
	var c Order
	_ = json.Unmarshal(b, &c)
	return &c
}

// ---- 可选文件持久化（崩溃后仍能回放/核算）----

func (s *Store) save() error {
	if s.persistPath == "" {
		return nil
	}
	data := persistedData{
		Catalogs:     s.catalogs,
		Ledgers:      s.ledgers,
		CatalogHead:  s.catalogHead,
		LedgerHead:   s.ledgerHead,
		Quotes:       map[string]Quote{},
		Orders:       map[string]Order{},
		Reservations: map[string]Reservation{},
		Counters:     s.counters,
	}
	for k, v := range s.quotes {
		data.Quotes[k] = *v
	}
	for k, v := range s.orders {
		data.Orders[k] = *v
	}
	for k, v := range s.reservs {
		data.Reservations[k] = *v
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.persistPath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(s.persistPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.persistPath)
}

func (s *Store) load(path string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var data persistedData
	if err := json.Unmarshal(b, &data); err != nil {
		return err
	}
	s.catalogs = data.Catalogs
	s.ledgers = data.Ledgers
	s.catalogHead = data.CatalogHead
	s.ledgerHead = data.LedgerHead
	s.counters = data.Counters
	if s.catalogs == nil {
		s.catalogs = map[int]Catalog{}
	}
	if s.ledgers == nil {
		s.ledgers = map[int]Ledger{}
	}
	if s.counters == nil {
		s.counters = map[string]int{}
	}
	s.quotes = map[string]*Quote{}
	for k, v := range data.Quotes {
		q := v
		s.quotes[k] = &q
	}
	s.orders = map[string]*Order{}
	for k, v := range data.Orders {
		o := v
		s.orders[k] = &o
	}
	s.reservs = map[string]*Reservation{}
	for k, v := range data.Reservations {
		r := v
		s.reservs[k] = &r
	}
	return nil
}
