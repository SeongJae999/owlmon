package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type alertRow struct {
	at                              time.Time
	host, category, sev, subj, body string
}

// incidentAlerts — 서버 checker(alert/checker.go checkCPU·checkMetric)가 남기는 것과 같은 제목·본문으로 위험/복구 한 쌍.
// CPU는 기준 이상이 5분 이어질 때만 위험이라 시작 5분 뒤에 나가고 제목·본문에 지속 조건이 붙음
func incidentAlerts(i incident) []alertRow {
	rec := 50 + float64(int(i.peak*10)%300)/10 // 복구 시점 값 — 보기 좋은 정상 범위
	if i.category == "memory" {
		return []alertRow{
			{i.start.Add(time.Minute), i.host, i.category, "critical",
				fmt.Sprintf("[위험] %s 메모리 %.1f%%", i.host, i.peak),
				fmt.Sprintf("호스트: %s\n항목: 메모리 사용률\n현재 값: %.1f%%\n임계값: %.0f%%\n\n즉시 확인이 필요합니다.", i.host, i.peak, 95.0)},
			{i.end().Add(time.Minute), i.host, i.category, "info",
				fmt.Sprintf("[복구] %s 메모리 정상 복구 (%.1f%%)", i.host, rec),
				fmt.Sprintf("호스트: %s\n항목: 메모리 사용률\n현재 값: %.1f%%\n\n정상 범위로 돌아왔습니다.", i.host, rec)},
		}
	}
	const sustainMin = 5 // 서버 알림 설정 기본값
	const crit = 90.0
	return []alertRow{
		{i.start.Add(sustainMin * time.Minute), i.host, i.category, "critical",
			fmt.Sprintf("[위험] %s CPU %.1f%% (%d분 이상 지속)", i.host, i.peak, sustainMin),
			fmt.Sprintf("호스트: %s\n항목: CPU 사용률\n상태: %.0f%% 이상이 %d분 이상 지속 (최근 %d분 최저 %.1f%%)\n임계값: %.0f%%\n\n짧은 급증이 아니라 계속 높은 상태입니다. 즉시 확인이 필요합니다.", i.host, crit, sustainMin, sustainMin, i.peak, crit)},
		{i.end().Add(time.Minute), i.host, i.category, "info",
			fmt.Sprintf("[복구] %s CPU 정상 복구 (%.1f%%)", i.host, rec),
			fmt.Sprintf("호스트: %s\n항목: CPU 사용률\n최근 %d분 최저 값: %.1f%%\n\n정상 범위로 돌아왔습니다.", i.host, sustainMin, rec)},
	}
}

// seedAlertHistory — 과거 시각이 필요해 스토어(AlertHistoryStore.Save는 sent_at=NOW())가 아니라 SQL로 직접.
// 같은 서버·제목·시각이 이미 있으면 넣지 않음 (다시 실행해도 안전)
func seedAlertHistory(ctx context.Context, pool *pgxpool.Pool, rows []alertRow) (int, error) {
	n := 0
	for _, r := range rows {
		if !isDemoName(r.host) {
			return n, fmt.Errorf("시연 서버가 아닌 알림: %s", r.host)
		}
		tag, err := pool.Exec(ctx, `
			INSERT INTO alert_history (sent_at, host, category, severity, subject, body)
			SELECT $1, $2, $3, $4, $5, $6
			WHERE NOT EXISTS (SELECT 1 FROM alert_history WHERE host = $2 AND subject = $5 AND sent_at = $1)`,
			r.at, r.host, r.category, r.sev, r.subj, r.body)
		if err != nil {
			return n, err
		}
		n += int(tag.RowsAffected())
	}
	return n, nil
}

// cleanTargets — 시연 서버(demo-*) 흔적을 지우는 SQL. 표가 없으면(옛 DB) 건너뛰도록 to_regclass로 감쌈.
// logs를 지우면 log_rule_matches·log_annotations는 FK로 같이 지워진다 (init.sql ON DELETE CASCADE)
var cleanTargets = []struct{ table, where string }{
	{"log_insights", "host_name LIKE 'demo-%'"},
	{"log_annotations", "log_id IN (SELECT id FROM logs WHERE host LIKE 'demo-%')"}, // FK 없음 — logs보다 먼저
	{"logs", "host LIKE 'demo-%'"},
	{"log_rule_matches", "host LIKE 'demo-%'"},
	{"alert_history", "host LIKE 'demo-%'"},
	{"agent_specs", "host_name LIKE 'demo-%'"},
	{"agents", "name LIKE 'demo-%'"},
	{"agent_enroll_tokens", "name LIKE 'demo-%' AND created_by = '" + demoTokenBy + "'"},
	{"assets", "host_name LIKE 'demo-%'"},
	{"racks", "name LIKE 'demo-%'"}, // assets 다음 — 서버가 장비 남은 랙은 못 지우게 하므로 같은 순서
	{"snmp_devices", "name LIKE 'demo-%'"},
	{"synthetic_monitors", "name LIKE 'demo-%'"}, // synthetic_results 는 FK로 같이
	{"ssl_domains", "domain LIKE 'demo-%'"},
	{"dpm_instances", "name LIKE 'demo-%'"}, // dpm_instance_metrics·dpm_query_stats 는 FK로 같이
}

func cleanDB(ctx context.Context, pool *pgxpool.Pool) (map[string]int64, error) {
	out := map[string]int64{}
	for _, t := range cleanTargets {
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", "public."+t.table).Scan(&exists); err != nil {
			return out, err
		}
		if !exists {
			continue
		}
		tag, err := pool.Exec(ctx, "DELETE FROM "+t.table+" WHERE "+t.where)
		if err != nil {
			return out, fmt.Errorf("%s: %w", t.table, err)
		}
		out[t.table] = tag.RowsAffected()
	}
	return out, nil
}

// cleanProm — Prometheus 관리 API로 demo-* 시계열 삭제. --web.enable-admin-api 가 켜진 Prometheus에서만
// (docker-compose.demo.yml). 꺼져 있으면 오류를 돌려주고, 시계열은 보존 기간(30일)이 지나야 사라진다.
func cleanProm(ctx context.Context, promURL string) error {
	base := strings.TrimRight(promURL, "/")
	q := url.Values{"match[]": {`{host_name=~"demo-.*"}`, `{device=~"demo-.*"}`}}
	for _, p := range []string{"/api/v1/admin/tsdb/delete_series?" + q.Encode(), "/api/v1/admin/tsdb/clean_tombstones"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+p, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return fmt.Errorf("%s: HTTP %d %s (관리 API가 꺼져 있으면 docker-compose.demo.yml 로 Prometheus를 띄우세요)", p, resp.StatusCode, strings.TrimSpace(string(msg)))
		}
	}
	return nil
}
