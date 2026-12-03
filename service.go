package rentalquote

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Service 把版本化存储暴露为本机 HTTP 接口。
type Service struct {
	store *Store
	mux   *http.ServeMux
}

// NewService 构造 HTTP 服务；persistPath 非空时状态落盘，重启后仍可回放核算。
func NewService(persistPath string) (*Service, error) {
	st, err := NewStore(persistPath)
	if err != nil {
		return nil, err
	}
	s := &Service{store: st, mux: http.NewServeMux()}
	s.routes()
	return s, nil
}

// Handler 返回可挂载的 http.Handler。
func (s *Service) Handler() http.Handler { return s.mux }

func (s *Service) routes() {
	s.mux.HandleFunc("/healthz", s.handleHealth)
	s.mux.HandleFunc("/catalogs", s.handleCatalogs)
	s.mux.HandleFunc("/ledgers", s.handleLedgers)
	s.mux.HandleFunc("/quotes", s.handleQuotes)
	s.mux.HandleFunc("/quotes/", s.handleQuoteByToken)
	s.mux.HandleFunc("/reservations", s.handleReservations)
	s.mux.HandleFunc("/reservations/", s.handleReservationByID)
	s.mux.HandleFunc("/orders", s.handleOrders)
	s.mux.HandleFunc("/orders/", s.handleOrderByID)
	s.mux.HandleFunc("/scenario", s.handleScenario)
	s.mux.HandleFunc("/scenario/sample", s.handleScenarioSample)
}

func (s *Service) handleHealth(w http.ResponseWriter, r *http.Request) {
	c, l := s.store.Heads()
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "catalogHead": c, "ledgerHead": l})
}

// POST /catalogs 发布不可变报价版本；GET /catalogs 返回版本号与指纹列表。
func (s *Service) handleCatalogs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var c Catalog
		if err := decode(r, &c); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		saved, err := s.store.PutCatalog(c)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusCreated, saved)
	case http.MethodGet:
		c, l := s.store.Heads()
		writeJSON(w, http.StatusOK, map[string]any{"catalogHead": c, "ledgerHead": l})
	default:
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
	}
}

// POST /ledgers 发布次数账新视图；GET /ledgers?version=N 读取指定视图。
func (s *Service) handleLedgers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var l Ledger
		if err := decode(r, &l); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		saved, err := s.store.PutLedger(l)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusCreated, saved)
	case http.MethodGet:
		v := asInt(r.URL.Query().Get("version"))
		if v <= 0 {
			_, l := s.store.Heads()
			v = l
		}
		led, err := s.store.Ledger(v)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, led)
	default:
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
	}
}

// POST /quotes 生成绑定双版本视图的报价单。
func (s *Service) handleQuotes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var req QuoteRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	q, err := s.store.CreateQuote(req)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, q)
}

// GET /quotes/{token} 读取；GET /quotes/{token}/replay 独立回放核对。
func (s *Service) handleQuoteByToken(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/quotes/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, errors.New("缺少报价单号"))
		return
	}
	token := parts[0]
	if len(parts) == 2 && parts[1] == "replay" {
		q, res, err := s.store.ReplayQuote(token)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"quote": q, "replay": res, "ok": true})
		return
	}
	q, err := s.store.Quote(token)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, q)
}

// POST /reservations 预留次数（body: {"quoteToken": "..."}）；GET 列表不提供以保持精简。
func (s *Service) handleReservations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var body struct {
		QuoteToken string `json:"quoteToken"`
	}
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rv, err := s.store.Reserve(body.QuoteToken)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, rv)
}

// POST /reservations/{id}/commit | /rollback。
func (s *Service) handleReservationByID(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/reservations/"), "/")
	if len(parts) != 2 || parts[0] == "" {
		writeError(w, http.StatusNotFound, errors.New("预留路径不合法"))
		return
	}
	id, action := parts[0], parts[1]
	switch action {
	case "commit":
		o, err := s.store.Commit(id)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, o)
	case "rollback":
		l, err := s.store.Rollback(id)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"rolledBack": true, "ledger": l})
	default:
		writeError(w, http.StatusNotFound, errors.New("未知预留动作"))
	}
}

// POST /orders 一步式确认下单（body: {"quoteToken": "..."}）。
func (s *Service) handleOrders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var body struct {
		QuoteToken string `json:"quoteToken"`
	}
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	o, err := s.store.Confirm(body.QuoteToken)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, o)
}

// GET /orders/{id} 读取；GET /orders/{id}/reconcile 用原快照核算。
func (s *Service) handleOrderByID(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/orders/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, errors.New("缺少订单号"))
		return
	}
	id := parts[0]
	if len(parts) == 2 && parts[1] == "reconcile" {
		rep, err := s.store.ReconcileOrder(id)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, rep)
		return
	}
	o, err := s.store.Order(id)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

// POST /scenario 执行完整场景脚本。
func (s *Service) handleScenario(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var in ScenarioInput
	if err := decode(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rep, err := RunScenario(in)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// POST /scenario/sample 执行 task/sample.json 格式的剧本。
func (s *Service) handleScenarioSample(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var in SampleInput
	if err := decode(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rep, err := RunSample(in)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error(), "status": status})
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, ErrVersionStale):
		return http.StatusConflict
	case errors.Is(err, ErrInsufficient):
		return http.StatusUnprocessableEntity
	case errors.Is(err, ErrUnknownQuote):
		return http.StatusNotFound
	case errors.Is(err, ErrNoFeasiblePlan), errors.Is(err, ErrInvalidInput):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}
