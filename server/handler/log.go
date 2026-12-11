package handler

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/seongJae/owlmon/server/auth"
	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/loginsight"
	"github.com/seongJae/owlmon/server/masking"
	"github.com/seongJae/owlmon/server/rules"
)

// SendAlertFn은 알림 발송 콜백 (Checker.SendAlert 시그니처).
type SendAlertFn func(host, category, severity, subject, body string)

// LogHandler는 로그 수집/검색/라벨링 API를 처리합니다.
type LogHandler struct {
	store      *db.LogStore
	annStore   *db.LogAnnotationStore // 라벨링 (옵션)
	agentStore *db.AgentStore         // 개별 키 검증용
	matchStore *db.LogRuleMatchStore  // 룰 매칭 기록 저장 (옵션, nil이면 기록 X)
	sendAlert  SendAlertFn            // 알림 발송 콜백 (nil이면 알림 비활성)
	legacyKey  string                 // Agent Key (env)
	rules      *rules.Engine          // 룰 매칭 엔진 (nil이면 룰 기능 비활성)
	maskOpts   masking.MaskOptions    // PII 마스킹 옵션
}

func NewLogHandler(
	store *db.LogStore,
	annStore *db.LogAnnotationStore,
	agentStore *db.AgentStore,
	legacyKey string,
	engine *rules.Engine,
	matchStore *db.LogRuleMatchStore,
	sendAlert SendAlertFn,
) *LogHandler {
	return &LogHandler{
		store:      store,
		annStore:   annStore,
		agentStore: agentStore,
		matchStore: matchStore,
		sendAlert:  sendAlert,
		legacyKey:  legacyKey,
		rules:      engine,
		maskOpts:   masking.DefaultOptions(),
	}
}

// ponytail: 운영 실측 최대 배치는 1000건·약 350KB. 에이전트는 실패한 배치를 무한 재시도하므로 넘으면 그 호스트 수집이 멈춘다 — 그런 배치가 생기면 에이전트가 413에서 쪼개게 할 것
const maxIngestBody = 32 << 20

// Ingest POST /api/logs/ingest — 에이전트에서 호출 (Agent Key 인증)
func (h *LogHandler) Ingest(w http.ResponseWriter, r *http.Request) {
	agentName, ok := agentIdentity(r, h.legacyKey, h.agentStore)
	if !ok {
		http.Error(w, "인증 실패 또는 폐기된 에이전트", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxIngestBody)

	var req struct {
		Entries []struct {
			Timestamp string `json:"timestamp"`
			Host      string `json:"host"`
			Source    string `json:"source"`
			FilePath  string `json:"file_path"`
			Line      string `json:"line"`
			Level     string `json:"level"`
		} `json:"entries"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			respondError(w, http.StatusRequestEntityTooLarge, "요청이 너무 큼", err)
			return
		}
		respondError(w, http.StatusBadRequest, "잘못된 요청", err)
		return
	}

	records := make([]db.LogRecord, 0, len(req.Entries))
	for _, e := range req.Entries {
		ts, _ := time.Parse(time.RFC3339, e.Timestamp)
		if ts.IsZero() {
			ts = time.Now()
		}
		// PII 마스킹 (저장 전 — DB엔 평문 개인정보 남지 않음)
		line := masking.Mask(e.Line, h.maskOpts)
		// 키에 묶인 장비 이름이 있으면 에이전트가 보낸 host는 무시 (다른 장비 행세 방지)
		host := e.Host
		if agentName != "" {
			host = agentName
		}
		records = append(records, db.LogRecord{
			Timestamp: ts,
			Host:      host,
			Source:    e.Source,
			FilePath:  e.FilePath,
			Line:      line,
			Level:     e.Level,
		})
	}

	if err := h.StoreRecords(r.Context(), records); err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// StoreRecords는 저장하고 로그 감지 규칙을 비동기로 평가한다 — 에이전트 수집과 syslog 수신이 같이 씀.
// 마스킹은 호출 쪽 몫 (저장 전에 끝나 있어야 함)
func (h *LogHandler) StoreRecords(ctx context.Context, records []db.LogRecord) error {
	ids, err := h.store.Ingest(ctx, records)
	if err != nil {
		return err
	}
	if h.rules != nil && h.rules.RuleCount() > 0 && len(ids) == len(records) {
		go h.evaluateRulesAsync(records, ids)
	}
	return nil
}

// evaluateRulesAsync는 ingest된 로그에 룰 평가 → 매칭 저장 → 알림 트리거.
func (h *LogHandler) evaluateRulesAsync(records []db.LogRecord, ids []int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. 매칭 수집
	var matches []db.LogRuleMatch
	triggers := make(map[db.RuleHost]rules.Match)
	windows := make(map[db.RuleHost]int) // threshold_window (트랜잭션 COUNT 대상)

	for i, rec := range records {
		for _, m := range h.rules.Evaluate(rec.Line) {
			matches = append(matches, db.LogRuleMatch{
				LogID:    ids[i],
				RuleID:   m.RuleID,
				Host:     rec.Host,
				Severity: m.Severity,
			})
			key := db.RuleHost{RuleID: m.RuleID, Host: rec.Host}
			triggers[key] = m
			if m.ThresholdCount > 0 && m.ThresholdWindow > 0 {
				windows[key] = m.ThresholdWindow
			}
		}
	}
	if len(matches) == 0 {
		return
	}

	// 2. 매칭 INSERT + 룰별 windowed COUNT (트랜잭션 안 — visibility race 회피)
	counts := map[db.RuleHost]int{}
	if h.matchStore != nil {
		c, err := h.matchStore.BatchInsertAndCount(ctx, matches, windows)
		if err != nil {
			log.Printf("[로그 룰] BatchInsertAndCount 실패 (매칭 %d건, 대상 %d개): %v", len(matches), len(windows), err)
		} else {
			counts = c
		}
	}

	// 3. 알림 트리거
	if h.sendAlert == nil {
		return
	}
	hostsByRule := make(map[int64][]string)
	matchOf := make(map[int64]rules.Match)
	for key, m := range triggers {
		// threshold (옵션) — 트랜잭션 안 COUNT라 신규 매칭 포함 보장
		if m.ThresholdCount > 0 && m.ThresholdWindow > 0 && counts[key] < m.ThresholdCount {
			continue
		}
		// cooldown — (룰, 호스트) 단위. 확인과 기록이 원자적이라 동시 ingest에도 중복 발송 없음
		if !h.rules.TryAlert(key.RuleID, key.Host, m.CooldownSeconds) {
			continue
		}
		hostsByRule[key.RuleID] = append(hostsByRule[key.RuleID], key.Host)
		matchOf[key.RuleID] = m
	}
	for ruleID, hosts := range hostsByRule {
		m := matchOf[ruleID]
		sort.Strings(hosts)
		var detail string
		if m.ThresholdCount > 0 && m.ThresholdWindow > 0 {
			detail = fmt.Sprintf(" (%d초 이내 %d회 이상 매칭)", m.ThresholdWindow, m.ThresholdCount)
		}
		n, summary := h.rules.TakeRuleBudget(ruleID, len(hosts))
		for _, host := range hosts[:n] {
			subject := fmt.Sprintf("[%s] %s — %s", severityKo(m.Severity), host, m.Name)
			body := fmt.Sprintf(
				"호스트: %s\n규칙: %s%s\n등급: %s\n자세히: 웹 대시보드의 '로그' 메뉴에서 원본 로그를, '설정 → 로그 감지 규칙'에서 규칙을 확인.",
				host, m.Name, detail, severityKo(m.Severity))
			h.sendAlert(host, "log_rule", m.Severity, subject, body)
		}
		if !summary {
			continue
		}
		rest := hosts[n:]
		shown := rest[:min(len(rest), 20)]
		subject := fmt.Sprintf("[%s] %s — 서버 %d대 더", severityKo(m.Severity), m.Name, len(rest))
		body := fmt.Sprintf(
			"규칙: %s%s\n등급: %s\n호스트: %s\n같은 규칙 알림이 %d분 안에 %d건을 넘어, 이후 %d분 동안 이 규칙의 추가 서버 알림은 보내지 않습니다.\n자세히: 웹 대시보드의 '로그' 메뉴에서 이 규칙으로 걸러 확인.",
			m.Name, detail, severityKo(m.Severity), strings.Join(shown, ", ")+moreHosts(len(rest)-len(shown)),
			int(rules.RuleAlertWindow.Minutes()), rules.RuleAlertLimit, int(rules.RuleAlertWindow.Minutes()))
		h.sendAlert("owlmon", "log_rule", m.Severity, subject, body)
	}
}

func moreHosts(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(" 외 %d대", n)
}

// Search GET /api/logs — 로그 검색
func (h *LogHandler) Search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	params := db.LogSearchParams{
		Host:   q.Get("host"),
		Source: q.Get("source"),
		Level:  q.Get("level"),
		Query:  q.Get("query"),
	}
	if v := q.Get("rule_id"); v != "" {
		params.RuleID, _ = strconv.ParseInt(v, 10, 64)
	}
	params.Limit, _ = strconv.Atoi(q.Get("limit"))
	if params.Limit <= 0 {
		params.Limit = 100
	}
	params.Offset, _ = strconv.Atoi(q.Get("offset"))

	if from := q.Get("from"); from != "" {
		if t, err := time.Parse(time.RFC3339, from); err == nil {
			params.From = t
		}
	}
	if to := q.Get("to"); to != "" {
		if t, err := time.Parse(time.RFC3339, to); err == nil {
			params.To = t
		}
	}

	result, err := h.store.Search(r.Context(), params)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// Histogram GET /api/logs/histogram — 시간대별 로그 분포 (검색 필터와 동일 파라미터 + interval)
func (h *LogHandler) Histogram(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	params := db.LogSearchParams{
		Host:   q.Get("host"),
		Source: q.Get("source"),
		Level:  q.Get("level"),
		Query:  q.Get("query"),
	}
	if v := q.Get("rule_id"); v != "" {
		params.RuleID, _ = strconv.ParseInt(v, 10, 64)
	}
	if from := q.Get("from"); from != "" {
		if t, err := time.Parse(time.RFC3339, from); err == nil {
			params.From = t
		}
	}
	if to := q.Get("to"); to != "" {
		if t, err := time.Parse(time.RFC3339, to); err == nil {
			params.To = t
		}
	}
	bucketSec, _ := strconv.Atoi(q.Get("bucket_sec"))
	if bucketSec <= 0 {
		// 범위에서 자동 결정
		if !params.From.IsZero() && !params.To.IsZero() {
			rangeSec := int(params.To.Sub(params.From).Seconds())
			switch {
			case rangeSec <= 2*3600:
				bucketSec = 60 // 1분
			case rangeSec <= 24*3600:
				bucketSec = 300 // 5분
			case rangeSec <= 7*24*3600:
				bucketSec = 3600 // 1시간
			default:
				bucketSec = 86400 // 1일
			}
		} else {
			bucketSec = 3600
		}
	}
	buckets, err := h.store.Histogram(r.Context(), params, bucketSec)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"buckets":    buckets,
		"bucket_sec": bucketSec,
	})
}

// Export GET /api/logs/export?format=csv|json — 검색 결과 다운로드 (최대 10,000건)
func (h *LogHandler) Export(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	params := db.LogSearchParams{
		Host:   q.Get("host"),
		Source: q.Get("source"),
		Level:  q.Get("level"),
		Query:  q.Get("query"),
		Limit:  10000,
	}
	if v := q.Get("rule_id"); v != "" {
		params.RuleID, _ = strconv.ParseInt(v, 10, 64)
	}
	if from := q.Get("from"); from != "" {
		if t, err := time.Parse(time.RFC3339, from); err == nil {
			params.From = t
		}
	}
	if to := q.Get("to"); to != "" {
		if t, err := time.Parse(time.RFC3339, to); err == nil {
			params.To = t
		}
	}
	result, err := h.store.Search(r.Context(), params)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}

	format := q.Get("format")
	filename := fmt.Sprintf("owlmon-logs-%s", time.Now().Format("20060102-150405"))

	if format == "json" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s.json\"", filename))
		json.NewEncoder(w).Encode(result.Records)
		return
	}
	// CSV 기본
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s.csv\"", filename))
	// UTF-8 BOM (엑셀 한글 깨짐 방지)
	w.Write([]byte{0xEF, 0xBB, 0xBF})
	cw := csv.NewWriter(w)
	defer cw.Flush()
	cw.Write([]string{"timestamp", "host", "source", "level", "line"})
	for _, rec := range result.Records {
		cw.Write([]string{
			rec.Timestamp.Format(time.RFC3339),
			rec.Host,
			rec.Source,
			rec.Level,
			rec.Line,
		})
	}
}

// Sources GET /api/logs/sources — 사용 가능한 로그 소스 목록
func (h *LogHandler) Sources(w http.ResponseWriter, r *http.Request) {
	sources, err := h.store.Sources(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(sources)
}

// GetByID GET /api/logs/{id} — 단일 로그 상세 조회 (라벨링 UI용)
func (h *LogHandler) GetByID(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 id", http.StatusBadRequest)
		return
	}
	rec, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "로그를 찾을 수 없음", http.StatusNotFound)
			return
		}
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rec)
}

// Annotate POST /api/logs/{id}/annotate — 로그에 (원인, 조치) 라벨 부여
//
// 요청 body:
//
//	{ "category": "root_cause" | "action_taken" | "false_positive",
//	  "problem": "...", "solution": "...", "alert_id": 123 }
//
// JWT 미들웨어에서 username을 추출해 annotator로 기록합니다.
func (h *LogHandler) Annotate(w http.ResponseWriter, r *http.Request) {
	if h.annStore == nil {
		http.Error(w, "라벨링 기능 비활성", http.StatusServiceUnavailable)
		return
	}

	logID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 id", http.StatusBadRequest)
		return
	}

	// 대상 로그 존재 확인 + log_timestamp 가져오기
	rec, err := h.store.GetByID(r.Context(), logID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "로그를 찾을 수 없음", http.StatusNotFound)
			return
		}
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}

	var req struct {
		Category string `json:"category"`
		Problem  string `json:"problem"`
		Solution string `json:"solution"`
		AlertID  *int64 `json:"alert_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "잘못된 요청", http.StatusBadRequest)
		return
	}
	if req.Problem == "" && req.Solution == "" {
		http.Error(w, "problem 또는 solution 중 최소 하나는 필요", http.StatusBadRequest)
		return
	}

	annotator := auth.UsernameFromContext(r.Context())
	if annotator == "" {
		annotator = "anonymous"
	}

	a := &db.LogAnnotation{
		LogID:        logID,
		LogTimestamp: rec.Timestamp,
		Annotator:    annotator,
		Category:     req.Category,
		Problem:      req.Problem,
		Solution:     req.Solution,
		AlertID:      req.AlertID,
		Line:         rec.Line,
		TemplateHash: loginsight.GroupHash(rec.Line),
	}
	if err := h.annStore.Insert(r.Context(), a); err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(a)
}

// ListAnnotationsByLog GET /api/logs/{id}/annotations — 특정 로그의 라벨 목록
func (h *LogHandler) ListAnnotationsByLog(w http.ResponseWriter, r *http.Request) {
	if h.annStore == nil {
		http.Error(w, "라벨링 기능 비활성", http.StatusServiceUnavailable)
		return
	}
	logID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 id", http.StatusBadRequest)
		return
	}
	list, err := h.annStore.ListByLogID(r.Context(), logID)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	if list == nil {
		list = []db.LogAnnotation{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

// ListAnnotations GET /api/logs/annotations — 전체 라벨 목록 (학습 데이터 추출용)
func (h *LogHandler) ListAnnotations(w http.ResponseWriter, r *http.Request) {
	if h.annStore == nil {
		http.Error(w, "라벨링 기능 비활성", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	offset, _ := strconv.Atoi(q.Get("offset"))

	list, total, err := h.annStore.List(r.Context(), limit, offset)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	if list == nil {
		list = []db.LogAnnotation{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"items": list,
		"total": total,
	})
}

// DeleteAnnotation DELETE /api/logs/annotations/{id} — 라벨 삭제 (오타 수정 등)
func (h *LogHandler) DeleteAnnotation(w http.ResponseWriter, r *http.Request) {
	if h.annStore == nil {
		http.Error(w, "라벨링 기능 비활성", http.StatusServiceUnavailable)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "잘못된 id", http.StatusBadRequest)
		return
	}
	if err := h.annStore.Delete(r.Context(), id); err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
