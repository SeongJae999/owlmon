package handler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/seongJae/owlmon/server/db"
)

// 7일 넘게 꺼진 등록 서버·한 번도 안 붙은 서버는 목록에 들어가고, 차단한 서버와 이미 보인 서버는 그대로
func TestAddRegistered(t *testing.T) {
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	h := &StatusHandler{}
	h.SetRegistered(func(context.Context) ([]db.Agent, error) {
		return []db.Agent{
			{Name: "old-off", Status: "active", CreatedAt: created, LastSeen: &last},
			{Name: "never", Status: "active", CreatedAt: created},
			{Name: "blocked", Status: "blocked", CreatedAt: created},
			{Name: "live", Status: "active", CreatedAt: created, LastSeen: &last},
		}, nil
	})
	seen := map[string]time.Time{"live": recent}
	h.addRegistered(seen)
	if !seen["old-off"].Equal(last) || !seen["never"].Equal(created) || !seen["live"].Equal(recent) {
		t.Fatalf("got %v", seen)
	}
	if _, ok := seen["blocked"]; ok {
		t.Fatal("차단한 서버가 들어감")
	}

	// 조회 실패는 Prometheus 목록을 그대로 둠
	h.SetRegistered(func(context.Context) ([]db.Agent, error) { return nil, errors.New("db down") })
	seen = map[string]time.Time{"live": recent}
	h.addRegistered(seen)
	if len(seen) != 1 {
		t.Fatalf("got %v", seen)
	}
}
