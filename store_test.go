package rentalquote

import (
	"errors"
	"path/filepath"
	"testing"
)

// buildStoreFixture 构造一组常用版本：两个固定分段 + 第 0 周 1 次抵扣。
func buildStoreFixture(t *testing.T) *Store {
	t.Helper()
	st, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cat, err := st.PutCatalog(testCatalog(0,
		off("A", "A", 2, 127, 0, 30),
		off("B", "B", 3, 201, 0, 30),
	))
	if err != nil {
		t.Fatalf("PutCatalog: %v", err)
	}
	_, err = st.PutLedger(ledgerWith(credit("w1", 0, 1)))
	if err != nil {
		t.Fatalf("PutLedger: %v", err)
	}
	_ = cat
	return st
}

// TestStoreConfirmHappyPath 正常报价 -> 确认：订单内嵌双版本快照，费用与报价一致。
func TestStoreConfirmHappyPath(t *testing.T) {
	st := buildStoreFixture(t)
	q, err := st.CreateQuote(reqOf(3, 7, 1, 1))
	if err != nil {
		t.Fatalf("CreateQuote: %v", err)
	}
	if q.CatalogDigest == "" || q.LedgerDigest == "" {
		t.Fatalf("报价缺少版本指纹: %+v", q)
	}
	order, err := st.Confirm(q.Token)
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if order.PayCents != q.PayCents || order.CatalogVer != 1 || order.LedgerVerAtUse != 2 {
		t.Fatalf("订单与报价不一致: order=%+v quote=%+v", order, q)
	}
	// 确认后次数账产生新版本，抵扣被实际记账。
	headC, headL := st.Heads()
	if headC != 1 || headL != 2 {
		t.Fatalf("版本头错误: catalog=%d ledger=%d", headC, headL)
	}
	led, _ := st.Ledger(2)
	if led.Entries[0].Used != 1 {
		t.Fatalf("抵扣未记账: %+v", led.Entries[0])
	}

	// 用订单内嵌快照核算：即使后续再改规则，旧订单仍可核对。
	rep, err := st.ReconcileOrder(order.ID)
	if err != nil {
		t.Fatalf("ReconcileOrder: %v", err)
	}
	if !rep.OK {
		t.Fatalf("核算不一致: %v", rep.Mismatches)
	}

	// 独立回放报价单：仅凭内嵌快照重算得到相同结果。
	_, replay, err := st.ReplayQuote(q.Token)
	if err != nil {
		t.Fatalf("ReplayQuote: %v", err)
	}
	if replay.PayCents != q.PayCents {
		t.Fatalf("回放费用 %d != 报价费用 %d", replay.PayCents, q.PayCents)
	}
}

// TestStoreVersionConflictOnCatalogChange 报价后规则被修改：确认必须检测到报价版本过期。
func TestStoreVersionConflictOnCatalogChange(t *testing.T) {
	st := buildStoreFixture(t)
	q, err := st.CreateQuote(reqOf(3, 7, 1, 1))
	if err != nil {
		t.Fatalf("CreateQuote: %v", err)
	}
	// 发布新报价版本（改价）。
	newCat := testCatalog(0,
		off("A", "A", 2, 999, 0, 30),
		off("B", "B", 3, 999, 0, 30),
	)
	if _, err := st.PutCatalog(newCat); err != nil {
		t.Fatalf("PutCatalog: %v", err)
	}
	_, err = st.Confirm(q.Token)
	if !errors.Is(err, ErrVersionStale) {
		t.Fatalf("期望 ErrVersionStale，得到 %v", err)
	}

	// 按新版本重新报价后可以确认。
	q2, err := st.CreateQuote(reqOf(3, 7, 2, 1))
	if err != nil {
		t.Fatalf("CreateQuote v2: %v", err)
	}
	if _, err := st.Confirm(q2.Token); err != nil {
		t.Fatalf("重新报价后确认失败: %v", err)
	}
}

// TestStoreVersionConflictOnCompetingConsume 另单消耗周度次数后，旧报价确认失败。
func TestStoreCompetingConsume(t *testing.T) {
	st := buildStoreFixture(t)
	q1, err := st.CreateQuote(reqOf(3, 7, 1, 1))
	if err != nil {
		t.Fatalf("CreateQuote: %v", err)
	}
	// 竞争事务：把唯一 1 次抵扣用掉，产生 ledger v2。
	cur, _ := st.Ledger(1)
	cur.Entries[0].Used = 1
	if _, err := st.PutLedger(cur); err != nil {
		t.Fatalf("PutLedger: %v", err)
	}
	_, err = st.Confirm(q1.Token)
	if !errors.Is(err, ErrVersionStale) {
		t.Fatalf("竞争消耗后期望 ErrVersionStale，得到 %v", err)
	}
}

// TestStoreInsufficientCreditsRollback 额度不足时预留失败、零变更；显式回滚恢复次数。
func TestStoreInsufficientCreditsRollback(t *testing.T) {
	st := buildStoreFixture(t)
	// 构造一个会用满抵扣的报价（多次单周分段，余额仅 1）。
	cat, _ := st.PutCatalog(testCatalog(0, off("D", "D", 1, 40, 0, 30)))
	led, _ := st.PutLedger(ledgerWith(credit("w0", 0, 1)))
	req := reqOf(0, 4, cat.Version, led.Version)
	q, err := st.CreateQuote(req)
	if err != nil {
		t.Fatalf("CreateQuote: %v", err)
	}
	// 先确认一次，占用唯一抵扣。
	if _, err := st.Confirm(q.Token); err != nil {
		t.Fatalf("首次 Confirm: %v", err)
	}
	_, headL := st.Heads()

	// 第二次报价绑定的是旧 ledger 视图，确认直接版本冲突。
	q2, err := st.CreateQuote(req)
	if err != nil {
		t.Fatalf("CreateQuote 2: %v", err)
	}
	_, err = st.Confirm(q2.Token)
	if !errors.Is(err, ErrVersionStale) {
		t.Fatalf("期望版本冲突，得到 %v", err)
	}

	// 显式预留/回滚路径：余额为 0 时预留应失败且不产生新版本。
	_, err = st.Reserve(q2.Token)
	if err == nil {
		t.Fatalf("余额不足时 Reserve 应失败")
	}
	if !errors.Is(err, ErrVersionStale) && !errors.Is(err, ErrInsufficient) {
		t.Fatalf("期望版本冲突或额度不足，得到 %v", err)
	}
	if _, after := st.Heads(); after != headL {
		t.Fatalf("失败事务产生了新版本: before=%d after=%d", headL, after)
	}

	// 正常预留后回滚：2 天租期含 2 个单周分段，余额 2 => 预留占用 2 次；回滚后全部恢复。
	led2, _ := st.PutLedger(ledgerWith(credit("w0", 0, 2)))
	q3, err := st.CreateQuote(reqOf(0, 2, cat.Version, led2.Version))
	if err != nil {
		t.Fatalf("CreateQuote 3: %v", err)
	}
	rv, err := st.Reserve(q3.Token)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	midLedger, _ := st.Ledger(rv.LedgerVer)
	if midLedger.Entries[0].Used != 2 {
		t.Fatalf("预留后 Used 应为 2: %+v", midLedger.Entries[0])
	}
	back, err := st.Rollback(rv.ID)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if back.Entries[0].Used != 0 {
		t.Fatalf("回滚后 Used 应为 0: %+v", back.Entries[0])
	}
	// 重复回滚必须报错，保证每笔预留只能终结一次。
	if _, err := st.Rollback(rv.ID); err == nil {
		t.Fatalf("重复回滚应失败")
	}
}

// TestStoreOldOrderReconcilesAfterRuleChange 旧订单在规则多次变更后仍能用原快照核算。
func TestStoreOldOrderReconcilesAfterRuleChange(t *testing.T) {
	st := buildStoreFixture(t)
	q, err := st.CreateQuote(reqOf(3, 7, 1, 1))
	if err != nil {
		t.Fatalf("CreateQuote: %v", err)
	}
	order, err := st.Confirm(q.Token)
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	// 连续发布两个差异很大的新版本。
	_, _ = st.PutCatalog(testCatalog(0, off("X", "X", 5, 1, 0, 100)))
	_, _ = st.PutCatalog(testCatalog(0, off("Y", "Y", 1, 2, 0, 100)))
	rep, err := st.ReconcileOrder(order.ID)
	if err != nil {
		t.Fatalf("ReconcileOrder: %v", err)
	}
	if !rep.OK || rep.RecomputedPayCents != order.PayCents {
		t.Fatalf("旧订单快照核算失败: %+v", rep)
	}
}

// TestStorePersistence 状态落盘后重建，报价与订单仍可回放核算。
func TestStorePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cat, _ := st.PutCatalog(testCatalog(0, off("A", "A", 2, 127, 0, 30)))
	led, _ := st.PutLedger(ledgerWith(credit("w1", 0, 1)))
	q, err := st.CreateQuote(reqOf(0, 4, cat.Version, led.Version))
	if err != nil {
		t.Fatalf("CreateQuote: %v", err)
	}
	order, err := st.Confirm(q.Token)
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	reopened, err := NewStore(path)
	if err != nil {
		t.Fatalf("reopen NewStore: %v", err)
	}
	gotQ, err := reopened.Quote(q.Token)
	if err != nil {
		t.Fatalf("reopen Quote: %v", err)
	}
	if gotQ.PayCents != q.PayCents {
		t.Fatalf("持久化报价费用变化: %d vs %d", gotQ.PayCents, q.PayCents)
	}
	rep, err := reopened.ReconcileOrder(order.ID)
	if err != nil {
		t.Fatalf("reopen ReconcileOrder: %v", err)
	}
	if !rep.OK {
		t.Fatalf("持久化后核算失败: %v", rep.Mismatches)
	}
}
