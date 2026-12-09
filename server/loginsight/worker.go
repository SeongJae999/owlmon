package loginsight

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// analyzerIface — Worker가 사용하는 분석기 인터페이스.
// 실제로는 *Analyzer, 테스트에서는 stub.
type analyzerIface interface {
	Analyze(ctx context.Context, g LogGroup) (*Insight, error)
}

// storeIface — Worker가 사용하는 저장소 인터페이스.
type storeIface interface {
	Save(ctx context.Context, ins *Insight) error
	ByTemplate(ctx context.Context, hash, host string, maxAge time.Duration) (*Insight, error)
	TouchTemplate(ctx context.Context, hash string) error
	History(ctx context.Context, hash, host string) (time.Time, int, error)
	PastCases(ctx context.Context, hash string, n int) ([]PastCase, error)
}

const pastCasesPerGroup = 3

// Worker — log_insights 백그라운드 워커.
// 매 Interval마다 Tick()을 실행해 지난 tick 이후 들어온 ERROR/WARN 로그를 분석.
type Worker struct {
	cfg      Config
	pool     *pgxpool.Pool
	analyzer analyzerIface
	store    storeIface

	// Notify — 연속 실패/복구 시 호출 (nil이면 알림 없음). 화면 배지만으론 장애를 못 알아채서 메일로 통지.
	Notify func(severity, subject, body string)

	mu     sync.Mutex
	health Health
	fails  int

	lastID int64 // 마지막으로 확정한 logs.id — Tick 고루틴에서만 접근
}

const alertAfterFails = 3

// Health — 워커 최근 성공/실패 시각. LLM 장애가 로그에만 묻히지 않도록 status API로 노출.
type Health struct {
	LastSuccessAt *time.Time `json:"last_success_at"`
	LastErrorAt   *time.Time `json:"last_error_at"`
}

// Failing — 마지막 실패가 마지막 성공보다 최근이면 장애 상태.
func (h Health) Failing() bool {
	return h.LastErrorAt != nil && (h.LastSuccessAt == nil || h.LastErrorAt.After(*h.LastSuccessAt))
}

// Health — 현재 상태 스냅샷.
func (w *Worker) Health() Health {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.health
}

func (w *Worker) record(err error) {
	now := time.Now()
	w.mu.Lock()
	var send func()
	if err != nil {
		w.health.LastErrorAt = &now
		w.fails++
		if w.fails == alertAfterFails && w.Notify != nil {
			body := fmt.Sprintf("AI 로그 분석이 %d회 연속 실패했습니다.\n복구될 때까지 새 로그 패턴이 분석되지 않습니다.\n\n오류: %v", w.fails, err)
			send = func() { w.Notify("warning", "[주의] AI 로그 분석 중단 — 연속 실패", body) }
		}
	} else {
		w.health.LastSuccessAt = &now
		if w.fails >= alertAfterFails && w.Notify != nil {
			send = func() {
				w.Notify("info", "[복구] AI 로그 분석 재개", "AI 로그 분석이 정상화되었습니다.")
			}
		}
		w.fails = 0
	}
	w.mu.Unlock()
	if send != nil {
		send()
	}
}

// New — Worker 생성. pool/analyzer/store가 nil이면 Start가 no-op.
func New(cfg Config, pool *pgxpool.Pool, analyzer analyzerIface, store storeIface) *Worker {
	return &Worker{cfg: cfg, pool: pool, analyzer: analyzer, store: store}
}

// Start — 백그라운드 고루틴으로 워커 시작.
// 비활성/의존성 부재 시 즉시 반환 (정상 동작).
// ctx 취소 시 종료.
func (w *Worker) Start(ctx context.Context) {
	if !w.cfg.Enabled || w.pool == nil || w.analyzer == nil || w.store == nil {
		log.Printf("[loginsight] 비활성 (enabled=%v pool=%v analyzer=%v store=%v)",
			w.cfg.Enabled, w.pool != nil, w.analyzer != nil, w.store != nil)
		return
	}
	if err := EnsureTables(ctx, w.pool); err != nil {
		log.Printf("[loginsight] EnsureTables 실패: %v", err)
		return
	}
	log.Printf("[loginsight] 워커 시작 (interval=%s window=%s cacheTTL=%s)",
		w.cfg.Interval, w.cfg.Window, w.cfg.CacheTTL)
	go w.loop(ctx)
}

func (w *Worker) loop(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()

	// 첫 실행은 30초 지연 (서버 부팅 직후 부하 분산)
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	w.runTick(ctx)

	for {
		select {
		case <-ctx.Done():
			log.Printf("[loginsight] 워커 종료")
			return
		case <-ticker.C:
			w.runTick(ctx)
		}
	}
}

func (w *Worker) runTick(ctx context.Context) {
	start := time.Now()
	n, err := w.Tick(ctx)
	if err != nil {
		log.Printf("[loginsight] tick 실패: %v (소요 %s)", err, time.Since(start))
		w.record(err)
		return
	}
	if n > 0 {
		log.Printf("[loginsight] tick 완료 — %d건 분석 (소요 %s)", n, time.Since(start))
	}
}

// Tick — 1회 사이클. fetch → cluster → processGroups.
// 외부 호출 가능 (테스트/디버그).
func (w *Worker) Tick(ctx context.Context) (int, error) {
	lines, err := w.fetchRecentLogs(ctx)
	if err != nil {
		return 0, err
	}
	if len(lines) == 0 {
		return 0, nil
	}
	groups := Cluster(lines, w.cfg.SamplesPerGroup)
	return w.processGroups(ctx, groups)
}

// processGroups — 그룹 리스트를 받아 4중 필터(rate limit·캐시·예산) 적용하며 분석.
// 외부 fetch와 분리해 단위 테스트가 쉽도록 함.
func (w *Worker) processGroups(ctx context.Context, groups []LogGroup) (int, error) {
	groups = rateLimit(groups, w.cfg.PerHostPerMin, w.cfg.Window)
	budget := w.cfg.MaxLLMCallsPerTick
	if budget <= 0 {
		budget = len(groups)
	}
	analyzed := 0
	for _, g := range groups {
		if budget <= 0 {
			break
		}
		// 조회 실패(라벨 테이블 없음 등)는 사례 없이 분석
		g.PastCases, _ = w.store.PastCases(ctx, g.TemplateHash, pastCasesPerGroup)
		cached, _ := w.store.ByTemplate(ctx, g.TemplateHash, g.HostName, w.cfg.CacheTTL)
		// 해설이 바뀌었거나 꺼졌거나, 분석 뒤 운영자가 새 라벨을 남겼으면 옛 분석을 재사용하지 않는다
		if cached != nil && errCodeCacheOK(cached.ErrCodeSig) && w.sameModel(cached.ModelName) &&
			(len(g.PastCases) == 0 || !g.PastCases[0].CreatedAt.After(cached.CreatedAt)) {
			_ = w.store.TouchTemplate(ctx, g.TemplateHash)
			continue
		}
		if first, n, err := w.store.History(ctx, g.TemplateHash, g.HostName); err == nil {
			g.FirstSeenAt, g.PriorAnalyses = first, n
		}
		ins, err := w.analyzer.Analyze(ctx, g)
		if err != nil {
			log.Printf("[loginsight] Analyze 실패 (host=%s hash=%s): %v",
				g.HostName, g.TemplateHash, err)
			w.record(err)
			continue
		}
		if err := w.store.Save(ctx, ins); err != nil {
			log.Printf("[loginsight] Save 실패: %v", err)
			w.record(err)
			continue
		}
		w.record(nil)
		analyzed++
		budget--
	}
	return analyzed, nil
}

const fetchLimit = 5000

// fetchRecentLogs — 지난 tick 이후 들어온 ERROR/WARN 등 로그 조회.
// timestamp(에이전트가 읽은 시각) 창으로 자르면 늦게 도착한 줄(WAL 재전송·flush 지연)과
// tick이 Interval보다 오래 걸린 구간이 빠져서 id 커서로 이어 읽는다.
func (w *Worker) fetchRecentLogs(ctx context.Context) ([]LogLine, error) {
	levels := make([]string, len(w.cfg.SeverityFilter))
	for i, s := range w.cfg.SeverityFilter {
		levels[i] = strings.ToLower(s)
	}
	// 30초 지난 줄까지만 확정 — 진행 중인 INSERT가 커밋 전이라 더 작은 id를 건너뛰는 것 방지
	var hi int64
	if err := w.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(id), 0) FROM logs WHERE created_at < NOW() - interval '30 seconds'`).Scan(&hi); err != nil {
		return nil, err
	}
	if w.lastID == 0 {
		// 첫 tick: Window 이전 줄은 이미 본 것으로 간주
		if err := w.pool.QueryRow(ctx,
			`SELECT COALESCE(MAX(id), 0) FROM logs WHERE created_at < NOW() - $1 * interval '1 second'`,
			w.cfg.Window.Seconds()).Scan(&w.lastID); err != nil {
			return nil, err
		}
	}
	rows, err := w.pool.Query(ctx, `
		SELECT id, host, line
		FROM logs
		WHERE id > $1 AND id <= $2
		  AND LOWER(level) = ANY($3)
		ORDER BY id
		LIMIT $4`,
		w.lastID, hi, levels, fetchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LogLine
	for rows.Next() {
		var l LogLine
		if err := rows.Scan(&l.ID, &l.HostName, &l.Message); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == fetchLimit {
		w.lastID = out[len(out)-1].ID // 한도에 걸리면 남은 줄은 다음 tick에 이어 읽음
	} else {
		w.lastID = max(w.lastID, hi)
	}
	return out, nil
}

// rateLimit — Layer 2 필터: 호스트당 (perHostPerMin × windowMin) 그룹만 통과.
func rateLimit(groups []LogGroup, perHostPerMin int, window time.Duration) []LogGroup {
	if perHostPerMin <= 0 {
		return groups
	}
	windowMin := int(window / time.Minute)
	if windowMin < 1 {
		windowMin = 1
	}
	perHostMax := perHostPerMin * windowMin

	seen := map[string]int{}
	out := make([]LogGroup, 0, len(groups))
	for _, g := range groups {
		if seen[g.HostName] >= perHostMax {
			continue
		}
		seen[g.HostName]++
		out = append(out, g)
	}
	return out
}

// sameModel — 모델을 바꾼 뒤에는 이전 모델의 분석을 재사용하지 않는다.
func (w *Worker) sameModel(cached string) bool {
	m, ok := w.analyzer.(interface{ ModelName() string })
	return !ok || m.ModelName() == cached
}
