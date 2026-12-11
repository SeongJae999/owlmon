// Package syslog는 네트워크 장비가 보내는 syslog(UDP)와 SNMP 트랩(v1·v2c)을 받아 로그로 저장한다.
// 인증이 없는(약한) 프로토콜이라 네트워크 장비·장비 목록(자산)에 등록된 IP에서 온 것만 받는다.
package syslog

import (
	"context"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/seongJae/owlmon/server/db"
)

const (
	flushEvery = 2 * time.Second
	flushSize  = 500
	maxLine    = 4096
	// shortcut: 장비 하나가 폭주하면 DB가 같이 바빠짐 — 장비별 초당 상한, 넘친 줄은 버림
	perDevicePerSec = 200
)

// Receiver — Lookup은 보낸 IP의 장비 이름 (없으면 버림), Save는 모은 로그 저장
type Receiver struct {
	Addr   string
	Lookup func(ip string) (string, bool)
	Mask   func(string) string
	Save   func(ctx context.Context, recs []db.LogRecord) error
	// Community — 트랩만: 그 IP 장비에 설정된 community. 빈 값(자산·미설정)이면 community를 보지 않음
	Community func(ip string) string

	mu      sync.Mutex
	buf     []db.LogRecord
	rate    map[string]int
	rateAt  time.Time
	unknown map[string]time.Time // 모르는 IP·틀린 community — 한 시간에 한 번만 기록
}

// Run은 ctx가 끝날 때까지 받는다.
func (r *Receiver) Run(ctx context.Context) error {
	conn, err := net.ListenPacket("udp", r.Addr)
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); conn.Close() }()
	go r.flushLoop(ctx)
	log.Printf("[syslog] UDP %s 수신 시작 (네트워크 장비·장비 목록에 등록된 IP만)", r.Addr)
	b := make([]byte, 64*1024)
	for {
		n, from, err := conn.ReadFrom(b)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		ip := from.String()
		if h, _, err := net.SplitHostPort(ip); err == nil {
			ip = h
		}
		r.accept(ip, string(b[:n]), time.Now())
	}
}

func (r *Receiver) accept(ip, msg string, now time.Time) {
	r.add(ip, "syslog", now, func() (string, string) { return Parse(msg) })
}

// add — 등록 장비·초당 상한을 통과하면 conv로 레벨·본문을 만들어 버퍼에 넣는다.
func (r *Receiver) add(ip, source string, now time.Time, conv func() (level, line string)) {
	host, ok := r.Lookup(ip)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !ok {
		r.warnOnce("unknown:"+ip, now, "[%s] 등록되지 않은 IP %s에서 온 로그를 버림 — 네트워크 장비나 장비 목록에 등록하면 받음", source, ip)
		return
	}
	if now.Sub(r.rateAt) >= time.Second {
		r.rate, r.rateAt = map[string]int{}, now
	}
	if r.rate[host]++; r.rate[host] > perDevicePerSec {
		return
	}
	level, line := conv()
	if line == "" {
		return
	}
	if r.Mask != nil {
		line = r.Mask(line)
	}
	r.buf = append(r.buf, db.LogRecord{Timestamp: now, Host: host, Source: source, FilePath: ip, Line: line, Level: level})
}

// warnOnce — 같은 key는 한 시간에 한 번만 기록 (r.mu 잡은 상태에서 부름)
func (r *Receiver) warnOnce(key string, now time.Time, format string, args ...any) {
	if r.unknown == nil {
		r.unknown = map[string]time.Time{}
	}
	if now.Sub(r.unknown[key]) > time.Hour {
		r.unknown[key] = now
		log.Printf(format, args...)
	}
}

func (r *Receiver) flushLoop(ctx context.Context) {
	t := time.NewTicker(flushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.flush(context.Background())
			return
		case <-t.C:
			r.flush(ctx)
		}
	}
}

func (r *Receiver) flush(ctx context.Context) {
	r.mu.Lock()
	recs := r.buf
	r.buf = nil
	r.mu.Unlock()
	for len(recs) > 0 {
		n := min(len(recs), flushSize)
		if err := r.Save(ctx, recs[:n]); err != nil {
			log.Printf("[syslog] 저장 실패 (%d건 버림): %v", n, err)
		}
		recs = recs[n:]
	}
}

// Parse는 "<PRI>..." 에서 심각도를 레벨로 바꾸고 나머지를 본문으로 돌려준다.
// 장비마다 머리말 형식(RFC 3164·5424·제조사 변형)이 달라 본문은 PRI 뒤를 그대로 둔다.
// 시각은 장비 시계를 믿지 않고 받은 시각을 쓴다.
func Parse(msg string) (level, line string) {
	msg = strings.TrimRight(msg, "\r\n\x00")
	level = "INFO"
	if strings.HasPrefix(msg, "<") {
		if end := strings.IndexByte(msg, '>'); end > 1 && end <= 4 {
			if pri, err := strconv.Atoi(msg[1:end]); err == nil && pri >= 0 && pri <= 191 {
				level = severityLevel(pri % 8)
				msg = msg[end+1:]
			}
		}
	}
	line = strings.TrimSpace(msg)
	if len(line) > maxLine {
		line = line[:maxLine]
	}
	return level, line
}

func severityLevel(sev int) string {
	switch {
	case sev <= 2: // emerg, alert, crit
		return "FATAL"
	case sev == 3:
		return "ERROR"
	case sev == 4:
		return "WARN"
	case sev == 7:
		return "DEBUG"
	default: // notice, info
		return "INFO"
	}
}

// RunTraps는 SNMP 트랩(v1·v2c)을 ctx가 끝날 때까지 받는다. syslog와 같은 허용 목록·상한·저장 경로를 쓴다.
func (r *Receiver) RunTraps(ctx context.Context) error {
	tl := gosnmp.NewTrapListener()
	tl.OnNewTrap = func(p *gosnmp.SnmpPacket, from *net.UDPAddr) {
		r.acceptTrap(from.IP.String(), p, time.Now())
	}
	go func() {
		select {
		case <-ctx.Done():
			tl.Close()
		case <-tl.Listening():
			log.Printf("[snmptrap] UDP %s 수신 시작 (v1·v2c, 네트워크 장비·장비 목록에 등록된 IP만)", r.Addr)
			<-ctx.Done()
			tl.Close()
		}
	}()
	go r.flushLoop(ctx)
	err := tl.Listen(r.Addr)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (r *Receiver) acceptTrap(ip string, p *gosnmp.SnmpPacket, now time.Time) {
	if p.Version != gosnmp.Version1 && p.Version != gosnmp.Version2c {
		return
	}
	if r.Community != nil {
		if want := r.Community(ip); want != "" && want != p.Community {
			r.mu.Lock()
			r.warnOnce("community:"+ip, now, "[snmptrap] %s 트랩의 community가 장비 설정과 달라 버림", ip)
			r.mu.Unlock()
			return
		}
	}
	r.add(ip, "snmptrap", now, func() (string, string) { return TrapLine(p) })
}

// 표준 트랩 (RFC 3418 snmpTraps / RFC 2863) — v1 generic-trap 번호 순서와 같음
var trapNames = map[string]string{
	".1.3.6.1.6.3.1.1.5.1": "coldStart",
	".1.3.6.1.6.3.1.1.5.2": "warmStart",
	".1.3.6.1.6.3.1.1.5.3": "linkDown",
	".1.3.6.1.6.3.1.1.5.4": "linkUp",
	".1.3.6.1.6.3.1.1.5.5": "authenticationFailure",
}

var trapLevels = map[string]string{
	"linkDown":              "ERROR",
	"authenticationFailure": "WARN",
	"coldStart":             "WARN",
	"warmStart":             "WARN",
}

// 인터페이스 트랩에서 사람이 읽을 이름으로 보여줄 변수 (OID 접두사 → 이름)
var ifVars = []struct{ prefix, name string }{
	{".1.3.6.1.2.1.2.2.1.1.", "ifIndex"},
	{".1.3.6.1.2.1.31.1.1.1.1.", "ifName"},
	{".1.3.6.1.2.1.2.2.1.2.", "ifDescr"},
	{".1.3.6.1.2.1.31.1.1.1.18.", "ifAlias"},
	{".1.3.6.1.2.1.2.2.1.7.", "ifAdminStatus"},
	{".1.3.6.1.2.1.2.2.1.8.", "ifOperStatus"},
}

const (
	sysUpTimeOID   = ".1.3.6.1.2.1.1.3.0"
	snmpTrapOIDOID = ".1.3.6.1.6.3.1.1.4.1.0"
)

// TrapLine은 트랩을 레벨과 한 줄로 바꾼다. 표준 트랩은 이름과 인터페이스 정보, 그 외는 OID=값 목록.
func TrapLine(p *gosnmp.SnmpPacket) (level, line string) {
	trapOID, vars := "", p.Variables
	if p.Version == gosnmp.Version1 {
		if p.GenericTrap == 6 { // enterpriseSpecific — RFC 3584 변환 규칙
			trapOID = fmt.Sprintf("%s.0.%d", p.Enterprise, p.SpecificTrap)
		} else {
			trapOID = fmt.Sprintf(".1.3.6.1.6.3.1.1.5.%d", p.GenericTrap+1)
		}
	} else {
		rest := vars[:0:0]
		for _, v := range vars {
			switch v.Name {
			case snmpTrapOIDOID:
				trapOID = fmt.Sprint(v.Value)
			case sysUpTimeOID:
			default:
				rest = append(rest, v)
			}
		}
		vars = rest
	}
	var b strings.Builder
	name, known := trapNames[trapOID]
	if known {
		b.WriteString(name)
		level = trapLevels[name]
	} else {
		b.WriteString("trap " + trapOID)
	}
	if level == "" {
		level = "INFO"
	}
	for _, v := range vars {
		label := v.Name
		if known {
			for _, iv := range ifVars {
				if strings.HasPrefix(v.Name, iv.prefix) {
					label = iv.name
					break
				}
			}
		}
		fmt.Fprintf(&b, " %s=%s", label, trapValue(v))
		if b.Len() > maxLine {
			break
		}
	}
	line = b.String()
	if len(line) > maxLine {
		line = line[:maxLine]
	}
	return level, line
}

func trapValue(v gosnmp.SnmpPDU) string {
	if bs, ok := v.Value.([]byte); ok {
		s := strings.TrimRight(string(bs), "\x00")
		for _, c := range s {
			if c < 0x20 || c == 0x7f || c == '\uFFFD' {
				return fmt.Sprintf("0x%x", bs)
			}
		}
		if strings.ContainsAny(s, " =") {
			return strconv.Quote(s)
		}
		return s
	}
	return fmt.Sprint(v.Value)
}
