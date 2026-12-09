// owlmon-demo — 시연용 가짜 서버 데이터. 운영 설치에는 들어가지 않는다 (별도 모듈·별도 이미지, compose profile "demo"에서만 실행).
//
//	owlmon-demo run    과거 며칠치 채우기 + 실시간 메트릭·로그 계속 보내기 (멈추면 화면에서 "연결 끊김"으로 바뀜)
//	owlmon-demo seed   과거 며칠치만 채우고 끝
//	owlmon-demo clean  demo-* 서버의 DB 기록과 Prometheus 시계열 지우기
//
// 설정은 환경변수 (괄호는 기본값 — oserver 호스트에서 바로 돌릴 때 기준):
//
//	OWLMON_DEMO_DSN     PostgreSQL (POSTGRES_DSN)
//	OWLMON_DEMO_OTLP    Collector gRPC, nginx 안 거침 (127.0.0.1:14317)
//	OWLMON_DEMO_SERVER  OWLmon 서버 API (http://127.0.0.1:8080)
//	OWLMON_DEMO_PROM    Prometheus (http://127.0.0.1:9090)
//	OWLMON_DEMO_PROM_DATA  Prometheus 데이터 폴더 — 과거 메트릭 블록을 넣을 곳 (비우면 과거 메트릭 건너뜀)
//	OWLMON_DEMO_PROMTOOL   promtool 경로 (promtool)
//	OWLMON_DEMO_DAYS    과거 며칠치 (7)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/dpm"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type config struct {
	dsn, otlp, server, prom string
	promData, promtool      string
	dpmDSN, dpmKey          string // 시연 DB 카드가 접속할 곳(서버 입장 주소)·서버의 DPM 암호 키
	siteHTTP, siteTLS       string // 가짜 사이트가 열 주소
	days                    int
	interval, backfillStep  time.Duration
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig(args []string) (config, error) {
	days, _ := strconv.Atoi(env("OWLMON_DEMO_DAYS", "7"))
	c := config{
		dsn:      env("OWLMON_DEMO_DSN", os.Getenv("POSTGRES_DSN")),
		otlp:     env("OWLMON_DEMO_OTLP", "127.0.0.1:14317"),
		server:   env("OWLMON_DEMO_SERVER", "http://127.0.0.1:8080"),
		prom:     env("OWLMON_DEMO_PROM", "http://127.0.0.1:9090"),
		promData: os.Getenv("OWLMON_DEMO_PROM_DATA"),
		promtool: env("OWLMON_DEMO_PROMTOOL", "promtool"),
		siteHTTP: env("OWLMON_DEMO_SITE_HTTP", fmt.Sprintf(":%d", sitePortHTTP)),
		siteTLS:  env("OWLMON_DEMO_SITE_TLS", fmt.Sprintf(":%d", sitePortTLS)),
	}
	c.dpmDSN = env("OWLMON_DEMO_DPM_DSN", c.dsn)
	c.dpmKey = dpmKey()
	fs := flag.NewFlagSet("owlmon-demo", flag.ContinueOnError)
	fs.IntVar(&c.days, "days", days, "과거 며칠치를 채울지 (0이면 안 채움)")
	fs.DurationVar(&c.interval, "interval", 15*time.Second, "실시간 메트릭 주기 (에이전트 기본과 같게)")
	fs.DurationVar(&c.backfillStep, "backfill-step", 15*time.Second, "과거 메트릭 간격 — 가동률 계산이 15초 간격을 기대함")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if c.dsn == "" {
		return c, errors.New("OWLMON_DEMO_DSN(또는 POSTGRES_DSN)이 비어 있음")
	}
	if c.days < 0 || c.days > 30 {
		return c, errors.New("days는 0~30")
	}
	return c, nil
}

// dpmKey — 서버가 DB 비밀번호를 푸는 키 (서버와 같은 규칙: OWLMON_DPM_KEY, 없으면 데이터 폴더의 .dpm.key)
func dpmKey() string {
	if k := os.Getenv("OWLMON_DPM_KEY"); k != "" {
		return k
	}
	if f := os.Getenv("OWLMON_DEMO_DPM_KEY_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			return string(b)
		}
		log.Printf("%s 를 못 읽음 — 데이터베이스 시연 행은 건너뜀", f)
	}
	return ""
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "사용법: owlmon-demo run|seed|clean [-days N]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	cfg, err := loadConfig(os.Args[2:])
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.dsn)
	if err != nil {
		log.Fatalf("DB 연결: %v", err)
	}
	defer pool.Close()

	switch cmd {
	case "clean":
		err = clean(ctx, pool, cfg)
	case "seed":
		err = start(ctx, pool, cfg, false)
	case "run":
		err = start(ctx, pool, cfg, true)
	default:
		err = fmt.Errorf("모르는 명령: %s", cmd)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func clean(ctx context.Context, pool *pgxpool.Pool, cfg config) error {
	n, err := cleanDB(ctx, pool)
	if err != nil {
		return err
	}
	log.Printf("DB에서 지움: %v", n)
	if err := cleanProm(ctx, cfg.prom); err != nil {
		log.Printf("Prometheus 시계열은 못 지움: %v", err)
	} else {
		log.Printf("Prometheus demo-* 시계열 지움")
	}
	log.Printf("서버는 지난 7일 본 서버 목록을 메모리에 들고 있으니 화면에서 바로 빼려면 owlmon-server를 재시작하세요")
	return nil
}

func start(ctx context.Context, pool *pgxpool.Pool, cfg config, live bool) error {
	fleet := demoFleet()
	api := newAPIClient(cfg.server)
	if err := api.waitHealthy(ctx, 3*time.Minute); err != nil {
		return err
	}
	now := time.Now()

	keys, err := enrollKeys(ctx, db.NewAgentStore(pool), fleet)
	if err != nil {
		return err
	}
	for _, h := range fleet {
		if err := api.post(ctx, "/api/agent/specs", keys[h.name], h.specs()); err != nil {
			return fmt.Errorf("스펙 전송 (%s): %w", h.name, err)
		}
	}
	log.Printf("가짜 서버 %d대 등록·스펙 전송", len(fleet))

	sites := demoSites()
	if n, err := seedEquipment(ctx, pool, sites, dpmTargetFor(cfg), dpmCipher(cfg)); err != nil {
		return fmt.Errorf("장비·도메인 등록: %w", err)
	} else {
		log.Printf("장비·도메인 등록 (새로 넣은 행): %v", n)
	}
	if n, err := seedSiteHistory(ctx, pool, sites, now); err != nil {
		log.Printf("웹사이트 점검 기록 채우기 실패: %v", err)
	} else if n > 0 {
		log.Printf("웹사이트 지난 24시간 점검 기록 %d건 추가", n)
	}

	ms, err := newMetricSender(ctx, cfg.otlp)
	if err != nil {
		return err
	}
	defer ms.close(context.Background())

	// 과거 메트릭: 이미 값이 있는 서버는 건너뜀 — 실시간을 시작하기 전에 판정해야 함
	span := time.Duration(cfg.days) * 24 * time.Hour
	backfill := metricBackfillHosts(ctx, promClient{cfg.prom}, blockBackfill{cfg.promtool, cfg.promData}, fleet, span)
	snmpBackfill := snmpNeedsBackfill(ctx, promClient{cfg.prom}, blockBackfill{cfg.promtool, cfg.promData}, span)

	var wg sync.WaitGroup
	if live {
		wg.Add(3)
		go func() { defer wg.Done(); liveMetrics(ctx, ms, fleet, cfg.interval) }()
		go func() { defer wg.Done(); _ = serveSites(ctx, cfg.siteHTTP, cfg.siteTLS, sites) }()
		go func() { defer wg.Done(); liveLogs(ctx, api, keys, fleet) }()
	}

	if cfg.days > 0 {
		from := now.Add(-span)
		if n, err := seedAlertHistory(ctx, pool, alertRowsFor(fleet, from, now)); err != nil {
			log.Printf("알림 기록 채우기 실패: %v", err)
		} else {
			log.Printf("과거 알림 기록 %d건 추가", n)
		}
		seedLogs(ctx, pool, api, keys, fleet, from, now)
		if len(backfill) > 0 {
			// 실시간 첫 값과 겹치지 않게 지금 직전까지만
			b := blockBackfill{cfg.promtool, cfg.promData}
			end := now.Add(-cfg.backfillStep)
			gen := func(times []time.Time) []metricdata.ResourceMetrics {
				out := make([]metricdata.ResourceMetrics, 0, len(backfill))
				for _, h := range backfill {
					out = append(out, h.buildMetrics(times, end))
				}
				return out
			}
			if err := b.run(ctx, gen, from, end, cfg.backfillStep); err != nil {
				log.Printf("과거 메트릭 블록 만들기 실패: %v", err)
			} else {
				log.Printf("과거 메트릭 %d대 × %d일 블록 생성 — Prometheus가 1분 안에 읽어 들임", len(backfill), cfg.days)
			}
		}
		if snmpBackfill {
			b := blockBackfill{cfg.promtool, cfg.promData}
			end := now.Add(-snmpBackfillStep)
			gen := func(times []time.Time) []metricdata.ResourceMetrics {
				return []metricdata.ResourceMetrics{buildSNMPMetrics(netFleet(), times, end)}
			}
			if err := b.run(ctx, gen, from, end, snmpBackfillStep); err != nil {
				log.Printf("네트워크 장비 과거 메트릭 블록 만들기 실패: %v", err)
			} else {
				log.Printf("네트워크 장비 %d대 × %d일 블록 생성", len(netFleet()), cfg.days)
			}
		}
	}
	if live {
		log.Printf("실시간 전송 중 (%s 간격) — 멈추려면 Ctrl+C / docker compose stop owlmon-demo", cfg.interval)
		wg.Wait()
	}
	return ctx.Err()
}

func alertRowsFor(fleet []host, from, to time.Time) []alertRow {
	var rows []alertRow
	for _, i := range incidentsBetween(fleet, from, to) {
		rows = append(rows, incidentAlerts(i)...)
	}
	return rows
}

// 네트워크 장비 과거분 간격 — 화면의 포트 속도는 rate(...[2m]) 라 1분이면 충분
const snmpBackfillStep = time.Minute

func snmpNeedsBackfill(ctx context.Context, p promClient, b blockBackfill, span time.Duration) bool {
	if span <= 0 {
		return false
	}
	if err := b.usable(); err != nil {
		return false // 서버 쪽에서 이미 이유를 남김
	}
	n, err := p.count(ctx, fmt.Sprintf(`count_over_time(snmp_device_up{device=%q}[%ds])`, netFleet()[0].name, int(span.Seconds())))
	if err != nil {
		log.Printf("네트워크 장비 기존 값 확인 실패 — 과거 메트릭 건너뜀: %v", err)
		return false
	}
	if n > 0 {
		log.Printf("네트워크 장비는 이미 값이 있어 과거 메트릭을 다시 넣지 않음 (지우려면 clean)")
	}
	return n == 0
}

func dpmTargetFor(cfg config) dpmTarget {
	t, err := parseDPMTarget(cfg.dpmDSN)
	if err != nil {
		log.Printf("OWLMON_DEMO_DPM_DSN 해석 실패 (%v) — 데이터베이스 시연 행은 건너뜀", err)
	}
	return t
}

func dpmCipher(cfg config) *dpm.Cipher {
	if cfg.dpmKey == "" {
		log.Printf("서버 DPM 키가 없어 데이터베이스 시연 행은 건너뜀 (OWLMON_DPM_KEY 또는 OWLMON_DEMO_DPM_KEY_FILE)")
		return nil
	}
	if _, err := parseDPMTarget(cfg.dpmDSN); err != nil {
		return nil
	}
	c, err := dpm.NewCipher(cfg.dpmKey)
	if err != nil {
		log.Printf("DPM 키 오류: %v", err)
		return nil
	}
	return c
}

func metricBackfillHosts(ctx context.Context, p promClient, b blockBackfill, fleet []host, span time.Duration) []host {
	if span <= 0 {
		return nil
	}
	if err := b.usable(); err != nil {
		log.Printf("과거 메트릭은 건너뜀: %v", err)
		return nil
	}
	var out []host
	for _, h := range fleet {
		n, err := p.sampleCount(ctx, h.name, span)
		if err != nil {
			log.Printf("%s 기존 값 확인 실패 — 과거 메트릭 건너뜀: %v", h.name, err)
			continue
		}
		if n > 0 {
			log.Printf("%s 은 이미 값이 있어 과거 메트릭을 다시 넣지 않음 (지우려면 clean)", h.name)
			continue
		}
		out = append(out, h)
	}
	return out
}

func liveMetrics(ctx context.Context, ms *metricSender, fleet []host, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		now := time.Now()
		for _, h := range fleet {
			if err := ms.send(ctx, h.buildMetrics([]time.Time{now}, now)); err != nil && ctx.Err() == nil {
				log.Printf("%s 메트릭 전송 실패: %v", h.name, err)
			}
		}
		if err := ms.send(ctx, buildSNMPMetrics(netFleet(), []time.Time{now}, now)); err != nil && ctx.Err() == nil {
			log.Printf("네트워크 장비 메트릭 전송 실패: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// liveLogs — 1분마다 서버당 1~2줄 (장애 연출 서버는 4줄)
func liveLogs(ctx context.Context, api *apiClient, keys map[string]string, fleet []host) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		for _, h := range fleet {
			n := 1 + int(dayHash(h.name, now, "live")%2)
			if h.trouble != troubleNone {
				n = 4
			}
			if err := api.sendLogs(ctx, keys[h.name], h.recentLogs(now, time.Minute, n)); err != nil && ctx.Err() == nil {
				log.Printf("%s 로그 전송 실패: %v", h.name, err)
			}
		}
	}
}

// seedLogs — 과거 로그는 그 서버 로그가 1시간 넘게 전 것부터 하나도 없을 때만 (다시 실행해도 두 번 안 들어가게)
func seedLogs(ctx context.Context, pool *pgxpool.Pool, api *apiClient, keys map[string]string, fleet []host, from, until time.Time) {
	total := 0
	for _, h := range fleet {
		var has bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM logs WHERE host = $1 AND timestamp < NOW() - interval '1 hour')`, h.name).Scan(&has); err != nil {
			log.Printf("%s 로그 확인 실패: %v", h.name, err)
			continue
		}
		if has {
			continue
		}
		entries := h.logsBetween(from, until.Add(-time.Minute), 10*time.Minute, 2, until)
		if err := api.sendLogs(ctx, keys[h.name], entries); err != nil {
			log.Printf("%s 과거 로그 실패: %v", h.name, err)
			continue
		}
		total += len(entries)
	}
	log.Printf("과거 로그 %d줄 추가", total)
}
