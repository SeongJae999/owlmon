package syslog

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/seongJae/owlmon/server/db"
)

func TestParse(t *testing.T) {
	cases := []struct{ in, level, line string }{
		{"<187>Dec 11 10:00:00 sw1 %LINK-3-UPDOWN: Interface Gi0/1, changed state to down\n", "ERROR", "Dec 11 10:00:00 sw1 %LINK-3-UPDOWN: Interface Gi0/1, changed state to down"},
		{"<2>kernel panic", "FATAL", "kernel panic"},
		{"<12>1 2026-12-11T10:00:00Z fw1 - - - - port scan", "WARN", "1 2026-12-11T10:00:00Z fw1 - - - - port scan"},
		{"<191>debug msg", "DEBUG", "debug msg"},
		{"no pri here", "INFO", "no pri here"},
		{"<999>bad pri", "INFO", "<999>bad pri"},
	}
	for _, c := range cases {
		if lv, ln := Parse(c.in); lv != c.level || ln != c.line {
			t.Errorf("%q → %q %q, want %q %q", c.in, lv, ln, c.level, c.line)
		}
	}
}

// 등록된 장비 IP만 받고, 장비 이름으로 저장
func TestAcceptOnlyKnownDevices(t *testing.T) {
	var saved []db.LogRecord
	r := &Receiver{
		Lookup: func(ip string) (string, bool) { return map[string]string{"10.0.0.1": "core-sw"}[ip], ip == "10.0.0.1" },
		Save:   func(_ context.Context, recs []db.LogRecord) error { saved = append(saved, recs...); return nil },
	}
	now := time.Now()
	r.accept("10.0.0.1", "<11>link down", now)
	r.accept("10.9.9.9", "<11>spoofed", now)
	r.flush(context.Background())
	if len(saved) != 1 || saved[0].Host != "core-sw" || saved[0].Source != "syslog" || saved[0].Level != "ERROR" || saved[0].Line != "link down" {
		t.Fatalf("got %+v", saved)
	}
}

func TestRateLimitPerDevice(t *testing.T) {
	n := 0
	r := &Receiver{
		Lookup: func(string) (string, bool) { return "sw", true },
		Save:   func(_ context.Context, recs []db.LogRecord) error { n += len(recs); return nil },
	}
	now := time.Now()
	for range perDevicePerSec + 50 {
		r.accept("10.0.0.1", "<14>x", now)
	}
	r.flush(context.Background())
	if n != perDevicePerSec {
		t.Fatalf("초당 상한 %d건만 받아야 함: %d", perDevicePerSec, n)
	}
}

func v2trap(trapOID string, vars ...gosnmp.SnmpPDU) *gosnmp.SnmpPacket {
	head := []gosnmp.SnmpPDU{
		{Name: ".1.3.6.1.2.1.1.3.0", Type: gosnmp.TimeTicks, Value: uint32(100)},
		{Name: ".1.3.6.1.6.3.1.1.4.1.0", Type: gosnmp.ObjectIdentifier, Value: trapOID},
	}
	return &gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: "public", Variables: append(head, vars...)}
}

func TestTrapLine(t *testing.T) {
	cases := []struct {
		p           *gosnmp.SnmpPacket
		level, line string
	}{
		{v2trap(".1.3.6.1.6.3.1.1.5.3",
			gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.2.2.1.1.3", Type: gosnmp.Integer, Value: 3},
			gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.2.2.1.2.3", Type: gosnmp.OctetString, Value: []byte("GigabitEthernet0/3")},
			gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.31.1.1.1.1.3", Type: gosnmp.OctetString, Value: []byte("Gi0/3")},
		), "ERROR", "linkDown ifIndex=3 ifDescr=GigabitEthernet0/3 ifName=Gi0/3"},
		{v2trap(".1.3.6.1.6.3.1.1.5.4", gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.2.2.1.1.3", Type: gosnmp.Integer, Value: 3}), "INFO", "linkUp ifIndex=3"},
		{v2trap(".1.3.6.1.6.3.1.1.5.1"), "WARN", "coldStart"},
		{v2trap(".1.3.6.1.6.3.1.1.5.5"), "WARN", "authenticationFailure"},
		{v2trap(".1.3.6.1.4.1.9.9.1.2", gosnmp.SnmpPDU{Name: ".1.3.6.1.4.1.9.9.1.1.0", Type: gosnmp.OctetString, Value: []byte("fan fail")}),
			"INFO", `trap .1.3.6.1.4.1.9.9.1.2 .1.3.6.1.4.1.9.9.1.1.0="fan fail"`},
		{&gosnmp.SnmpPacket{Version: gosnmp.Version1, SnmpTrap: gosnmp.SnmpTrap{GenericTrap: 1}}, "WARN", "warmStart"},
		{&gosnmp.SnmpPacket{Version: gosnmp.Version1, SnmpTrap: gosnmp.SnmpTrap{GenericTrap: 6, Enterprise: ".1.3.6.1.4.1.9", SpecificTrap: 7},
			Variables: []gosnmp.SnmpPDU{{Name: ".1.3.6.1.4.1.9.1", Type: gosnmp.OctetString, Value: []byte{0xff, 0x01}}}},
			"INFO", "trap .1.3.6.1.4.1.9.0.7 .1.3.6.1.4.1.9.1=0xff01"},
	}
	for _, c := range cases {
		if lv, ln := TrapLine(c.p); lv != c.level || ln != c.line {
			t.Errorf("→ %q %q, want %q %q", lv, ln, c.level, c.line)
		}
	}
	long := v2trap(".1.3.6.1.4.1.1", gosnmp.SnmpPDU{Name: ".1.3.6.1.4.1.1.1", Type: gosnmp.OctetString, Value: []byte(strings.Repeat("a", 10000))})
	if _, ln := TrapLine(long); len(ln) != maxLine {
		t.Errorf("길이 제한 %d: %d", maxLine, len(ln))
	}
}

// 미등록 IP·틀린 community·v3는 버리고, 장비에 community가 없으면 받음
func TestTrapFilter(t *testing.T) {
	var saved []db.LogRecord
	r := &Receiver{
		Lookup:    func(ip string) (string, bool) { return "sw-" + ip, ip != "10.9.9.9" },
		Community: func(ip string) string { return map[string]string{"10.0.0.1": "secret"}[ip] },
		Save:      func(_ context.Context, recs []db.LogRecord) error { saved = append(saved, recs...); return nil },
	}
	now := time.Now()
	good := v2trap(".1.3.6.1.6.3.1.1.5.3")
	good.Community = "secret"
	r.acceptTrap("10.0.0.1", good, now)                                                              // 받음
	r.acceptTrap("10.0.0.1", v2trap(".1.3.6.1.6.3.1.1.5.3"), now)                                    // community 틀림
	r.acceptTrap("10.9.9.9", good, now)                                                              // 미등록
	r.acceptTrap("10.0.0.2", v2trap(".1.3.6.1.6.3.1.1.5.4"), now)                                    // community 미설정 장비 → 받음
	r.acceptTrap("10.0.0.1", &gosnmp.SnmpPacket{Version: gosnmp.Version3, Community: "secret"}, now) // v3
	r.flush(context.Background())
	if len(saved) != 2 || saved[0].Host != "sw-10.0.0.1" || saved[0].Source != "snmptrap" || saved[0].Line != "linkDown" || saved[1].Line != "linkUp" {
		t.Fatalf("got %+v", saved)
	}
}

// 로컬 UDP로 실제 트랩을 보내 받는지
func TestRunTrapsUDP(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	pc.Close()

	var mu sync.Mutex
	var saved []db.LogRecord
	r := &Receiver{
		Addr:      net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		Lookup:    func(ip string) (string, bool) { return "core-sw", ip == "127.0.0.1" },
		Community: func(string) string { return "owl" },
		Save: func(_ context.Context, recs []db.LogRecord) error {
			mu.Lock()
			saved = append(saved, recs...)
			mu.Unlock()
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- r.RunTraps(ctx) }()

	send := func(community string) {
		g := &gosnmp.GoSNMP{Target: "127.0.0.1", Port: uint16(port), Community: community, Version: gosnmp.Version2c, Timeout: time.Second}
		if err := g.Connect(); err != nil {
			t.Fatal(err)
		}
		defer g.Conn.Close()
		if _, err := g.SendTrap(gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{
			{Name: ".1.3.6.1.6.3.1.1.4.1.0", Type: gosnmp.ObjectIdentifier, Value: ".1.3.6.1.6.3.1.1.5.3"},
			{Name: ".1.3.6.1.2.1.2.2.1.1.5", Type: gosnmp.Integer, Value: 5},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	got := func() []db.LogRecord {
		r.flush(context.Background())
		mu.Lock()
		defer mu.Unlock()
		return append([]db.LogRecord(nil), saved...)
	}
	// 수신 시작 전에 보낸 것은 잃을 수 있어 받을 때까지 다시 보냄
	deadline := time.Now().Add(5 * time.Second)
	for len(got()) == 0 && time.Now().Before(deadline) {
		send("owl")
		send("wrong")
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	recs := got()
	if len(recs) == 0 {
		t.Fatal("트랩을 받지 못함")
	}
	for _, rec := range recs {
		if rec.Host != "core-sw" || rec.Source != "snmptrap" || rec.Level != "ERROR" || rec.Line != "linkDown ifIndex=5" {
			t.Fatalf("got %+v", rec)
		}
	}
}
