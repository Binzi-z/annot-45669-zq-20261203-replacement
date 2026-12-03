package rentalquote

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// httpCall 不监听真实端口，直接把请求交给 mux，适配本机沙箱。
func httpCall(t *testing.T, h http.Handler, method, path string, payload any) (int, map[string]any) {
	t.Helper()
	var body *bytes.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		body = bytes.NewReader(b)
	} else {
		body = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec.Code, out
}

// TestRunSampleEndToEnd 用 task/sample.json 的内容跑完整剧本：
// 报价 -> 确认成功 -> 竞争确认因版本视图过期而失败。
func TestRunSampleEndToEnd(t *testing.T) {
	raw, err := os.ReadFile("task/sample.json")
	if err != nil {
		t.Fatalf("读取 sample.json: %v", err)
	}
	var in SampleInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatalf("解析 sample.json: %v", err)
	}
	rep, err := RunSample(in)
	if err != nil {
		t.Fatalf("RunSample: %v", err)
	}
	if len(rep.Steps) != 3 {
		t.Fatalf("步骤数 = %d, 期望 3", len(rep.Steps))
	}
	if !rep.Steps[0].OK {
		t.Fatalf("报价步骤失败: %s", rep.Steps[0].Error)
	}
	if !rep.Steps[1].OK {
		t.Fatalf("首次确认应成功: %s", rep.Steps[1].Error)
	}
	if rep.Steps[2].OK {
		t.Fatalf("竞争确认应因版本冲突失败，但成功了: %+v", rep.Steps[2])
	}

	// 竞争失败后次数账余额必须与首次确认后一致（失败事务零残留）。
	for _, e := range rep.FinalLedger.Entries {
		if e.ID == "w1" && e.Used != 1 {
			t.Fatalf("失败事务污染次数账: w1.Used=%d, 期望 1", e.Used)
		}
	}
}

// TestScenarioRollback 场景脚本中的预留-回滚：回滚后余额恢复，再确认成功。
func TestScenarioRollback(t *testing.T) {
	in := ScenarioInput{
		CustomerID:    "c1",
		RentalStart:   0,
		RentalDays:    4,
		Rules:         []SampleRule{{ID: "A", Days: 1, Cents: 50}},
		WeeklyCredits: []SampleCredit{{ID: "w0", Count: 1}},
		Events: []ScenarioEvent{
			{Type: "quote"},
			{Type: "reserve"},
			{Type: "rollback"},
			{Type: "quote"},
			{Type: "confirm"},
			{Type: "reconcile"},
		},
	}
	rep, err := RunScenario(in)
	if err != nil {
		t.Fatalf("RunScenario: %v", err)
	}
	for i, st := range rep.Steps {
		if !st.OK {
			t.Fatalf("步骤 %d(%s) 失败: %s", i, st.Type, st.Error)
		}
	}
	// 回滚释放了预留的 1 次，再确认只产生一次下单消耗，失败/回滚事务无叠加。
	used := 0
	for _, e := range rep.FinalLedger.Entries {
		used += e.Used
	}
	if used != 1 {
		t.Fatalf("回滚后确认的总消耗 = %d, 期望 1", used)
	}
}

// TestScenarioPatchAndCompete 改价发布新版本、竞争消耗次数后旧报价确认冲突，
// 重新报价再确认成功，且旧订单仍可按原快照核算。
func TestScenarioPatchAndCompete(t *testing.T) {
	in := ScenarioInput{
		CustomerID:  "c1",
		RentalStart: 0,
		RentalDays:  6,
		Rules: []SampleRule{
			{ID: "A", Days: 2, Cents: 100},
			{ID: "B", Days: 3, Cents: 150},
		},
		WeeklyCredits: []SampleCredit{{ID: "w0", Count: 1}},
		Events: []ScenarioEvent{
			{Type: "quote"},
			{Type: "patch-prices", Payload: map[string]any{"prices": map[string]any{"A": 80}}},
			{Type: "confirm"}, // 旧报价绑定 v1，规则已到 v2 => 冲突
			{Type: "quote"},   // 缺省使用当前最新版本重新报价
			{Type: "confirm"},
			{Type: "reconcile"},
			{Type: "replay"},
		},
	}
	rep, err := RunScenario(in)
	if err != nil {
		t.Fatalf("RunScenario: %v", err)
	}
	if rep.Steps[2].OK {
		t.Fatalf("改价后旧报价确认应冲突")
	}
	for i := 3; i < len(rep.Steps); i++ {
		if !rep.Steps[i].OK {
			t.Fatalf("步骤 %d(%s) 失败: %s", i, rep.Steps[i].Type, rep.Steps[i].Error)
		}
	}
}

// TestHTTPService 端到端驱动本机 HTTP 接口（经 httptest 记录器，不占端口）。
func TestHTTPService(t *testing.T) {
	svc, err := NewService("")
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h := svc.Handler()

	if code, body := httpCall(t, h, http.MethodGet, "/healthz", nil); code != http.StatusOK || body["status"] != "ok" {
		t.Fatalf("healthz: code=%d body=%v", code, body)
	}

	// 发布报价版本 v1。
	catalog := map[string]any{
		"offerings": []map[string]any{
			{"id": "A", "group": "A", "days": 2, "cents": 127, "validFrom": 0, "validTo": 30},
			{"id": "B", "group": "B", "days": 3, "cents": 201, "validFrom": 0, "validTo": 30},
		},
	}
	if code, body := httpCall(t, h, http.MethodPost, "/catalogs", catalog); code != http.StatusCreated {
		t.Fatalf("POST /catalogs: %d %v", code, body)
	}
	// 发布次数账 v1。
	ledger := map[string]any{
		"entries": []map[string]any{{"id": "w1", "week": 0, "count": 1}},
	}
	if code, body := httpCall(t, h, http.MethodPost, "/ledgers", ledger); code != http.StatusCreated {
		t.Fatalf("POST /ledgers: %d %v", code, body)
	}

	// 报价。
	code, qBody := httpCall(t, h, http.MethodPost, "/quotes", map[string]any{
		"customerId": "c1", "start": 3, "duration": 7, "catalogVer": 1, "ledgerVer": 1,
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /quotes: %d %v", code, qBody)
	}
	token, _ := qBody["token"].(string)
	if token == "" {
		t.Fatalf("报价缺少 token: %v", qBody)
	}

	// 回放。
	if code, body := httpCall(t, h, http.MethodGet, "/quotes/"+token+"/replay", nil); code != http.StatusOK || body["ok"] != true {
		t.Fatalf("replay: %d %v", code, body)
	}

	// 确认。
	code, orderBody := httpCall(t, h, http.MethodPost, "/orders", map[string]any{"quoteToken": token})
	if code != http.StatusCreated {
		t.Fatalf("POST /orders: %d %v", code, orderBody)
	}
	orderID, _ := orderBody["id"].(string)

	// 竞争确认：同一报价再次确认，版本视图已过期。
	if code, conflict := httpCall(t, h, http.MethodPost, "/orders", map[string]any{"quoteToken": token}); code != http.StatusConflict {
		t.Fatalf("竞争确认应 409，得到 %d: %v", code, conflict)
	}

	// 旧订单核算。
	if code, body := httpCall(t, h, http.MethodGet, "/orders/"+orderID+"/reconcile", nil); code != http.StatusOK || body["ok"] != true {
		t.Fatalf("reconcile: %d %v", code, body)
	}

	// sample 剧本接口。
	code, sampleBody := httpCall(t, h, http.MethodPost, "/scenario/sample", map[string]any{
		"rental":        map[string]any{"start": 3, "duration": 7},
		"rules":         []map[string]any{{"id": "A", "days": 2, "cents": 127}, {"id": "B", "days": 3, "cents": 201}},
		"weeklyCredits": []map[string]any{{"id": "w1", "count": 1}},
		"events":        []string{"quote", "confirm", "competing-confirm"},
	})
	if code != http.StatusOK {
		t.Fatalf("POST /scenario/sample: %d %v", code, sampleBody)
	}
}

// TestHTTPReservationRollback 预留接口失败语义与回滚接口。
func TestHTTPReservationRollback(t *testing.T) {
	svc, _ := NewService("")
	h := svc.Handler()

	httpCall(t, h, http.MethodPost, "/catalogs", map[string]any{"offerings": []map[string]any{
		{"id": "D", "group": "D", "days": 1, "cents": 40, "validFrom": 0, "validTo": 30},
	}})
	httpCall(t, h, http.MethodPost, "/ledgers", map[string]any{"entries": []map[string]any{{"id": "w0", "week": 0, "count": 1}}})
	_, qBody := httpCall(t, h, http.MethodPost, "/quotes", map[string]any{
		"customerId": "c1", "start": 0, "duration": 2, "catalogVer": 1, "ledgerVer": 1,
	})
	token, _ := qBody["token"].(string)

	code, rvBody := httpCall(t, h, http.MethodPost, "/reservations", map[string]any{"quoteToken": token})
	if code != http.StatusCreated {
		t.Fatalf("预留失败: %d %v", code, rvBody)
	}
	rvID, _ := rvBody["id"].(string)

	// 回滚。
	code, rbBody := httpCall(t, h, http.MethodPost, "/reservations/"+rvID+"/rollback", nil)
	if code != http.StatusOK || rbBody["rolledBack"] != true {
		t.Fatalf("回滚失败: %d %v", code, rbBody)
	}
	// 重复回滚应失败。
	if code, _ := httpCall(t, h, http.MethodPost, "/reservations/"+rvID+"/rollback", nil); code == http.StatusOK {
		t.Fatalf("重复回滚应失败")
	}
}
