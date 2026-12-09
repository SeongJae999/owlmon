package handler

import (
	"testing"

	"github.com/seongJae/owlmon/server/synthetic"
)

func TestValidateMonitorSlowMs(t *testing.T) {
	m := synthetic.Monitor{Name: "a", URL: "https://a.kr/"}
	if msg := validateMonitor(&m); msg != "" || m.SlowMs != 3000 {
		t.Fatalf("비워 두면 기본 3000: %q %d", msg, m.SlowMs)
	}
	m = synthetic.Monitor{Name: "a", URL: "https://a.kr/", SlowMs: 1500}
	if msg := validateMonitor(&m); msg != "" || m.SlowMs != 1500 {
		t.Fatalf("지정 값 유지: %q %d", msg, m.SlowMs)
	}
	for _, bad := range []int{-1, 50, 200000} {
		m = synthetic.Monitor{Name: "a", URL: "https://a.kr/", SlowMs: bad}
		if validateMonitor(&m) == "" {
			t.Fatalf("범위 밖 %d를 받음", bad)
		}
	}
}
