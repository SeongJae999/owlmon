package main

import (
	"hash/fnv"
	"math"
	"strings"
	"time"
)

// 시연용 가짜 서버. 이름은 모두 demoPrefix로 시작한다 — 지우기(clean)가 이 접두어로만 찾으므로 바꾸지 말 것.
const demoPrefix = "demo-"

type role string

const (
	roleWeb    role = "web"
	roleWAS    role = "was"
	roleDB     role = "db"
	roleBatch  role = "batch"
	roleFile   role = "file"
	roleMail   role = "mail"
	roleBackup role = "backup"
)

type mount struct {
	path, device string
	totalGB      float64
	baseUsed     float64 // 시작 사용률 (%)
	growPerDay   float64 // 하루 증가량 (%p) — 디스크 예측 화면에 기울기가 보이게
}

// trouble — 시연 중 경고·장애로 보일 서버
type trouble string

const (
	troubleNone     trouble = ""
	troubleCPU      trouble = "cpu"       // CPU 기준(90%) 넘김 → 위험
	troubleDiskWarn trouble = "disk_warn" // 디스크 경고(85%) 구간
	// 10분마다 2분 30초만 기준을 넘었다 내려옴 — 5분 이어지지 않아 CPU 위험 알림이 없어야 하는 서버
	troubleCPUSpike trouble = "cpu_spike"
)

type host struct {
	name    string
	role    role
	ip      string
	cores   int
	memGB   int
	mounts  []mount
	iface   string
	trouble trouble
}

// demoFleet — 13대. 역할마다 값 모양이 다르다 (웹: 업무시간 봉우리, DB: 메모리 높게 평탄, 배치: 새벽 급증 등)
func demoFleet() []host {
	sys := func(gb, used, grow float64) mount { return mount{"/", "/dev/sda2", gb, used, grow} }
	return []host{
		{"demo-web-01", roleWeb, "10.10.1.11", 4, 8, []mount{sys(80, 41, 0.05)}, "eth0", troubleNone},
		{"demo-web-02", roleWeb, "10.10.1.12", 4, 8, []mount{sys(80, 44, 0.05)}, "eth0", troubleNone},
		{"demo-web-03", roleWeb, "10.10.1.13", 4, 8, []mount{sys(80, 39, 0.05)}, "eth0", troubleNone},
		{"demo-was-01", roleWAS, "10.10.1.21", 8, 16, []mount{sys(100, 52, 0.08)}, "eth0", troubleNone},
		{"demo-was-02", roleWAS, "10.10.1.22", 8, 16, []mount{sys(100, 49, 0.08)}, "eth0", troubleNone},
		{"demo-was-03", roleWAS, "10.10.1.23", 8, 16, []mount{sys(100, 55, 0.08)}, "eth0", troubleNone},
		{"demo-was-04", roleWAS, "10.10.1.24", 8, 16, []mount{sys(100, 50, 0.08)}, "eth0", troubleCPUSpike},
		{"demo-db-01", roleDB, "10.10.2.11", 16, 64, []mount{sys(100, 38, 0.02), {"/var/lib/postgresql", "/dev/sdb1", 1000, 61, 0.15}}, "ens192", troubleNone},
		{"demo-db-02", roleDB, "10.10.2.12", 16, 64, []mount{sys(100, 40, 0.02), {"/var/lib/postgresql", "/dev/sdb1", 1000, 58, 0.15}}, "ens192", troubleCPU},
		{"demo-batch-01", roleBatch, "10.10.3.11", 8, 32, []mount{sys(100, 45, 0.03), {"/data", "/dev/sdb1", 2000, 63, 0.2}}, "ens192", troubleNone},
		{"demo-batch-02", roleBatch, "10.10.3.12", 8, 32, []mount{sys(100, 47, 0.03), {"/data", "/dev/sdb1", 2000, 87, 0.4}}, "ens192", troubleDiskWarn},
		{"demo-file-01", roleFile, "10.10.3.21", 4, 16, []mount{sys(100, 35, 0.01), {"/srv/share", "/dev/sdb1", 4000, 71, 0.1}}, "ens192", troubleNone},
		{"demo-mail-01", roleMail, "10.10.4.11", 4, 8, []mount{sys(200, 57, 0.06)}, "eth0", troubleNone},
		{"demo-backup-01", roleBackup, "10.10.4.21", 4, 16, []mount{sys(100, 30, 0.01), {"/backup", "/dev/sdb1", 8000, 66, 0.12}}, "ens192", troubleNone},
	}
}

func isDemoName(name string) bool { return strings.HasPrefix(name, demoPrefix) }

// noise — (서버, 메트릭, 시각)마다 늘 같은 -1~1 값. 과거값을 다시 넣어도 같은 시각엔 같은 값이라
// Prometheus가 "같은 시각 다른 값"으로 거부하지 않는다.
func noise(host, metric string, t time.Time) float64 {
	h := fnv.New64a()
	h.Write([]byte(host))
	h.Write([]byte{0})
	h.Write([]byte(metric))
	var b [8]byte
	u := uint64(t.Unix())
	for i := range b {
		b[i] = byte(u >> (8 * i))
	}
	h.Write(b[:])
	return float64(h.Sum64()%20001)/10000 - 1
}

var kst = time.FixedZone("KST", 9*3600)

// hourOfDay — 한국 시간 기준 0~24 (소수)
func hourOfDay(t time.Time) float64 {
	k := t.In(kst)
	return float64(k.Hour()) + float64(k.Minute())/60
}

func isWeekend(t time.Time) bool {
	wd := t.In(kst).Weekday()
	return wd == time.Saturday || wd == time.Sunday
}

// officeCurve — 업무시간(9~18시) 봉우리 0~1, 점심(12~13시) 살짝 꺼짐, 주말은 30%
func officeCurve(t time.Time) float64 {
	h := hourOfDay(t)
	v := 0.0
	if h >= 7 && h <= 21 {
		v = math.Sin((h - 7) / 14 * math.Pi)
	}
	if h >= 12 && h < 13 {
		v *= 0.8
	}
	if isWeekend(t) {
		v *= 0.3
	}
	return v
}

// nightBatch — 새벽 2~4시 1, 그 앞뒤 30분은 경사
func nightBatch(t time.Time) float64 {
	h := hourOfDay(t)
	switch {
	case h >= 2 && h < 4:
		return 1
	case h >= 1.5 && h < 2:
		return (h - 1.5) * 2
	case h >= 4 && h < 4.5:
		return (4.5 - h) * 2
	}
	return 0
}

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

// troubleRamp — 장애 서버가 지금 시각 기준 ramp 시간 전부터 서서히 나빠져 지금은 다 나빠진 상태 (0~1).
// 지금 기준이라 언제 시연해도 "방금 터진 장애"로 보인다.
func troubleRamp(t, now time.Time, ramp time.Duration) float64 {
	d := now.Sub(t)
	if d <= 0 {
		return 1
	}
	if d >= ramp {
		return 0
	}
	return 1 - float64(d)/float64(ramp)
}

// 짧은 급증 서버 — 10분 주기의 앞 2분 30초가 급증 구간 (5분 지속 기준에 못 미침)
const (
	spikePeriod = 10 * time.Minute
	spikeLen    = 150 * time.Second
)

func spikeOn(t time.Time) bool {
	return time.Duration(t.Unix()%int64(spikePeriod/time.Second))*time.Second < spikeLen
}

// cpuPercent — now는 "지금" 시각 (장애 연출 기준), t는 값의 시각
func (h host) cpuPercent(t, now time.Time) float64 {
	n := noise(h.name, "cpu", t)
	var v float64
	switch h.role {
	case roleWeb:
		v = 8 + 37*officeCurve(t) + 4*n
	case roleWAS:
		v = 12 + 43*officeCurve(t) + 5*n
	case roleDB:
		v = 18 + 25*officeCurve(t) + 30*nightBatch(t) + 4*n
	case roleBatch:
		v = 5 + 80*nightBatch(t) + 3*n
	case roleFile:
		v = 4 + 10*officeCurve(t) + 2*n
	case roleMail:
		v = 6 + 12*officeCurve(t) + 3*n
	case roleBackup:
		v = 3 + 55*nightBatch(t) + 2*n
	}
	if h.trouble == troubleCPU {
		r := troubleRamp(t, now, 90*time.Minute)
		v = v*(1-r) + (94+2.5*n)*r
	}
	if h.trouble == troubleCPUSpike && spikeOn(t) {
		v = 93 + 2.5*n // 순간값은 기준(90)을 넘지만 곧 내려옴
	}
	if i, ok := h.incidentAt(t, "cpu"); ok {
		v = i.peak + 0.8*n
	}
	return clamp(v, 0.5, 99.5)
}

func (h host) memPercent(t, now time.Time) float64 {
	n := noise(h.name, "mem", t)
	var v float64
	switch h.role {
	case roleWeb:
		v = 38 + 12*officeCurve(t) + 2*n
	case roleWAS:
		v = 55 + 15*officeCurve(t) + 2*n
	case roleDB:
		v = 78 + 4*officeCurve(t) + 1.5*n // 버퍼 캐시가 메모리를 늘 많이 잡음
	case roleBatch:
		v = 30 + 40*nightBatch(t) + 2*n
	case roleFile, roleBackup:
		v = 25 + 5*officeCurve(t) + 2*n
	case roleMail:
		v = 48 + 6*officeCurve(t) + 2*n
	}
	if h.trouble == troubleCPU {
		r := troubleRamp(t, now, 90*time.Minute)
		v = v*(1-r) + (88+1.5*n)*r
	}
	if i, ok := h.incidentAt(t, "memory"); ok {
		v = i.peak + 0.3*n
	}
	return clamp(v, 1, 99)
}

// diskPercent — 날마다 조금씩 늘다가 (now 기준 days 전에서 baseUsed) 지금 값에 닿는다
func (h host) diskPercent(m mount, t, now time.Time) float64 {
	days := now.Sub(t).Hours() / 24
	v := m.baseUsed - m.growPerDay*days + 0.05*noise(h.name, "disk"+m.path, t)
	if h.role == roleBackup && m.path != "/" {
		v += 4 * nightBatch(t) // 백업이 새벽에 쌓였다가 정리
	}
	return clamp(v, 1, 99)
}

func (h host) netBytesPerSec(t time.Time) (rx, tx float64) {
	n := noise(h.name, "net", t)
	o, nb := officeCurve(t), nightBatch(t)
	const mb = 1 << 20
	switch h.role {
	case roleWeb:
		rx, tx = (0.3+4*o)*mb, (1+18*o)*mb
	case roleWAS:
		rx, tx = (0.5+8*o)*mb, (0.5+6*o)*mb
	case roleDB:
		rx, tx = (0.5+5*o+3*nb)*mb, (1+10*o+20*nb)*mb
	case roleBatch:
		rx, tx = (0.1+30*nb)*mb, (0.1+8*nb)*mb
	case roleFile:
		rx, tx = (0.2+6*o)*mb, (0.3+9*o)*mb
	case roleMail:
		rx, tx = (0.1+1.5*o)*mb, (0.1+1*o)*mb
	case roleBackup:
		rx, tx = (0.05+60*nb)*mb, (0.05+1*nb)*mb
	}
	f := 1 + 0.1*n
	return rx * f, tx * f
}
