package main

import (
	"math"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// 네트워크 장비 — 에이전트의 SNMP 프록시(agent/snmp/exporter.go)와 같은 이름·라벨로 Collector에 보낸다.
// 서버 화면(/api/snmp/status)은 이 snmp_* 시계열로 상태·포트 트래픽을 그린다.
//
// 장비 IP는 문서용 대역(198.51.100.0/24, RFC 5737)이라 실제 장비가 없다. 서버도 30초마다 이 IP로 직접 폴링하지만
// 한 번도 응답받은 적 없는 장비의 서버 폴링 실패는 판정 근거로 쓰지 않으므로(snmp.Poller.Up) 화면은 이 값을 따른다.
const (
	mSNMPUp      = "snmp.device.up"
	mSNMPUptime  = "snmp.device.uptime"
	mSNMPRespMs  = "snmp.device.response_ms"
	mSNMPIfUp    = "snmp.switch.if.oper_up"
	mSNMPIfIn    = "snmp.switch.if.in_bytes"
	mSNMPIfOut   = "snmp.switch.if.out_bytes"
	snmpProxy    = "demo-batch-01" // SNMP를 대신 수집하는 에이전트가 깔린 서버 (시계열의 host_name)
	snmpDownFor  = 2 * time.Hour   // 응답 없음 장비가 끊긴 지 이만큼 — 그 전 과거분은 정상
	snmpCommunit = "demo-public"   // 서버 직접 폴링이 쓸 값 (실제 장비 없음)
)

func init() {
	promNames[mSNMPUp] = "snmp_device_up"
	promNames[mSNMPUptime] = "snmp_device_uptime_seconds"
	promNames[mSNMPRespMs] = "snmp_device_response_ms_milliseconds"
	promNames[mSNMPIfUp] = "snmp_switch_if_oper_up"
	promNames[mSNMPIfIn] = "snmp_switch_if_in_bytes_total"
	promNames[mSNMPIfOut] = "snmp_switch_if_out_bytes_total"
}

type netIf struct {
	index     int
	name      string
	speedMbps float64
	util      float64 // 평균 사용률 (0~1, 수신 기준). 0 이면 꺼진 포트
}

type netDevice struct {
	name, ip, descr string
	bootDaysAgo     float64
	ifaces          []netIf
	down            bool // 지금 응답 없음 (snmpDownFor 전부터)
}

func netFleet() []netDevice {
	return []netDevice{
		{"demo-core-sw-01", "198.51.100.1", "Cisco IOS Software, C9500 Software (CAT9K_IOSXE), Version 17.9.4", 212, []netIf{
			{1, "TenGigabitEthernet1/0/1", 10000, 0.42}, {2, "TenGigabitEthernet1/0/2", 10000, 0.31},
			{3, "TenGigabitEthernet1/0/3", 10000, 0.18}, {4, "TenGigabitEthernet1/0/4", 10000, 0.22},
			{5, "TenGigabitEthernet1/0/5", 10000, 0}}, false},
		{"demo-dist-sw-01", "198.51.100.2", "Cisco IOS Software, C9300 Software (CAT9K_IOSXE), Version 17.6.5", 148, []netIf{
			{1, "GigabitEthernet1/0/1", 1000, 0.35}, {2, "GigabitEthernet1/0/2", 1000, 0.21},
			{3, "GigabitEthernet1/0/3", 1000, 0.12}, {49, "TenGigabitEthernet1/1/1", 10000, 0.09}}, false},
		{"demo-dist-sw-02", "198.51.100.3", "Cisco IOS Software, C9300 Software (CAT9K_IOSXE), Version 17.6.5", 148, []netIf{
			{1, "GigabitEthernet1/0/1", 1000, 0.28}, {2, "GigabitEthernet1/0/2", 1000, 0.17},
			{3, "GigabitEthernet1/0/3", 1000, 0}, {49, "TenGigabitEthernet1/1/1", 10000, 0.07}}, false},
		{"demo-sw-3f-01", "198.51.100.13", "HPE Aruba 2930F-48G Switch, revision WC.16.10", 61, []netIf{
			{1, "1", 1000, 0.08}, {2, "2", 1000, 0.05}, {49, "49", 1000, 0.11}}, true},
		{"demo-sw-4f-01", "198.51.100.14", "HPE Aruba 2930F-48G Switch, revision WC.16.10", 61, []netIf{
			{1, "1", 1000, 0.09}, {2, "2", 1000, 0.06}, {49, "49", 1000, 0.14}}, false},
		// 인터넷 회선 1G — 업무시간에 90% 넘게 참 (회선 사용률 높음)
		{"demo-edge-rt-01", "198.51.100.254", "Cisco IOS XE Software, ISR4331 (X86_64_LINUX_IOSD-UNIVERSALK9-M), Version 17.3.6", 97, []netIf{
			{1, "GigabitEthernet0/0/0", 1000, 0.91}, {2, "GigabitEthernet0/0/1", 1000, 0.33}}, false},
		{"demo-fw-01", "198.51.100.253", "FortiGate-200F v7.2.8,build1639", 97, []netIf{
			{1, "wan1", 1000, 0.52}, {2, "internal1", 1000, 0.44}, {3, "dmz", 1000, 0.13}}, false},
		{"demo-ap-1f-01", "198.51.100.31", "Aruba AP-515, ArubaOS 8.10.0.9", 33, []netIf{{1, "bond0", 1000, 0.06}}, false},
		{"demo-ap-2f-01", "198.51.100.32", "Aruba AP-515, ArubaOS 8.10.0.9", 33, []netIf{{1, "bond0", 1000, 0.08}}, false},
		{"demo-ap-3f-01", "198.51.100.33", "Aruba AP-515, ArubaOS 8.10.0.9", 33, []netIf{{1, "bond0", 1000, 0.05}}, false},
	}
}

// 카운터 원점 — 값이 너무 커지지 않게 (64비트 카운터 흉내)
var counterEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, kst)

const (
	dayPeriod = 24 * time.Hour
	wobble    = 37 * time.Minute
)

// ifRate — 수신(out=false)/송신 바이트/초. 업무시간(오후 2시) 봉우리 + 짧은 출렁임. 꺼진 포트는 0
func (f netIf) amp(out bool) (r0, a, b float64) {
	if f.util == 0 {
		return 0, 0, 0
	}
	u := f.util
	if out {
		u *= 0.55
	}
	r0 = u * f.speedMbps * 1e6 / 8
	a, b = 0.35, 0.08
	if f.util > 0.85 { // 거의 꽉 찬 회선은 출렁임이 작게 (1G를 넘지 않게)
		a, b = 0.06, 0.03
	}
	return
}

func phase(t time.Time, period time.Duration, peak time.Duration) float64 {
	return 2 * math.Pi * float64(t.Sub(counterEpoch)-peak) / float64(period)
}

// ifRate — 순간 속도. ifCounter 의 도함수라 둘이 늘 맞는다
func (f netIf) ifRate(t time.Time, out bool) float64 {
	r0, a, b := f.amp(out)
	return r0 * (1 + a*math.Cos(phase(t, dayPeriod, 14*time.Hour)) + b*math.Cos(phase(t, wobble, 0)))
}

// ifCounter — 누적 바이트. 속도를 시간으로 적분한 식이라 과거분·실시간·재시작 어디서 계산해도 같은 값 (줄지 않음)
func (f netIf) ifCounter(t time.Time, out bool) int64 {
	r0, a, b := f.amp(out)
	if r0 == 0 {
		return 0
	}
	sec := t.Sub(counterEpoch).Seconds()
	P, Q := dayPeriod.Seconds(), wobble.Seconds()
	v := r0 * (sec + a*P/(2*math.Pi)*(math.Sin(phase(t, dayPeriod, 14*time.Hour))+1) + b*Q/(2*math.Pi)*(math.Sin(phase(t, wobble, 0))+1))
	return int64(v)
}

func (d netDevice) upAt(t, now time.Time) bool {
	return !d.down || t.Before(now.Add(-snmpDownFor))
}

func snmpResource() *resource.Resource {
	return resource.NewWithAttributes(semconv.SchemaURL,
		semconv.ServiceName("owlmon-agent"),
		semconv.ServiceVersion("0.1.0"),
		semconv.HostName(snmpProxy),
	)
}

// buildSNMPMetrics — 장비 전체의 times 시각 값 (에이전트 RegisterMetrics 와 같은 모양)
func buildSNMPMetrics(devs []netDevice, times []time.Time, now time.Time) metricdata.ResourceMetrics {
	var up, uptime, ifUp []metricdata.DataPoint[float64]
	var resp, in, out []metricdata.DataPoint[int64]
	for _, d := range devs {
		boot := counterEpoch.Add(-time.Duration(d.bootDaysAgo * float64(dayPeriod)))
		for _, t := range times {
			ok := d.upAt(t, now)
			descr := d.descr
			if !ok {
				descr = "" // 응답 실패 때 에이전트는 sysDescr 를 비워 보냄
			}
			base := attribute.NewSet(
				attribute.String("device", d.name), attribute.String("device_ip", d.ip),
				attribute.String("device_type", "switch"), attribute.String("device_descr", descr))
			v, ms := 0.0, int64(3000)
			upSec := 0.0
			if ok {
				v, ms = 1, int64(4+math.Abs(noise(d.name, "resp", t))*14)
				// 가동 시간은 시연 시작 기준이 아니라 장비별 부팅 시각부터 (counterEpoch 앞 bootDaysAgo일)
				upSec = t.Sub(boot).Seconds()
			}
			up = append(up, metricdata.DataPoint[float64]{Attributes: base, Time: t, Value: v})
			uptime = append(uptime, metricdata.DataPoint[float64]{Attributes: base, Time: t, Value: upSec})
			resp = append(resp, metricdata.DataPoint[int64]{Attributes: base, Time: t, Value: ms})
			if !ok {
				continue // 응답 없는 장비는 포트 값이 없음
			}
			for _, f := range d.ifaces {
				a := attribute.NewSet(
					attribute.String("device", d.name), attribute.String("device_ip", d.ip),
					attribute.String("device_type", "switch"),
					attribute.String("if_name", f.name), attribute.Int("if_index", f.index))
				o := 0.0
				if f.util > 0 {
					o = 1
				}
				ifUp = append(ifUp, metricdata.DataPoint[float64]{Attributes: a, Time: t, Value: o})
				in = append(in, metricdata.DataPoint[int64]{Attributes: a, StartTime: counterEpoch, Time: t, Value: f.ifCounter(t, false)})
				out = append(out, metricdata.DataPoint[int64]{Attributes: a, StartTime: counterEpoch, Time: t, Value: f.ifCounter(t, true)})
			}
		}
	}
	counter := func(name string, pts []metricdata.DataPoint[int64]) metricdata.Metrics {
		return metricdata.Metrics{Name: name, Unit: "By", Data: metricdata.Sum[int64]{
			DataPoints: pts, Temporality: metricdata.CumulativeTemporality, IsMonotonic: true}}
	}
	return metricdata.ResourceMetrics{
		Resource: snmpResource(),
		ScopeMetrics: []metricdata.ScopeMetrics{{
			Scope: instrumentation.Scope{Name: "owlmon.agent.snmp"},
			Metrics: []metricdata.Metrics{
				f64(mSNMPUp, "", up),
				f64(mSNMPUptime, "s", uptime),
				i64(mSNMPRespMs, "ms", resp),
				f64(mSNMPIfUp, "", ifUp),
				counter(mSNMPIfIn, in),
				counter(mSNMPIfOut, out),
			},
		}},
	}
}
