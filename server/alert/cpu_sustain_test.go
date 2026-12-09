package alert

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// CPU 위험은 '기준 이상이 N분 내내' 이어질 때만: 짧은 급증은 조용, 지속되면 한 번, 내려오면 복구
func TestCPUAlertOnlyWhenSustained(t *testing.T) {
	var mu sync.Mutex
	sustained := "[]" // 지속 쿼리(최근 5분 최저값) 응답 — 단계마다 바꿈
	f := &fakeProm{reply: func(q string) string {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case q == "up":
			return series("job", "x")
		case q == SustainedCPUQuery(5):
			return sustained
		case q == "max(system_cpu_usage_percent) by (host_name)":
			// 순간값은 늘 95 — 막대는 높아도 지속이 아니면 알림 대상 아님
			return `[{"metric":{"host_name":"db-02"},"value":[0,"95"]}]`
		}
		return ""
	}}
	url := f.start(t)
	c := NewChecker(url, &EmailConfig{To: []string{"ops@x.kr"}}, &memConfig{AlertConfig{Enabled: true, CPUThreshold: 90, CPUSustain: 5, MemThreshold: 95, DiskWarn: 85, DiskCrit: 90}}, nil)
	set := func(min string) {
		mu.Lock()
		sustained = fmt.Sprintf(`[{"metric":{"host_name":"db-02"},"value":[0,"%s"]}]`, min)
		mu.Unlock()
	}

	// 1) 짧은 급증: 순간값 95지만 5분 최저값은 40 → 알림 없음
	set("40")
	c.check()
	if got := drain(c.notifier); len(got) != 0 {
		t.Fatalf("짧은 급증에 알림이 나감: %+v", got)
	}

	// 2) 5분 내내 기준 이상: 위험 1건, 같은 상태가 이어져도 다시 보내지 않음, 본문에 지속 조건이 보임
	set("93.4")
	c.check()
	c.check()
	got := drain(c.notifier)
	if len(got) != 1 || !strings.HasPrefix(got[0].Subject, "[위험] db-02 CPU") {
		t.Fatalf("지속 위험 알림 1건이어야 함: %+v", got)
	}
	if !strings.Contains(got[0].Subject, "5분 이상 지속") || !strings.Contains(got[0].Body, "5분 이상 지속") {
		t.Fatalf("제목·본문에 지속 조건이 없음: %q / %q", got[0].Subject, got[0].Body)
	}

	// 3) 복구: 최저값이 기준 아래로 → 복구 1건 (예전처럼 한 번 내려오면 복구)
	set("60")
	c.check()
	got = drain(c.notifier)
	if len(got) != 1 || !strings.HasPrefix(got[0].Subject, "[복구] db-02 CPU") {
		t.Fatalf("복구 알림 1건이어야 함: %+v", got)
	}

	// 4) 복구 뒤 다시 짧은 급증 → 조용
	set("30")
	c.check()
	if got := drain(c.notifier); len(got) != 0 {
		t.Fatalf("복구 뒤 짧은 급증에 알림: %+v", got)
	}
}

// 지속 시간은 알림 설정 값 — 3분으로 바꾸면 쿼리 창도 3분, 값이 비었으면(옛 설정) 5분
func TestCPUSustainWindowFromConfig(t *testing.T) {
	if (AlertConfig{}).CPUSustainMin() != 5 || (AlertConfig{CPUSustain: 3}).CPUSustainMin() != 3 || (AlertConfig{CPUSustain: 999}).CPUSustainMin() != 5 {
		t.Fatal("지속 시간 기본값·범위 처리가 틀림")
	}
	if !strings.Contains(SustainedCPUQuery(3), "min_over_time(system_cpu_usage_percent[3m])") || !strings.Contains(SustainedCPUQuery(3), "offset 3m") {
		t.Fatalf("쿼리가 3분 창을 쓰지 않음: %s", SustainedCPUQuery(3))
	}
	f := &fakeProm{reply: func(q string) string {
		if q == "up" {
			return series("job", "x")
		}
		return ""
	}}
	url := f.start(t)
	c := NewChecker(url, nil, &memConfig{AlertConfig{Enabled: true, CPUThreshold: 90, CPUSustain: 3}}, nil)
	c.check()
	if f.queries[SustainedCPUQuery(3)] != 1 {
		t.Fatalf("설정한 3분 쿼리를 쓰지 않음: %v", f.queries)
	}
}
