package main

import (
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestEquipment_이름은_모두_demo_접두어(t *testing.T) {
	var names []string
	for _, d := range netFleet() {
		names = append(names, d.name)
	}
	for _, s := range demoSites() {
		names = append(names, s.domain())
		if s.monitor != "" {
			names = append(names, s.monitor)
		}
	}
	for _, d := range demoDPM(dpmTarget{host: "localhost", port: 5433}) {
		names = append(names, d.name)
	}
	racks, _ := demoRacks()
	for _, r := range racks {
		names = append(names, r[0])
	}
	seen := map[string]bool{}
	for _, n := range names {
		if !isDemoName(n) {
			t.Errorf("demo- 로 시작하지 않음: %s", n)
		}
		if seen[n] {
			t.Errorf("중복: %s", n)
		}
		seen[n] = true
	}
}

// 랙 자리 — 이름이 감시 중인 서버·장비와 같아야 상태 색이 붙고, 같은 랙에서 U가 겹치면 안 됨
func TestRacks_자리_겹침없음(t *testing.T) {
	known := map[string]bool{}
	for _, h := range demoFleet() {
		known[h.name] = true
	}
	for _, d := range netFleet() {
		known[d.name] = true
	}
	racks, slots := demoRacks()
	inRack := map[string]bool{}
	for _, r := range racks {
		inRack[r[0]] = true
	}
	used := map[string]string{}
	for _, s := range slots {
		if !known[s.name] || !inRack[s.rack] || s.ip == "" {
			t.Errorf("모르는 이름·랙: %+v", s)
		}
		if s.unit < 1 || s.unit+s.size-1 > 42 {
			t.Errorf("랙 밖: %+v", s)
		}
		for u := s.unit; u < s.unit+s.size; u++ {
			k := s.rack + "/" + string(rune('0'+u/10)) + string(rune('0'+u%10))
			if o, ok := used[k]; ok {
				t.Errorf("%s U%d 에 %s 와 겹침", s.name, u, o)
			}
			used[k] = s.name
		}
	}
}

// 서버가 30초마다 직접 폴링하므로 실제 장비가 있을 수 없는 문서용 대역이어야 함
func TestSNMP_IP는_문서용_대역(t *testing.T) {
	doc := netip.MustParsePrefix("198.51.100.0/24")
	for _, d := range netFleet() {
		if !doc.Contains(netip.MustParseAddr(d.ip)) {
			t.Errorf("%s %s 는 198.51.100.0/24 가 아님", d.name, d.ip)
		}
	}
}

// 사이트·도메인은 외부 DNS에 묻지 않는 .localhost 뿐
func TestSites_도메인은_localhost(t *testing.T) {
	for _, s := range demoSites() {
		if !strings.HasSuffix(s.domain(), ".localhost") {
			t.Errorf("%s", s.domain())
		}
	}
	for _, d := range demoDPM(dpmTarget{host: "postgres", port: 5432}) {
		if d.host != "postgres" && !strings.HasSuffix(d.host, ".localhost") {
			t.Errorf("DB %s 의 주소 %s", d.name, d.host)
		}
	}
}

func TestClean_장비_도메인_표도_지움(t *testing.T) {
	want := map[string]bool{"snmp_devices": false, "synthetic_monitors": false, "ssl_domains": false, "dpm_instances": false, "racks": false, "assets": false}
	at := map[string]int{}
	for i, c := range cleanTargets {
		at[c.table] = i
		if _, ok := want[c.table]; ok {
			want[c.table] = true
		}
		if !strings.Contains(c.where, "'demo-%'") {
			t.Errorf("%s 조건에 demo- 가 없음: %s", c.table, c.where)
		}
	}
	for k, ok := range want {
		if !ok {
			t.Errorf("clean 이 %s 를 안 지움", k)
		}
	}
	if at["assets"] > at["racks"] {
		t.Error("랙은 자산을 지운 뒤에 지워야 함")
	}
}

// SNMP 메트릭 — 서버(prom.SNMPStatusAll)가 찾는 이름, 카운터는 줄지 않고 기울기가 속도와 맞음
func TestSNMP_카운터와_속도가_맞음(t *testing.T) {
	for _, d := range netFleet() {
		for _, f := range d.ifaces {
			for _, out := range []bool{false, true} {
				prev := f.ifCounter(testNow, out)
				for i := 1; i <= 120; i++ {
					t1 := testNow.Add(time.Duration(i) * time.Minute)
					c := f.ifCounter(t1, out)
					if c < prev {
						t.Fatalf("%s %s 카운터가 줄어듦", d.name, f.name)
					}
					got := float64(c-prev) / 60
					want := f.ifRate(t1.Add(-30*time.Second), out)
					if want > 0 && (got < want*0.97 || got > want*1.03) {
						t.Fatalf("%s %s 속도 %.0f, 기대 %.0f", d.name, f.name, got, want)
					}
					if bps := got * 8 / 1e6; bps > f.speedMbps {
						t.Fatalf("%s %s 회선 속도 넘음: %.0fMbps", d.name, f.name, bps)
					}
					prev = c
				}
			}
		}
	}
}

func TestSNMP_응답없음1대_사용률높은회선1개(t *testing.T) {
	down, busy := 0, 0
	for _, d := range netFleet() {
		if d.down {
			down++
			if d.upAt(testNow, testNow) || !d.upAt(testNow.Add(-3*time.Hour), testNow) {
				t.Errorf("%s: 지금은 응답 없음, 3시간 전엔 정상이어야 함", d.name)
			}
		}
		for _, f := range d.ifaces {
			if f.ifRate(testNow, false)*8/1e6 > 0.85*f.speedMbps {
				busy++
			}
		}
	}
	if down != 1 || busy != 1 {
		t.Errorf("응답 없음 %d대, 사용률 85%% 넘는 회선 %d개 (기대 1, 1)", down, busy)
	}
}

func TestSNMP_OpenMetrics_라벨(t *testing.T) {
	var b strings.Builder
	rm := buildSNMPMetrics(netFleet(), []time.Time{testNow.Add(-time.Minute), testNow}, testNow)
	if err := writeOpenMetrics(&b, []metricdata.ResourceMetrics{rm}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`snmp_device_up{device="demo-core-sw-01",device_descr="Cisco IOS Software, C9500 Software (CAT9K_IOSXE), Version 17.9.4",device_ip="198.51.100.1",device_type="switch",host_name="demo-batch-01",job="owlmon-agent",service_name="owlmon-agent",service_version="0.1.0"} 1 `,
		`snmp_device_up{device="demo-sw-3f-01",device_descr="",`,
		`snmp_switch_if_in_bytes_total{device="demo-edge-rt-01",device_ip="198.51.100.254",device_type="switch",host_name="demo-batch-01",if_index="1",if_name="GigabitEthernet0/0/0",`,
		`snmp_device_response_ms_milliseconds{`, `snmp_device_uptime_seconds{`, `snmp_switch_if_oper_up{`, `snmp_switch_if_out_bytes_total{`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("없음: %s", want)
		}
	}
	if strings.Contains(out, `device="demo-sw-3f-01",device_ip="198.51.100.13",device_type="switch",host_name="demo-batch-01",if_index`) {
		t.Error("응답 없는 장비는 포트 값이 없어야 함")
	}
}

func TestSites_인증서_만료일_섞임(t *testing.T) {
	sites := demoSites()
	certs, err := siteCerts(sites, testNow)
	if err != nil {
		t.Fatal(err)
	}
	var expired, d7, d30, ok int
	for _, s := range sites {
		c, err := x509.ParseCertificate(certs[s.domain()].Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		if c.Subject.CommonName != s.domain() {
			t.Errorf("CN %s", c.Subject.CommonName)
		}
		// 서버(ssl/checker.go)와 같은 분류: 0 이하 만료, 7 이하, 30 이하
		days := int(c.NotAfter.Sub(testNow).Hours() / 24)
		switch {
		case days <= 0:
			expired++
		case days <= 7:
			d7++
		case days <= 30:
			d30++
		default:
			ok++
		}
	}
	if expired < 1 || d7 < 1 || d30 < 1 || ok < 3 {
		t.Errorf("만료 %d, 7일 %d, 30일 %d, 정상 %d", expired, d7, d30, ok)
	}
}

func TestSites_정상_다운_응답(t *testing.T) {
	srv := httptest.NewServer(siteHandler(demoSites()))
	defer srv.Close()
	get := func(host string) int {
		req, _ := http.NewRequest("GET", srv.URL, nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := get("demo-www.localhost:18080"); c != 200 {
		t.Errorf("정상 사이트 %d", c)
	}
	if c := get("demo-support.localhost:18080"); c != 503 {
		t.Errorf("다운 사이트 %d", c)
	}
	if c := get("example.com"); c != 404 {
		t.Errorf("모르는 사이트 %d", c)
	}
	var slow, fast bool
	for _, s := range demoSites() {
		l := s.latency(testNow)
		slow = slow || (s.kind == siteSlow && l > 3*time.Second && l < 10*time.Second) // 상황판 느림 3초, 서버 제한 10초
		fast = fast || (s.kind == siteOK && l < time.Second)
	}
	if !slow || !fast {
		t.Error("느린 사이트는 3~10초, 정상은 1초 안")
	}
}

func TestSites_과거기록_다운은_최근만(t *testing.T) {
	for _, s := range demoSites() {
		if s.kind != siteDown {
			continue
		}
		rs := s.history(testNow.Add(-24*time.Hour), testNow)
		fail := 0
		for _, r := range rs {
			if !r.ok {
				fail++
				if r.at.Before(testNow.Add(-siteDownFor)) {
					t.Fatalf("다운 전 시각에 실패: %s", r.at)
				}
			}
		}
		if len(rs) != 24*60 || fail != int(siteDownFor/time.Minute) {
			t.Errorf("기록 %d건, 실패 %d건", len(rs), fail)
		}
	}
}

func TestParseDPMTarget(t *testing.T) {
	got, err := parseDPMTarget("postgres://owlmon:p%40ss@localhost:5433/owlmon?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if got != (dpmTarget{host: "localhost", port: 5433, user: "owlmon", password: "p@ss"}) {
		t.Errorf("%+v", got)
	}
	if _, err := parseDPMTarget("host=x user=y"); err == nil {
		t.Error("URL 형식이 아니면 오류")
	}
}

// compose(oserver)에서 서버 컨테이너가 가짜 사이트를 찾는 별칭 — 하나라도 빠지면 그 이름은 바깥 DNS에 물음
func TestCompose_별칭이_도메인과_같음(t *testing.T) {
	b, err := os.ReadFile("../docker-compose.demo.yml")
	if err != nil {
		t.Skip("저장소 밖에서 실행")
	}
	hosts := []string{}
	for _, s := range demoSites() {
		hosts = append(hosts, s.domain())
	}
	for _, d := range demoDPM(dpmTarget{host: "postgres"}) {
		if strings.HasSuffix(d.host, ".localhost") {
			hosts = append(hosts, d.host)
		}
	}
	for _, h := range hosts {
		if !strings.Contains(string(b), "- "+h+"\n") {
			t.Errorf("docker-compose.demo.yml 별칭에 %s 없음", h)
		}
	}
}

// 같은 응답 시간(2.5초)이라도 사이트별 기준에 따라 한쪽은 느림, 한쪽은 정상 — 서버 화면이 쓰는 '응답 > 기준' 규칙 그대로
func TestSites_사이트별_느림기준(t *testing.T) {
	by := map[string]site{}
	for _, s := range demoSites() {
		by[s.sub] = s
	}
	strict, lenient := by["demo-strict"], by["demo-lenient"]
	for _, s := range []site{strict, lenient} {
		if s.monitor == "" || s.latency(testNow) != 2500*time.Millisecond {
			t.Fatalf("%s: 응답 2.5초 고정이어야 함", s.sub)
		}
	}
	ms := int(strict.latency(testNow).Milliseconds())
	if !(ms > strict.slowThreshold()) || ms > lenient.slowThreshold() {
		t.Errorf("응답 %dms: 깐깐 기준 %d(느림), 느긋 기준 %d(정상)이어야 함", ms, strict.slowThreshold(), lenient.slowThreshold())
	}
	if by["demo-www"].slowThreshold() != 3000 {
		t.Error("기준을 안 정한 사이트는 3000")
	}
}
