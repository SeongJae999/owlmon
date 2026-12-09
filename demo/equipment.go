package main

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seongJae/owlmon/server/dpm"
)

// 장비 메뉴(네트워크 장비·웹사이트·SSL·데이터베이스·랙)의 등록 행. 화면 API는 관리자 로그인이 필요해서 DB에 바로 넣는다.
// 서버 쪽 감시 루프가 목록을 다시 읽는 주기: SNMP 30초, 웹사이트·DB 5분, SSL 6시간(또는 화면의 '지금 점검')
// 모든 이름은 demoPrefix 로 시작 — clean 이 그걸로 지운다.

const (
	sitePortHTTP = 18080
	sitePortTLS  = 18443
)

// dpmTarget — 서버가 접속할 Postgres (서버 입장의 주소). 시연 DB 카드가 '정상'이 되려면 실제로 접속돼야 해서
// OWLmon 자기 DB를 가리킨다 (읽기만 함 — pg_stat_* 조회).
type dpmTarget struct {
	host, user, password string
	port                 int
}

func parseDPMTarget(dsn string) (dpmTarget, error) {
	u, err := url.Parse(dsn)
	if err != nil || u.Host == "" {
		return dpmTarget{}, fmt.Errorf("DSN 형식이 아님")
	}
	pw, _ := u.User.Password()
	port := 5432
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil {
			return dpmTarget{}, err
		}
	}
	return dpmTarget{host: u.Hostname(), port: port, user: u.User.Username(), password: pw}, nil
}

type dpmRow struct {
	name, host, database string
	port                 int
}

// demoDPM — 정상 2개(서버가 실제로 접속) + 연결 오류 1개 (demo-gw-db.localhost:5432 — 아무것도 안 열려 있는 루프백)
func demoDPM(t dpmTarget) []dpmRow {
	return []dpmRow{
		{"demo-인사DB", t.host, "owlmon", t.port},
		{"demo-ERP-DB", t.host, "postgres", t.port},
		{"demo-그룹웨어DB", "demo-gw-db.localhost", "groupware", 5432},
	}
}

type rackSlot struct {
	name, rack, ip, desc string
	unit, size           int
}

// demoRacks — 랙 2개. 이름은 서버·장비 이름과 같아야 랙 화면이 실시간 상태 색을 붙인다
func demoRacks() (racks [][2]string, slots []rackSlot) {
	racks = [][2]string{{"demo-A랙", "본사 2층 서버실"}, {"demo-B랙", "본사 2층 서버실"}}
	a, b := "demo-A랙", "demo-B랙"
	ip := map[string]string{}
	for _, h := range demoFleet() {
		ip[h.name] = h.ip
	}
	for _, d := range netFleet() {
		ip[d.name] = d.ip
	}
	slot := func(name, rack, desc string, unit, size int) rackSlot {
		return rackSlot{name, rack, ip[name], desc, unit, size}
	}
	slots = []rackSlot{
		slot("demo-edge-rt-01", a, "인터넷 라우터 ISR4331", 42, 1),
		slot("demo-fw-01", a, "방화벽 FortiGate-200F", 41, 1),
		slot("demo-core-sw-01", a, "코어 스위치 C9500", 40, 1),
		slot("demo-dist-sw-01", a, "분배 스위치 C9300", 38, 1),
		slot("demo-web-01", a, "웹 서버", 30, 1),
		slot("demo-web-02", a, "웹 서버", 29, 1),
		slot("demo-web-03", a, "웹 서버", 28, 1),
		slot("demo-was-01", a, "WAS", 25, 2),
		slot("demo-was-02", a, "WAS", 23, 2),
		slot("demo-was-03", a, "WAS", 21, 2),
		slot("demo-was-04", a, "WAS (CPU 짧은 급증)", 19, 2),
		slot("demo-db-01", a, "DB 서버 (주)", 16, 2),
		slot("demo-db-02", a, "DB 서버 (보조)", 14, 2),
		slot("demo-dist-sw-02", b, "분배 스위치 C9300", 40, 1),
		slot("demo-batch-01", b, "배치 서버", 30, 2),
		slot("demo-batch-02", b, "배치 서버", 28, 2),
		slot("demo-file-01", b, "파일 서버", 24, 2),
		slot("demo-mail-01", b, "메일 서버", 21, 1),
		slot("demo-backup-01", b, "백업 서버 (스토리지)", 10, 4),
	}
	return racks, slots
}

type seedCounts map[string]int64

// seedEquipment — 이미 있는 이름은 건드리지 않음 (다시 켜도 두 번 안 들어감, 화면에서 고친 값 유지)
func seedEquipment(ctx context.Context, pool *pgxpool.Pool, sites []site, target dpmTarget, cipher *dpm.Cipher) (seedCounts, error) {
	n := seedCounts{}
	exec := func(table, sql string, args ...any) error {
		tag, err := pool.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
		n[table] += tag.RowsAffected()
		return nil
	}
	for _, d := range netFleet() {
		if err := exec("snmp_devices", `INSERT INTO snmp_devices (name, ip, community, port)
			SELECT $1, $2, $3, 161 WHERE NOT EXISTS (SELECT 1 FROM snmp_devices WHERE name = $1)`,
			d.name, d.ip, snmpCommunit); err != nil {
			return n, err
		}
	}
	for _, s := range sites {
		if err := exec("ssl_domains", `INSERT INTO ssl_domains (domain, port, memo) VALUES ($1, $2, $3)
			ON CONFLICT (domain) DO NOTHING`, s.domain(), sitePortTLS, s.memo); err != nil {
			return n, err
		}
		if s.monitor == "" {
			continue
		}
		u := fmt.Sprintf("http://%s:%d/", s.domain(), sitePortHTTP)
		// 서버 기동 때 하는 것과 같은 식 — 서버를 아직 새로 안 띄운 DB에서도 칸이 있게
		if err := exec("synthetic_monitors", `ALTER TABLE synthetic_monitors ADD COLUMN IF NOT EXISTS slow_ms INT NOT NULL DEFAULT 3000`); err != nil {
			return n, err
		}
		if err := exec("synthetic_monitors", `INSERT INTO synthetic_monitors (name, url, interval_seconds, timeout_seconds, slow_ms)
			SELECT $1, $2, 60, 10, $3 WHERE NOT EXISTS (SELECT 1 FROM synthetic_monitors WHERE name = $1)`, s.monitor, u, s.slowThreshold()); err != nil {
			return n, err
		}
	}
	if cipher != nil {
		enc, err := cipher.Encrypt(target.password)
		if err != nil {
			return n, err
		}
		for _, d := range demoDPM(target) {
			if err := exec("dpm_instances", `INSERT INTO dpm_instances (name, db_type, host, port, username, password_enc, database)
				SELECT $1, 'postgres', $2, $3, $4, $5, $6 WHERE NOT EXISTS (SELECT 1 FROM dpm_instances WHERE name = $1)`,
				d.name, d.host, d.port, target.user, enc, d.database); err != nil {
				return n, err
			}
		}
	}
	racks, slots := demoRacks()
	for _, r := range racks {
		if err := exec("racks", `INSERT INTO racks (name, room, height) VALUES ($1, $2, 42) ON CONFLICT (name) DO NOTHING`, r[0], r[1]); err != nil {
			return n, err
		}
	}
	for _, s := range slots {
		if err := exec("assets", `INSERT INTO assets (host_name, ip, location, description, purchase_date, warranty_expires, notes, rack, rack_unit, rack_size)
			VALUES ($1, $2, '본사 2층 서버실', $3, DATE '2023-03-02', DATE '2028-03-01', '시연용', $4, $5, $6)
			ON CONFLICT (host_name) DO NOTHING`, s.name, s.ip, s.desc, s.rack, s.unit, s.size); err != nil {
			return n, err
		}
	}
	return n, nil
}

type synthResult struct {
	ok     bool
	code   int
	ms     int
	errMsg string
	at     time.Time
}

// siteHistory — 지난 기간의 1분 간격 점검 기록 (가동률·평균 응답 시간용). 다운 사이트는 siteDownFor 전부터 실패
func (s site) history(from, until time.Time) []synthResult {
	var out []synthResult
	for t := from.Truncate(time.Minute); t.Before(until); t = t.Add(time.Minute) {
		if t.Before(from) {
			continue
		}
		r := synthResult{ok: true, code: 200, ms: int(s.latency(t).Milliseconds()), at: t}
		if s.kind == siteDown && !t.Before(until.Add(-siteDownFor)) {
			r = synthResult{ok: false, code: 503, ms: r.ms, errMsg: "응답 코드 불일치 (기대: 200, 실제: 503)", at: t}
		}
		out = append(out, r)
	}
	return out
}

// seedSiteHistory — 그 감시에 기록이 하나도 없을 때만 지난 24시간 (서버 통계가 24시간 창)
func seedSiteHistory(ctx context.Context, pool *pgxpool.Pool, sites []site, now time.Time) (int64, error) {
	var total int64
	for _, s := range sites {
		if s.monitor == "" {
			continue
		}
		var id int64
		var has bool
		err := pool.QueryRow(ctx, `SELECT m.id, EXISTS (SELECT 1 FROM synthetic_results r WHERE r.monitor_id = m.id)
			FROM synthetic_monitors m WHERE m.name = $1`, s.monitor).Scan(&id, &has)
		if err != nil {
			return total, fmt.Errorf("%s: %w", s.monitor, err)
		}
		if has {
			continue
		}
		rs := s.history(now.Add(-24*time.Hour), now.Add(-time.Minute))
		ok, code, ms, errs, at := make([]bool, len(rs)), make([]int32, len(rs)), make([]int32, len(rs)), make([]string, len(rs)), make([]time.Time, len(rs))
		for i, r := range rs {
			ok[i], code[i], ms[i], errs[i], at[i] = r.ok, int32(r.code), int32(r.ms), r.errMsg, r.at
		}
		tag, err := pool.Exec(ctx, `INSERT INTO synthetic_results (monitor_id, success, status_code, response_time_ms, error, checked_at)
			SELECT $1, * FROM unnest($2::bool[], $3::int[], $4::int[], $5::text[], $6::timestamptz[])`, id, ok, code, ms, errs, at)
		if err != nil {
			return total, fmt.Errorf("%s 기록: %w", s.monitor, err)
		}
		total += tag.RowsAffected()
	}
	return total, nil
}
