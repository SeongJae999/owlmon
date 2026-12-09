package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/synthetic"
)

// SyntheticHandler는 Synthetic 모니터링 API를 처리합니다.
type SyntheticHandler struct {
	store      *db.SyntheticStore
	checker    *synthetic.Checker
	statsCache cached[map[int64]db.SyntheticStats]
}

const syntheticStatsTTL = 60 * time.Second

func NewSyntheticHandler(store *db.SyntheticStore, checker *synthetic.Checker) *SyntheticHandler {
	return &SyntheticHandler{store: store, checker: checker}
}

// ListMonitors GET /api/synthetic/monitors
func (h *SyntheticHandler) ListMonitors(w http.ResponseWriter, r *http.Request) {
	monitors, err := h.store.List(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	if monitors == nil {
		monitors = []synthetic.Monitor{}
	}
	writeJSON(w, monitors)
}

// AddMonitor POST /api/synthetic/monitors
func (h *SyntheticHandler) AddMonitor(w http.ResponseWriter, r *http.Request) {
	var m synthetic.Monitor
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "잘못된 요청", http.StatusBadRequest)
		return
	}
	if msg := validateMonitor(&m); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}

	m.ID = 0 // 본문에 id가 실려 와도 중복 검사에서 자기 자신으로 빠지지 않게
	if h.rejectDuplicate(w, r, m) {
		return
	}

	created, err := h.store.Add(r.Context(), m)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}

	// 백그라운드 즉시 1회 체크 + 루프 동기화
	go func() {
		h.checker.TriggerOne(created)
		h.checker.Sync(context.Background())
	}()

	w.WriteHeader(http.StatusCreated)
	writeJSON(w, created)
}

// UpdateMonitor PUT /api/synthetic/monitors/{id}
func (h *SyntheticHandler) UpdateMonitor(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 ID", http.StatusBadRequest)
		return
	}
	var m synthetic.Monitor
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "잘못된 요청", http.StatusBadRequest)
		return
	}
	m.ID = id
	if msg := validateMonitor(&m); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	if h.rejectDuplicate(w, r, m) {
		return
	}
	if err := h.store.Update(r.Context(), m); err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	go h.checker.Sync(context.Background())
	w.WriteHeader(http.StatusNoContent)
}

// DeleteMonitor DELETE /api/synthetic/monitors/{id}
func (h *SyntheticHandler) DeleteMonitor(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 ID", http.StatusBadRequest)
		return
	}
	if err := h.store.Delete(r.Context(), id); err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	go h.checker.Sync(context.Background())
	w.WriteHeader(http.StatusNoContent)
}

// SyntheticStatusItem은 모니터 + 최근 결과 + 통계를 합친 응답입니다.
type SyntheticStatusItem struct {
	Monitor synthetic.Monitor `json:"monitor"`
	Latest  *synthetic.Result `json:"latest,omitempty"`
	Stats   db.SyntheticStats `json:"stats"`
}

// GetStatus GET /api/synthetic/status — 모든 모니터의 최근 상태 + 24h 통계
func (h *SyntheticHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	monitors, err := h.store.List(ctx)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	latest := h.checker.GetLatest()
	all, err := h.statsCache.get(syntheticStatsTTL, func() (map[int64]db.SyntheticStats, error) {
		// 여러 요청이 같이 기다리는 조회라 먼저 온 요청이 끊겨도 취소되지 않게
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return h.store.StatsAll(ctx, 24)
	})
	if err != nil {
		log.Printf("[synthetic] 통계 조회 실패: %v", err)
	}

	items := make([]SyntheticStatusItem, 0, len(monitors))
	for _, m := range monitors {
		stats, ok := all[m.ID]
		if !ok {
			stats = db.SyntheticStats{MonitorID: m.ID}
		}
		item := SyntheticStatusItem{Monitor: m, Stats: stats}
		if r, ok := latest[m.ID]; ok {
			rc := r
			item.Latest = &rc
		}
		items = append(items, item)
	}
	writeJSON(w, items)
}

// GetHistory GET /api/synthetic/monitors/{id}/history?limit=100
func (h *SyntheticHandler) GetHistory(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 ID", http.StatusBadRequest)
		return
	}
	limit := 100
	if l := queryInt(r.URL.Query(), "limit", 100); l > 0 && l <= 1000 {
		limit = l
	}
	results, err := h.store.RecentResults(r.Context(), id, limit)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	if results == nil {
		results = []synthetic.Result{}
	}
	writeJSON(w, results)
}

// TriggerCheck POST /api/synthetic/monitors/{id}/check — 즉시 체크
func (h *SyntheticHandler) TriggerCheck(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 ID", http.StatusBadRequest)
		return
	}
	monitors, err := h.store.List(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	for _, m := range monitors {
		if m.ID == id {
			result := h.checker.TriggerOne(m)
			writeJSON(w, result)
			return
		}
	}
	http.Error(w, "모니터를 찾을 수 없음", http.StatusNotFound)
}

func validateMonitor(m *synthetic.Monitor) string {
	if strings.TrimSpace(m.Name) == "" {
		return "이름은 필수입니다"
	}
	if strings.TrimSpace(m.URL) == "" {
		return "URL은 필수입니다"
	}
	u, err := url.Parse(m.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "URL은 http:// 또는 https://로 시작해야 합니다"
	}
	if m.Method == "" {
		m.Method = "GET"
	}
	if m.ExpectedStatus == 0 {
		m.ExpectedStatus = 200
	}
	if m.IntervalSeconds == 0 {
		m.IntervalSeconds = 60
	}
	if m.IntervalSeconds < 10 {
		return "최소 체크 주기는 10초입니다"
	}
	if m.TimeoutSeconds == 0 {
		m.TimeoutSeconds = 10
	}
	if m.SlowMs == 0 {
		m.SlowMs = synthetic.DefaultSlowMs
	}
	if m.SlowMs < synthetic.MinSlowMs || m.SlowMs > synthetic.MaxSlowMs {
		return fmt.Sprintf("느림 기준은 %d~%dms 사이여야 합니다", synthetic.MinSlowMs, synthetic.MaxSlowMs)
	}
	return ""
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func queryInt(q url.Values, key string, def int) int {
	if v := q.Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// 같은 주소가 여러 번 등록되면 장애 한 번에 메일이 등록 수만큼 나가고 대상 사이트에도 그만큼 요청이 간다 (운영에서 24중 등록 사례).
// 수정은 자기 자신(m.ID)과 비교하지 않음 — 추가는 ID가 0이라 모두와 비교됨
func (h *SyntheticHandler) rejectDuplicate(w http.ResponseWriter, r *http.Request, m synthetic.Monitor) bool {
	existing, err := h.store.List(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return true
	}
	if e, dup := findDuplicateURL(existing, m); dup {
		http.Error(w, fmt.Sprintf("이미 같은 주소를 점검하고 있습니다 (%s)", e.Name), http.StatusConflict)
		return true
	}
	return false
}

func findDuplicateURL(existing []synthetic.Monitor, m synthetic.Monitor) (synthetic.Monitor, bool) {
	for _, e := range existing {
		if e.ID != m.ID && sameMonitorURL(e.URL, m.URL) {
			return e, true
		}
	}
	return synthetic.Monitor{}, false
}

// ponytail: 대소문자·끝 슬래시만 맞춤 — 기본 포트 표기(:443) 차이까지 같게 볼 필요가 생기면 url.Parse로 정규화
func sameMonitorURL(a, b string) bool {
	norm := func(u string) string { return strings.ToLower(strings.TrimRight(strings.TrimSpace(u), "/")) }
	return norm(a) == norm(b)
}
