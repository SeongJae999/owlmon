package logtail

import (
	"fmt"
	"testing"
	"time"
)

func TestAuthWatch(t *testing.T) {
	w := &authWatch{fails: map[string][]time.Time{}}
	now := time.Now()
	ok := func(ip string) string {
		return w.level(fmt.Sprintf("Accepted password for will from %s port 52144 ssh2", ip), "", now)
	}
	for i := 0; i < bruteFails; i++ {
		w.level("Failed password for invalid user test from 203.0.113.50 port 4000 ssh2", "WARN", now)
		w.level("Failed password for will from 10.0.0.9 port 4000 ssh2", "WARN", now.Add(-time.Hour)) // 창 밖
	}
	w.level("Invalid user admin from 198.51.100.7 port 22", "WARN", now)

	if got := ok("203.0.113.50"); got != "WARN" {
		t.Errorf("실패 %d회 뒤 성공 = %q, want WARN", bruteFails, got)
	}
	if got := ok("203.0.113.50"); got != "" {
		t.Errorf("이미 알린 IP의 다음 성공 = %q, want 그대로", got)
	}
	if got := ok("10.0.0.9"); got != "" {
		t.Errorf("10분 지난 실패 뒤 성공 = %q, want 그대로", got)
	}
	if got := ok("198.51.100.7"); got != "" {
		t.Errorf("실패 1회 뒤 성공 = %q, want 그대로", got)
	}
	if got := ok("192.0.2.1"); got != "" {
		t.Errorf("평범한 성공 = %q, want 그대로", got)
	}
}

func TestAuthWatchBounded(t *testing.T) {
	w := &authWatch{fails: map[string][]time.Time{}}
	now := time.Now()
	for i := 0; i < bruteMaxIPs*2; i++ {
		w.level(fmt.Sprintf("Failed password for root from 10.%d.%d.1 port 1 ssh2", i/256, i%256), "WARN", now)
	}
	if len(w.fails) > bruteMaxIPs {
		t.Fatalf("IP %d개 기억, 상한 %d", len(w.fails), bruteMaxIPs)
	}
}
