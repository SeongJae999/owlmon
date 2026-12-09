package synthetic

import "testing"

// 같은 응답 시간(2500ms)이라도 사이트별 기준에 따라 한 곳은 느림, 한 곳은 정상
func TestSlowIsPerMonitor(t *testing.T) {
	r := Result{Success: true, ResponseTimeMs: 2500}
	strict := Monitor{SlowMs: 2000}
	lax := Monitor{SlowMs: 5000}
	legacy := Monitor{} // 옛 데이터 — 기본 3000
	if !strict.IsSlow(r) || lax.IsSlow(r) || legacy.IsSlow(r) {
		t.Fatalf("사이트별 기준이 안 먹음: strict=%v lax=%v legacy=%v", strict.IsSlow(r), lax.IsSlow(r), legacy.IsSlow(r))
	}
	if legacy.SlowThreshold() != 3000 {
		t.Fatalf("기본 기준 3000이어야 함: %d", legacy.SlowThreshold())
	}
	// 경계: 기준과 같으면 느림 아님(초과일 때만), 실패는 느림이 아니라 장애
	if (Monitor{SlowMs: 2500}).IsSlow(r) {
		t.Fatal("기준과 같은 값은 느림이 아님")
	}
	if strict.IsSlow(Result{Success: false, ResponseTimeMs: 9000}) {
		t.Fatal("실패한 점검은 느림으로 세지 않음")
	}
}
