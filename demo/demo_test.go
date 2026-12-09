package main

import (
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// 평일 오후 2시 (KST) — 업무시간 봉우리
var testNow = time.Date(2026, 12, 8, 14, 0, 0, 0, kst)

func fleetByName() map[string]host {
	m := map[string]host{}
	for _, h := range demoFleet() {
		m[h.name] = h
	}
	return m
}

func TestFleet_이름은_모두_demo_접두어_중복없음(t *testing.T) {
	f := demoFleet()
	if len(f) < 10 || len(f) > 20 {
		t.Fatalf("서버 수 %d — 10~20대여야 함", len(f))
	}
	seen := map[string]bool{}
	for _, h := range f {
		if !isDemoName(h.name) || seen[h.name] {
			t.Errorf("이름 %q: 접두어 없음 또는 중복", h.name)
		}
		seen[h.name] = true
	}
}

func TestFleet_장애서버만_기준을_넘음(t *testing.T) {
	for _, h := range demoFleet() {
		cpu, mem := h.cpuPercent(testNow, testNow), h.memPercent(testNow, testNow)
		var disk float64
		for _, m := range h.mounts {
			disk = max(disk, h.diskPercent(m, testNow, testNow))
		}
		_, inc := h.incidentOn(kstDay(testNow))
		switch h.trouble {
		case troubleCPU:
			if cpu < 90 {
				t.Errorf("%s CPU %.1f — 위험(90) 이상이어야 함", h.name, cpu)
			}
		case troubleCPUSpike:
			// testNow 는 정각이라 급증 구간 안 — 구간 밖(5분 뒤)은 정상 범위. 급증 자체는 TestFleet_짧은급증 에서
			if c := h.cpuPercent(testNow.Add(5*time.Minute), testNow); c >= 90 {
				t.Errorf("%s CPU %.1f — 급증 구간 밖이라 정상이어야 함", h.name, c)
			}
		case troubleDiskWarn:
			if disk < 85 || disk >= 90 {
				t.Errorf("%s 디스크 %.1f — 경고 구간(85~90)이어야 함", h.name, disk)
			}
		default:
			if !inc && (cpu >= 90 || mem >= 95 || disk >= 85) {
				t.Errorf("%s 정상 서버인데 cpu=%.1f mem=%.1f disk=%.1f", h.name, cpu, mem, disk)
			}
		}
	}
}

func TestFleet_역할별_모양이_다름(t *testing.T) {
	f := fleetByName()
	night := time.Date(2026, 12, 8, 3, 0, 0, 0, kst)
	web, batch := f["demo-web-01"], f["demo-batch-01"]
	if !(web.cpuPercent(testNow, testNow) > web.cpuPercent(night, testNow)) {
		t.Error("웹은 낮이 새벽보다 바빠야 함")
	}
	if !(batch.cpuPercent(night, testNow) > batch.cpuPercent(testNow, testNow)+40) {
		t.Error("배치는 새벽에 크게 치솟아야 함")
	}
	if db := f["demo-db-01"]; db.memPercent(night, testNow) < 70 {
		t.Error("DB는 메모리가 늘 높아야 함")
	}
}

func TestNoise_같은_입력은_같은_값(t *testing.T) {
	a, b := noise("demo-web-01", "cpu", testNow), noise("demo-web-01", "cpu", testNow)
	if a != b || a < -1 || a > 1 {
		t.Fatalf("noise %v %v", a, b)
	}
	if noise("demo-web-01", "cpu", testNow.Add(15*time.Second)) == a && noise("demo-web-02", "cpu", testNow) == a {
		t.Error("시각·서버가 바뀌어도 늘 같은 값")
	}
}

func TestIncidents_그래프와_알림기록이_맞음(t *testing.T) {
	f := demoFleet()
	from := testNow.AddDate(0, 0, -14)
	incs := incidentsBetween(f, from, testNow)
	if len(incs) == 0 {
		t.Fatal("2주 동안 지난 장애가 하나도 없음 — 알림 기록이 비어 보임")
	}
	byName := fleetByName()
	for _, i := range incs {
		if !i.end().Before(testNow) || i.start.Before(from) {
			t.Errorf("범위 밖 %+v", i)
		}
		h := byName[i.host]
		mid := i.start.Add(i.dur / 2)
		v, limit := h.cpuPercent(mid, testNow), 90.0
		if i.category == "memory" {
			v, limit = h.memPercent(mid, testNow), 95
		}
		if v < limit {
			t.Errorf("%s %s 장애 중 값 %.1f < 기준 %.0f", i.host, i.category, v, limit)
		}
		rows := incidentAlerts(i)
		if len(rows) != 2 || !strings.HasPrefix(rows[0].subj, "[위험] "+i.host) || !strings.HasPrefix(rows[1].subj, "[복구] "+i.host) {
			t.Errorf("알림 제목 %+v", rows)
		}
	}
	// 날짜만으로 정해짐 — 다시 넣어도 같은 시각
	again := incidentsBetween(f, from, testNow)
	if len(again) != len(incs) || again[0] != incs[0] {
		t.Error("같은 범위인데 결과가 다름")
	}
}

func TestBuildMetrics_에이전트와_같은_이름_단위(t *testing.T) {
	h := fleetByName()["demo-db-01"]
	times := []time.Time{testNow, testNow.Add(15 * time.Second)}
	rm := h.buildMetrics(times, testNow)
	want := map[string]string{
		mCPU: "%", mMemPct: "%", mMemUsed: "By", mDiskPct: "%", mDiskUsed: "By", mDiskTot: "By",
		mNetRx: "", mNetTx: "", mInfo: "",
	}
	got := rm.ScopeMetrics[0].Metrics
	if len(got) != len(want) {
		t.Fatalf("메트릭 %d개, 기대 %d", len(got), len(want))
	}
	for _, m := range got {
		if u, ok := want[m.Name]; !ok || u != m.Unit {
			t.Errorf("%s 단위 %q", m.Name, m.Unit)
		}
	}
	if v, ok := rm.Resource.Set().Value("host.name"); !ok || v.AsString() != "demo-db-01" {
		t.Error("resource host.name 없음")
	}
	disk := got[3].Data.(metricdata.Gauge[float64]).DataPoints
	if len(disk) != len(times)*len(h.mounts) {
		t.Errorf("디스크 점 %d개", len(disk))
	}
	if mp, _ := disk[1].Attributes.Value("mountpoint"); mp.AsString() != "/var/lib/postgresql" {
		t.Errorf("mountpoint %q", mp.AsString())
	}
}

func TestBackfillTimes_묶음(t *testing.T) {
	from := testNow.Add(-time.Hour)
	chunks := backfillTimes(from, testNow, 15*time.Second, 100)
	n := 0
	for _, c := range chunks {
		n += len(c)
		if len(c) > 100 {
			t.Error("묶음이 너무 큼")
		}
	}
	if n != 240 || !chunks[0][0].Equal(from) || !chunks[len(chunks)-1][len(chunks[len(chunks)-1])-1].Before(testNow) {
		t.Errorf("점 %d개", n)
	}
}

func TestLogs_정해진_줄_수준(t *testing.T) {
	for _, h := range demoFleet() {
		es := h.logsBetween(testNow.Add(-time.Hour), testNow, 10*time.Minute, 2, testNow)
		if len(es) != 12 {
			t.Fatalf("%s 로그 %d줄", h.name, len(es))
		}
		for _, e := range es {
			if e.Host != h.name || e.Line == "" || (e.Level != "INFO" && e.Level != "WARN" && e.Level != "ERROR") {
				t.Errorf("%+v", e)
			}
		}
		if again := h.logsBetween(testNow.Add(-time.Hour), testNow, 10*time.Minute, 2, testNow); again[5] != es[5] {
			t.Error("같은 시각인데 다른 줄")
		}
	}
}

func TestClean_시연서버만_지움(t *testing.T) {
	for _, c := range cleanTargets {
		if !strings.Contains(c.where, "'demo-%'") {
			t.Errorf("%s 조건에 demo- 접두어가 없음: %s", c.table, c.where)
		}
	}
}

func TestRecentLogs_미래시각_없음(t *testing.T) {
	h := fleetByName()["demo-db-02"]
	es := h.recentLogs(testNow, time.Minute, 4)
	if len(es) != 4 {
		t.Fatalf("%d줄", len(es))
	}
	for _, e := range es {
		ts, _ := time.Parse(time.RFC3339, e.Timestamp)
		if !ts.Before(testNow) || ts.Before(testNow.Add(-time.Minute)) {
			t.Errorf("시각 %s 가 지난 1분 밖", e.Timestamp)
		}
	}
}

func TestOpenMetrics_Collector와_같은_이름_라벨(t *testing.T) {
	h := fleetByName()["demo-db-01"]
	times := []time.Time{testNow, testNow.Add(15 * time.Second)}
	var b strings.Builder
	if err := writeOpenMetrics(&b, []metricdata.ResourceMetrics{h.buildMetrics(times, testNow)}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if !strings.HasSuffix(out, "# EOF\n") {
		t.Error("# EOF 로 끝나야 함")
	}
	// 개발 스택 Prometheus에서 Collector가 만든 시계열 라벨 그대로
	for _, want := range []string{
		`system_cpu_usage_percent{host_name="demo-db-01",job="owlmon-agent",service_name="owlmon-agent",service_version="0.1.0"} `,
		`system_disk_usage_percent{device="/dev/sdb1",host_name="demo-db-01",job="owlmon-agent",mountpoint="/var/lib/postgresql",service_name="owlmon-agent",service_version="0.1.0"} `,
		`owlmon_agent_info{host_ip="10.10.2.11",host_name="demo-db-01",job="owlmon-agent",service_name="owlmon-agent",service_version="0.1.0"} 1 `,
		`system_network_rx_bytes_per_second{host_name="demo-db-01",interface="ens192",`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("없음: %s", want)
		}
	}
	// 이름 묶음이 섞이지 않음 + 시계열마다 시각 순
	seenTypes, last := map[string]bool{}, ""
	lastTS := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(line, "# TYPE ") {
			n := strings.Fields(line)[2]
			if seenTypes[n] {
				t.Errorf("%s 묶음이 두 번 나옴", n)
			}
			seenTypes[n], last = true, n
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, last+"{") {
			t.Fatalf("묶음 밖 줄: %s", line)
		}
		f := strings.Fields(line)
		series, ts := f[0], f[2]
		if p, ok := lastTS[series]; ok && p >= ts {
			t.Errorf("시각 순서 틀림: %s", line)
		}
		lastTS[series] = ts
	}
	if want := len(h.buildMetrics(times, testNow).ScopeMetrics[0].Metrics); len(seenTypes) != want {
		t.Errorf("이름 %d개, 기대 %d", len(seenTypes), want)
	}
}

func TestDayChunks_UTC_0시로_자름(t *testing.T) {
	from := time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC)
	until := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	cs := dayChunks(from, until)
	if len(cs) != 3 || !cs[0][0].Equal(from) || !cs[0][1].Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) || !cs[2][1].Equal(until) {
		t.Errorf("%v", cs)
	}
}

// 짧은 급증 서버: 하루 동안 기준(90) 이상이 2~3분은 이어지지만 5분 연속은 한 번도 없음 — 5분 지속 기준이면 알림이 없어야 함
func TestFleet_짧은급증(t *testing.T) {
	h := fleetByName()["demo-was-04"]
	if h.trouble != troubleCPUSpike {
		t.Fatal("demo-was-04 가 짧은 급증 서버가 아님")
	}
	var run, longest time.Duration
	for at := testNow; at.Before(testNow.Add(24 * time.Hour)); at = at.Add(15 * time.Second) {
		if h.cpuPercent(at, testNow) >= 90 {
			run += 15 * time.Second
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	if longest < 2*time.Minute || longest >= 5*time.Minute {
		t.Fatalf("기준 이상 최장 연속 %v — 2분 이상 5분 미만이어야 함", longest)
	}
}
