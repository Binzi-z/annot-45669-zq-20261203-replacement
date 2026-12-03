package rentalquote

import (
	"encoding/json"
	"fmt"
)

// SampleInput 兼容 task/sample.json 的最小场景格式。
type SampleInput struct {
	Rental struct {
		Start    int `json:"start"`
		Duration int `json:"duration"`
	} `json:"rental"`
	Rules []struct {
		ID    string `json:"id"`
		Days  int    `json:"days"`
		Cents int    `json:"cents"`
	} `json:"rules"`
	WeeklyCredits []struct {
		ID    string `json:"id"`
		Count int    `json:"count"`
	} `json:"weeklyCredits"`
	Events []string `json:"events"`
}

// ScenarioEvent 是完整场景脚本中的一步，按序执行并逐步记录结果。
type ScenarioEvent struct {
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
}

// ScenarioInput 是完整场景脚本：可选的初始报价版本/次数账（缺省用 sample 格式推导），
// 随后按事件顺序演示“报价 -> 规则修改/竞争消耗 -> 确认冲突/重新报价/回滚/核算”。
type ScenarioInput struct {
	CustomerID    string          `json:"customerId"`
	Catalog       *Catalog        `json:"catalog,omitempty"`
	Rules         []SampleRule    `json:"rules,omitempty"`
	Ledger        *Ledger         `json:"ledger,omitempty"`
	WeeklyCredits []SampleCredit  `json:"weeklyCredits,omitempty"`
	RentalStart   int             `json:"rentalStart"`
	RentalDays    int             `json:"rentalDays"`
	Events        []ScenarioEvent `json:"events"`
}

// SampleRule / SampleCredit 是 sample 风格的简化输入。
type SampleRule struct {
	ID        string `json:"id"`
	Days      int    `json:"days"`
	Cents     int    `json:"cents"`
	Group     string `json:"group,omitempty"`
	ValidFrom int    `json:"validFrom,omitempty"`
	ValidTo   int    `json:"validTo,omitempty"`
}

// SampleCredit 是简化的周度次数输入；Week 缺省按 WeekOf(RentalStart) 归属。
type SampleCredit struct {
	ID     string `json:"id"`
	Count  int    `json:"count"`
	Week   int    `json:"week,omitempty"`
	Used   int    `json:"used,omitempty"`
	Closed bool   `json:"closed,omitempty"`
}

// ScenarioStep 是单步执行结果；失败也记录错误而不中断后续步骤。
type ScenarioStep struct {
	Index  int    `json:"index"`
	Type   string `json:"type"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

// ScenarioReport 是场景脚本的完整可回放报告。
type ScenarioReport struct {
	Heads       map[string]int `json:"heads"`
	Steps       []ScenarioStep `json:"steps"`
	FinalLedger Ledger         `json:"finalLedger"`
}

// RunScenario 在独立存储上执行场景脚本，返回逐步报告，便于端到端回放。
func RunScenario(in ScenarioInput) (*ScenarioReport, error) {
	store, err := NewStore("")
	if err != nil {
		return nil, err
	}
	cust := in.CustomerID
	if cust == "" {
		cust = "sample-customer"
	}

	// 1. 建立初始报价版本。
	var cat Catalog
	switch {
	case in.Catalog != nil:
		cat = *in.Catalog
	case len(in.Rules) > 0:
		cat = catalogFromSample(in.Rules, in.RentalStart, in.RentalDays)
	default:
		return nil, fmt.Errorf("%w: 场景缺少 catalog/rules", ErrInvalidInput)
	}
	cat, err = store.PutCatalog(cat)
	if err != nil {
		return nil, err
	}

	// 2. 建立初始次数账（sample 的 weeklyCredits 默认计入租期首周）。
	var led Ledger
	switch {
	case in.Ledger != nil:
		led = *in.Ledger
	case len(in.WeeklyCredits) > 0:
		led = ledgerFromSample(in.WeeklyCredits, WeekOf(in.RentalStart))
	default:
		led = Ledger{}
	}
	led, err = store.PutLedger(led)
	if err != nil {
		return nil, err
	}

	rep := &ScenarioReport{Steps: []ScenarioStep{}}
	lastQuote := ""
	lastReservation := ""
	lastOrder := ""

	record := func(i int, typ string, result any, err error) {
		st := ScenarioStep{Index: i, Type: typ, OK: err == nil, Result: result}
		if err != nil {
			st.Error = err.Error()
		}
		rep.Steps = append(rep.Steps, st)
	}

	for i, ev := range in.Events {
		switch ev.Type {
		case "quote":
			// 缺省绑定当前最新的双版本视图；显式 payload 可覆盖。
			headC, headL := store.Heads()
			req := QuoteRequest{
				CustomerID: cust,
				Start:      intFromPayload(ev.Payload, "start", in.RentalStart),
				Duration:   intFromPayload(ev.Payload, "duration", in.RentalDays),
				CatalogVer: headC,
				LedgerVer:  headL,
			}
			if v, ok := ev.Payload["catalogVer"]; ok {
				req.CatalogVer = asInt(v)
			}
			if v, ok := ev.Payload["ledgerVer"]; ok {
				req.LedgerVer = asInt(v)
			}
			q, qerr := store.CreateQuote(req)
			if qerr == nil {
				lastQuote = q.Token
			}
			record(i, ev.Type, q, qerr)

		case "confirm", "competing-confirm":
			token, _ := ev.Payload["quoteToken"].(string)
			if token == "" {
				token = lastQuote
			}
			o, oerr := store.Confirm(token)
			if oerr == nil {
				lastOrder = o.ID
			}
			record(i, ev.Type, o, oerr)

		case "reserve":
			token, _ := ev.Payload["quoteToken"].(string)
			if token == "" {
				token = lastQuote
			}
			r, rerr := store.Reserve(token)
			if rerr == nil {
				lastReservation = r.ID
			}
			record(i, ev.Type, r, rerr)

		case "rollback":
			rid, _ := ev.Payload["reservationId"].(string)
			if rid == "" {
				rid = lastReservation
			}
			l, lerr := store.Rollback(rid)
			record(i, ev.Type, l, lerr)

		case "commit":
			rid, _ := ev.Payload["reservationId"].(string)
			if rid == "" {
				rid = lastReservation
			}
			o, oerr := store.Commit(rid)
			if oerr == nil {
				lastOrder = o.ID
			}
			record(i, ev.Type, o, oerr)

		case "replace-catalog":
			// payload.catalog 为完整新版本；也支持仅改价的 patchPrices。
			if raw, ok := ev.Payload["catalog"]; ok {
				var nc Catalog
				b, _ := json.Marshal(raw)
				if jerr := json.Unmarshal(b, &nc); jerr != nil {
					record(i, ev.Type, nil, jerr)
					continue
				}
				nc2, perr := store.PutCatalog(nc)
				if perr == nil {
					cat = nc2
				}
				record(i, ev.Type, nc2, perr)
			} else {
				record(i, ev.Type, nil, fmt.Errorf("replace-catalog 缺少 catalog"))
			}

		case "patch-prices":
			// {prices: {"A": 100}}：在当前版本上做纯价格更正并发布新版本。
			prices, _ := ev.Payload["prices"].(map[string]any)
			nc := Catalog{Offerings: append([]Offering(nil), cat.Offerings...), Rules: cat.Rules}
			byID := map[string]int{}
			for j, o := range nc.Offerings {
				byID[o.ID] = j
			}
			for id, v := range prices {
				j, ok := byID[id]
				if !ok {
					record(i, ev.Type, nil, fmt.Errorf("未知固定编号 %s", id))
					continue
				}
				nc.Offerings[j].Cents = asInt(v)
			}
			nc2, perr := store.PutCatalog(nc)
			if perr == nil {
				cat = nc2
			}
			record(i, ev.Type, nc2, perr)

		case "consume-credits":
			// 竞争事务：按 entryId 直接消耗次数，产生新次数账版本。
			consumes, _ := ev.Payload["entries"].(map[string]any)
			cur, _ := store.Ledger(led.Version)
			nl := Ledger{Entries: append([]LedgerEntry(nil), cur.Entries...)}
			idx := map[string]int{}
			for j, e := range nl.Entries {
				idx[e.ID] = j
			}
			stepErr := error(nil)
			for id, v := range consumes {
				j, ok := idx[id]
				if !ok {
					stepErr = fmt.Errorf("未知次数账条目 %s", id)
					break
				}
				n := asInt(v)
				if nl.Entries[j].Available() < n {
					stepErr = fmt.Errorf("%w: 条目 %s 余额不足", ErrInsufficient, id)
					break
				}
				nl.Entries[j].Used += n
			}
			if stepErr == nil {
				nl2, lerr := store.PutLedger(nl)
				if lerr == nil {
					led = nl2
				}
				record(i, ev.Type, nl2, lerr)
			} else {
				record(i, ev.Type, nil, stepErr)
			}

		case "replay":
			token, _ := ev.Payload["quoteToken"].(string)
			if token == "" {
				token = lastQuote
			}
			q, res, rerr := store.ReplayQuote(token)
			record(i, ev.Type, map[string]any{"quote": q, "replay": res}, rerr)

		case "reconcile":
			oid, _ := ev.Payload["orderId"].(string)
			if oid == "" {
				oid = lastOrder
			}
			rep2, rerr := store.ReconcileOrder(oid)
			record(i, ev.Type, rep2, rerr)

		default:
			record(i, ev.Type, nil, fmt.Errorf("未知事件类型 %q", ev.Type))
		}
	}

	headC, headL := store.Heads()
	rep.Heads = map[string]int{"catalog": headC, "ledger": headL}
	rep.FinalLedger, _ = store.Ledger(headL)
	return rep, nil
}

// RunSample 执行 task/sample.json 风格的输入；未显式给出的事件按
// quote -> confirm -> competing-confirm 的标准并发冲突剧本补全。
func RunSample(in SampleInput) (*ScenarioReport, error) {
	si := ScenarioInput{
		RentalStart: in.Rental.Start,
		RentalDays:  in.Rental.Duration,
	}
	for _, r := range in.Rules {
		si.Rules = append(si.Rules, SampleRule{ID: r.ID, Days: r.Days, Cents: r.Cents})
	}
	for _, c := range in.WeeklyCredits {
		si.WeeklyCredits = append(si.WeeklyCredits, SampleCredit{ID: c.ID, Count: c.Count})
	}
	if len(in.Events) == 0 {
		in.Events = []string{"quote", "confirm", "competing-confirm"}
	}
	for _, e := range in.Events {
		si.Events = append(si.Events, ScenarioEvent{Type: e})
	}
	return RunScenario(si)
}

func catalogFromSample(rules []SampleRule, start, duration int) Catalog {
	c := Catalog{}
	for _, r := range rules {
		group := r.Group
		if group == "" {
			group = r.ID // 简化输入：每个固定编号自成一组
		}
		vf, vt := r.ValidFrom, r.ValidTo
		if vt == 0 {
			vf, vt = start-1, start+duration+10
		}
		c.Offerings = append(c.Offerings, Offering{
			ID: r.ID, Group: group, Days: r.Days, Cents: r.Cents,
			ValidFrom: vf, ValidTo: vt,
		})
	}
	return c
}

func ledgerFromSample(credits []SampleCredit, defaultWeek int) Ledger {
	l := Ledger{}
	for _, c := range credits {
		w := c.Week
		if w == 0 {
			w = defaultWeek
		}
		l.Entries = append(l.Entries, LedgerEntry{ID: c.ID, Week: w, Count: c.Count, Used: c.Used, Closed: c.Closed})
	}
	return l
}

func intFromPayload(p map[string]any, key string, def int) int {
	if v, ok := p[key]; ok {
		return asInt(v)
	}
	return def
}

func asInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case json.Number:
		n, _ := t.Int64()
		return int(n)
	default:
		return 0
	}
}
