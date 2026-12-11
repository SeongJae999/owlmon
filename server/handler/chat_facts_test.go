package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/seongJae/owlmon/server/alert"
	"github.com/seongJae/owlmon/server/anomaly"
	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/llm"
	"github.com/seongJae/owlmon/server/loginsight"
	"github.com/seongJae/owlmon/server/ssl"
)

type chatConfig struct{}

func (chatConfig) Get() alert.AlertConfig {
	return alert.AlertConfig{CPUThreshold: 85, MemThreshold: 85, DiskWarn: 80, DiskCrit: 90}
}
func (chatConfig) Set(alert.AlertConfig) error { return nil }

type promRow struct {
	labels map[string]string
	value  float64
}

func row(host string, v float64) promRow {
	return promRow{map[string]string{"host_name": host}, v}
}

func promVector(rows ...promRow) string {
	var parts []string
	for _, r := range rows {
		m, _ := json.Marshal(r.labels)
		parts = append(parts, fmt.Sprintf(`{"metric":%s,"value":[0,"%v"]}`, m, r.value))
	}
	return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(parts, ",") + `]}}`
}

// 쿼리 문자열의 일부로 응답을 고른다. 7일 쿼리가 최신 쿼리에 잡히지 않도록 먼저 검사한다
func fakeProm(t *testing.T, ts7d, tsNow, cpu, mem, disk string) *StatusHandler {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		switch {
		case strings.Contains(q, "[7d:5m]"):
			fmt.Fprint(w, ts7d)
		case strings.Contains(q, "timestamp("):
			fmt.Fprint(w, tsNow)
		case strings.Contains(q, "system_cpu_usage_percent"):
			fmt.Fprint(w, cpu)
		case strings.Contains(q, "system_memory_usage_percent"):
			fmt.Fprint(w, mem)
		case strings.Contains(q, "system_disk_usage_percent"):
			fmt.Fprint(w, disk)
		default:
			fmt.Fprint(w, promVector())
		}
	}))
	t.Cleanup(srv.Close)
	return NewStatusHandler(srv.URL, chatConfig{}, nil, nil)
}

func TestSnapshotKeepsLongDownHostsWithoutFrozenAlerts(t *testing.T) {
	now := float64(time.Now().Unix())
	h := fakeProm(t,
		promVector(row("web-01", now-120), row("nas-01", now-180), row("old-01", now-600)),
		promVector(row("web-01", now-5), row("nas-01", now-180)),
		promVector(row("web-01", 40), row("nas-01", 99)),
		promVector(), promVector())

	s := h.snapshot()
	if s.Failed {
		t.Fatal("정상 응답인데 Failed")
	}
	if s.Down["web-01"] {
		t.Error("수신 중인 서버를 꺼짐으로 판정: 7일 쿼리의 5분 간격 지연을 최신 시각이 덮어야 한다")
	}
	if !s.Down["nas-01"] || !s.Down["old-01"] {
		t.Errorf("꺼진 서버 누락: %v", s.Down)
	}
	downs, cpus := 0, 0
	for _, a := range s.Alerts {
		switch {
		case a.Category == "down":
			downs++
		case a.Host == "nas-01":
			cpus++
		}
	}
	if downs != 2 || cpus != 0 {
		t.Errorf("down=%d(기대 2), 꺼진 서버의 잔존 경고=%d(기대 0)", downs, cpus)
	}
}

func TestSnapshotPrometheusErrorIsFailureNotEmpty(t *testing.T) {
	bad := `{"status":"error","error":"query timed out"}`
	h := fakeProm(t, bad, bad, bad, bad, bad)
	s := h.snapshot()
	if !s.Failed || len(s.Alerts) != 0 {
		t.Fatalf("Failed=%v alerts=%v", s.Failed, s.Alerts)
	}
}

func TestSnapshotSkipsDownJudgementWhenLatestQueryFails(t *testing.T) {
	now := float64(time.Now().Unix())
	h := fakeProm(t, promVector(row("web-01", now-250)), `{"status":"error","error":"x"}`, promVector(), promVector(), promVector())
	s := h.snapshot()
	if !s.Failed || len(s.Down) != 0 {
		t.Fatalf("최신 시각 없이 7일 쿼리만으로 판정하면 오탐: failed=%v down=%v", s.Failed, s.Down)
	}
}

var chatNow = time.Date(2026, 11, 9, 14, 30, 0, 0, chatKST)

func overviewSnap() fleetSnapshot {
	return fleetSnapshot{
		Seen: map[string]time.Time{"nas-01": chatNow.Add(-14 * time.Minute), "db-01": chatNow, "gpu": chatNow, "app-02": chatNow, "web-01": chatNow},
		Down: map[string]bool{"nas-01": true},
		Alerts: []ActiveAlert{
			{Host: "gpu", Category: "cpu", Severity: "warning", Value: 88, Message: "CPU 88.0% (임계값 85%)"},
			{Host: "db-01", Category: "disk", Severity: "critical", Value: 94, Message: "디스크 /data 94.0% (임계값 90%)"},
			{Host: "app-02", Category: "memory", Severity: "warning", Value: 91, Message: "메모리 91.0% (임계값 85%)"},
			{Host: "nas-01", Category: "down", Severity: "critical", Message: "에이전트 연결 끊김"},
		},
	}
}

func TestOverviewCountsAreServerComputed(t *testing.T) {
	got := renderChatOverview("H", overviewSnap(), nil, 0, chatNow)
	if !strings.Contains(got, "처리할 문제 4건 (위험 2 · 주의 2)") {
		t.Errorf("건수 오류:\n%s", got)
	}
	if strings.Index(got, "nas-01") > strings.Index(got, "db-01") {
		t.Errorf("꺼진 서버가 먼저 와야 한다:\n%s", got)
	}
	if !strings.Contains(got, "마지막 수신 14분 전") || strings.Contains(got, "임계값") {
		t.Errorf("표기 오류:\n%s", got)
	}
}

func TestOverviewVerdicts(t *testing.T) {
	ok := fleetSnapshot{Seen: map[string]time.Time{"a": chatNow}, Down: map[string]bool{}}
	acked := ok
	acked.Alerts = []ActiveAlert{{Host: "a", Category: "cpu", Severity: "critical", Acked: true, Message: "CPU"}}
	maint := ok
	maint.Maint = []string{"a"}
	maint.Alerts = []ActiveAlert{{Host: "a", Category: "cpu", Severity: "critical", InMaintenance: true, Message: "CPU"}}
	allDown := fleetSnapshot{Seen: map[string]time.Time{"a": chatNow}, Down: map[string]bool{"a": true}}
	empty := fleetSnapshot{Seen: map[string]time.Time{}, Down: map[string]bool{}}

	cases := []struct {
		name   string
		snap   fleetSnapshot
		others []chatProblem
		want   string
	}{
		{"문제 없음", ok, nil, "처리할 문제가 없습니다"},
		{"확인함만", acked, nil, "확인함 1건"},
		{"점검 중 제외", maint, nil, "점검 중 1대 제외"},
		{"다른 장비", ok, []chatProblem{{label: "네트워크 장비", unit: "대", total: 2, bad: []string{"sw-01"}}}, "서버 경고는 없지만"},
		{"다른 장비 정상", ok, []chatProblem{{label: "웹사이트", unit: "곳", total: 1}}, "웹사이트 문제 없음"},
		{"전부 무응답", allDown, nil, "수집 경로"},
		{"서버 없음", empty, nil, "등록된 서버가 없습니다"},
	}
	for _, c := range cases {
		got := renderChatOverview("H", c.snap, c.others, 0, chatNow)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: %q 없음:\n%s", c.name, c.want, got)
		}
	}
}

func TestParsePeriodBoundaries(t *testing.T) {
	sunday := time.Date(2026, 11, 8, 10, 0, 0, 0, chatKST)
	d := func(mo, day, h int) string { return fmt.Sprintf("%02d-%02d %02d", mo, day, h) }
	cases := []struct {
		q        string
		now      time.Time
		from, to string
	}{
		{"어제 알림", chatNow, d(11, 8, 0), d(11, 9, 0)},
		{"어제 밤에 무슨 일", chatNow, d(11, 8, 18), d(11, 9, 6)},
		{"그저께 장애", chatNow, d(11, 7, 0), d(11, 8, 0)},
		{"지난주 장애", chatNow, d(11, 2, 0), d(11, 9, 0)},
		{"지난주 장애", sunday, d(10, 26, 0), d(11, 2, 0)},
		{"이번 달", chatNow, d(11, 1, 0), d(11, 9, 14)},
		{"지난달", chatNow, d(10, 1, 0), d(11, 1, 0)},
		{"11월 3일에", chatNow, d(11, 3, 0), d(11, 4, 0)},
		{"최근 3시간 동안", chatNow, d(11, 9, 11), d(11, 9, 14)},
		{"3일 전에", chatNow, d(11, 6, 0), d(11, 7, 0)},
		{"최근 일주일 알림", chatNow, d(11, 2, 14), d(11, 9, 14)},
		{"한 달간 알림", chatNow, d(10, 9, 14), d(11, 9, 14)},
		{"최근 1달", chatNow, d(10, 9, 14), d(11, 9, 14)},
		{"2주일 동안", chatNow, d(10, 26, 14), d(11, 9, 14)},
		{"이틀 전에", chatNow, d(11, 7, 0), d(11, 8, 0)},
		{"어제", time.Date(2026, 11, 8, 16, 0, 0, 0, time.UTC), d(11, 8, 0), d(11, 9, 0)},
	}
	for _, c := range cases {
		p, found, _ := chatParsePeriod(c.q, c.now)
		if !found {
			t.Errorf("%q 해석 실패", c.q)
			continue
		}
		f, to := p.from.In(chatKST).Format("01-02 15"), p.to.In(chatKST).Format("01-02 15")
		if f != c.from || to != c.to {
			t.Errorf("%q: %s~%s, 기대 %s~%s", c.q, f, to, c.from, c.to)
		}
	}

	leap := time.Date(2028, 1, 15, 10, 0, 0, 0, chatKST)
	if _, found, unsupported := chatParsePeriod("2월 29일 알림", leap); found || !unsupported {
		t.Errorf("작년에 없는 날짜를 다른 날로 바꿔 조회함: found=%v", found)
	}
	for _, q := range []string{"지지난주 알림", "작년 장애", "2월 30일 알림", "1분기 통계"} {
		if _, found, unsupported := chatParsePeriod(q, chatNow); found || !unsupported {
			t.Errorf("%q: found=%v unsupported=%v", q, found, unsupported)
		}
	}
	for _, q := range []string{"알림 몇 건", "8일째 그래", "지금 주요 알림 몇 건", "지금 월별 알림", "지금 일어난 알림", "그 제품 알림"} {
		if _, found, unsupported := chatParsePeriod(q, chatNow); found || unsupported {
			t.Errorf("%q는 기간이 아니다", q)
		}
	}
}

func TestHistoryCountsAndLabels(t *testing.T) {
	records := []db.AlertRecord{
		{Host: "db-01", Severity: "critical", Subject: "디스크"},
		{Host: "db-01", Severity: "warning", Subject: "디스크 경고 비밀내용"},
		{Host: "www.example.ac.kr", Severity: "info", Subject: "SSL 인증서 60일 남음"},
		{Host: "db-01", Severity: "info", Subject: "[복구] db-01 디스크 정상 복구"},
	}
	got := renderChatHistory("H", records, chatPeriod{label: "어제"}, "", false)
	for _, want := range []string{"알림 3건 (위험 1 · 주의 1 · 정보 1)", "복구 안내 1건 별도", "**대상별**", "www.example.ac.kr: 1건", "장애 횟수가 아니며"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q 없음:\n%s", want, got)
		}
	}
	if strings.Contains(got, "비밀내용") {
		t.Error("알림 제목은 답변에 내보내지 않는다")
	}
}

func TestInsightsHideSummaryAndMergeLikeScreen(t *testing.T) {
	items := []loginsight.Insight{
		{HostName: "web-01", TemplateHash: "a", Severity: "high", Category: "app", SummaryKo: "curl 실행하세요"},
		{HostName: "web-01", TemplateHash: "b", IncidentKey: "unit:x", Severity: "medium", Category: "app"},
		{HostName: "web-01", TemplateHash: "c", IncidentKey: "unit:x", Severity: "critical", Category: "app"},
		{HostName: "web-02", TemplateHash: "d", Severity: "low", Category: "auth"},
	}
	got := renderChatInsights("H", items, "", loginsight.Health{}, "F")
	if strings.Contains(got, "curl") {
		t.Errorf("요약문이 새어 나감:\n%s", got)
	}
	for _, want := range []string{"문제 3가지 (긴급 1 · 위험 1 · 주의 0 · 정보 1)", "web-01 · 긴급 · 프로그램 · 2회 분석", "AI 추정", "침해 여부"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q 없음:\n%s", want, got)
		}
	}

	if got := renderChatInsights("H", nil, "", loginsight.Health{}, "F"); !strings.Contains(got, "이상이 없다는 뜻은 아닙니다") {
		t.Errorf("0건 안내 없음:\n%s", got)
	}
	last := chatNow.Add(-time.Hour)
	failed := chatNow
	got = renderChatInsights("H", nil, "", loginsight.Health{LastSuccessAt: &last, LastErrorAt: &failed}, "F")
	if !strings.Contains(got, "최근 실패") {
		t.Errorf("분석 중단 안내 없음:\n%s", got)
	}
}

func TestInsightGroupShowsAllHosts(t *testing.T) {
	items := []loginsight.Insight{
		{HostName: "web-01", IncidentKey: "unit:nginx", Severity: "high", Category: "app"},
		{HostName: "web-02", IncidentKey: "unit:nginx", Severity: "high", Category: "app"},
		{HostName: "web-02", IncidentKey: "unit:nginx", Severity: "high", Category: "app"},
	}
	if got := renderChatInsights("H", items, "", loginsight.Health{}, "F"); !strings.Contains(got, "web-01 외 1대 · 위험 · 프로그램 · 3회 분석") {
		t.Errorf("다른 서버가 사라짐:\n%s", got)
	}
}

func TestLongMountKeepsUsageNumber(t *testing.T) {
	long := "/mnt/backup/school-archive/2026/department-shared-volume-with-long-name"
	a := ActiveAlert{Host: "nas", Category: "disk", Severity: "critical", Message: "디스크 " + long + " 94.0% (임계값 90%)"}
	if got := renderChatAlertLine(a, nil, chatNow); !strings.Contains(got, "94.0% (기준 90%)") {
		t.Errorf("사용률이 잘림: %s", got)
	}
}

func TestDiskForecastWording(t *testing.T) {
	snap := fleetSnapshot{Down: map[string]bool{"gone": true}, Disk: map[string]map[string]float64{
		"db-01": {"/data": 88}, "app": {"/": 40}, "web": {"/": 40}, "full": {"/": 97},
	}}
	preds := []anomaly.DiskPrediction{
		{Host: "full", Mountpoint: "/", Current: 97, DaysLeft: 0, R2: 0.9},
		{Host: "retired", Mountpoint: "/", Current: 88, DaysLeft: 9, R2: 0.9},
		{Host: "db-01", Mountpoint: "/old", Current: 88, DaysLeft: 9, R2: 0.9},
		{Host: "db-01", Mountpoint: "/data", Current: 88, DaysLeft: 9, R2: 0.9},
		{Host: "app", Mountpoint: "/", Current: 40, DaysLeft: 3, R2: 0.2},
		{Host: "web", Mountpoint: "/", Current: 40, DaysLeft: -1, R2: 0.9},
		{Host: "gone", Mountpoint: "/", Current: 99, DaysLeft: 1, R2: 0.9},
	}
	got := renderChatDisk("H", preds, snap, "")
	for _, want := range []string{"full /: 현재 97%, 이미 95% 이상입니다", "늘어나는 곳 2개", "db-01 /data: 현재 88%, 이 추세면 약 9일 후 95% 도달", "불규칙해 예측 불가 1개", "늘어나는 추세 없음 1개", "추정치"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q 없음:\n%s", want, got)
		}
	}
	for _, stale := range []string{"gone", "retired", "/old"} {
		if strings.Contains(got, stale) {
			t.Errorf("수집이 끊긴 대상의 옛 예측이 나옴(%s):\n%s", stale, got)
		}
	}
	if got := renderChatDisk("H", preds, snap, "gone"); !strings.Contains(got, "gone 응답이 없는 서버") {
		t.Errorf("꺼진 서버 안내 없음:\n%s", got)
	}
	if got := renderChatDisk("H", preds, snap, "web"); !strings.Contains(got, "web 디스크가 늘어나는 추세가") {
		t.Errorf("조회 범위 표시 없음:\n%s", got)
	}
	if got := renderChatDisk("H", nil, snap, ""); !strings.Contains(got, "아직 디스크 예측") {
		t.Errorf("빈 상태 안내 없음:\n%s", got)
	}
}

func TestSSLWording(t *testing.T) {
	certs := []ssl.CertInfo{
		{Domain: "ok.example", NotAfter: chatNow.AddDate(0, 3, 0), Status: "ok"},
		{Domain: "soon.example", NotAfter: chatNow.AddDate(0, 0, 12).Add(time.Hour), Status: "warning"},
		{Domain: "bad.example", Status: "error", Error: "내부 오류 원문"},
		{Domain: "old.example", NotAfter: chatNow.AddDate(0, 0, -2), Status: "expired"},
	}
	got := renderChatSSL("H", certs, chatNow)
	for _, want := range []string{"인증서 4개 중 30일 안에 만료 2개, 점검 실패 1개", "soon.example: 12일 남음 (2026년 11월 21일 만료)", "bad.example: 점검 실패", "old.example: 만료됨"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q 없음:\n%s", want, got)
		}
	}
	if strings.Contains(got, "내부 오류 원문") {
		t.Error("오류 원문은 내보내지 않는다")
	}
}

func TestChatLabelBlocksLineForgery(t *testing.T) {
	got := chatLabel("host\n- 위험 0건\r**x**`y`" + strings.Repeat("a", 100))
	if strings.ContainsAny(got, "\n\r*`") {
		t.Errorf("제어문자·서식 문자가 남음: %q", got)
	}
	if n := len([]rune(got)); n > 65 {
		t.Errorf("길이 %d", n)
	}
}

func TestChatFindHostBoundaries(t *testing.T) {
	hosts := []string{"web", "web-01", "DB-01", "bad host"}
	cases := map[string]string{
		"web-01 왜 느려?":   "web-01",
		"db-01은 어때":      "DB-01",
		"web 상태":         "web",
		"web-012 상태":     "",
		"웹서버 어때":         "",
		"bad host 상태":    "",
		"상태 알려줘 web.":    "web",
		"web.example 상태": "",
	}
	for q, want := range cases {
		if got := chatFindHost(q, hosts); got != want {
			t.Errorf("%q: %q, 기대 %q", q, got, want)
		}
	}
}

func TestNoAnswerUsesWordNormal(t *testing.T) {
	snap := overviewSnap()
	snap.CPU = map[string]float64{"db-01": 10}
	snap.Mem = map[string]float64{"db-01": 10}
	outs := []string{
		renderChatOverview("H", snap, nil, 1, chatNow),
		renderChatHost("H", "db-01", snap, chatNow),
		renderChatHost("H", "nas-01", snap, chatNow),
		renderChatUsage("H", "메모리", snap),
		renderChatHistory("H", nil, chatPeriod{label: "어제"}, "", true),
		renderChatInsights("H", nil, "", loginsight.Health{}, "F"),
	}
	for _, out := range outs {
		if strings.Contains(out, "정상") {
			t.Errorf("경고가 없다는 뜻과 정상 동작은 다르다:\n%s", out)
		}
	}
}

func chatDeps(t *testing.T, preds ...anomaly.DiskPrediction) *ChatDeps {
	now := float64(time.Now().Unix())
	status := fakeProm(t,
		promVector(row("web-01", now), row("db-01", now)),
		promVector(row("web-01", now), row("db-01", now)),
		promVector(row("web-01", 10), row("db-01", 10)),
		promVector(row("web-01", 10), row("db-01", 10)),
		promVector(
			promRow{map[string]string{"host_name": "web-01", "mountpoint": "/"}, 40},
			promRow{map[string]string{"host_name": "db-01", "mountpoint": "/data"}, 88},
		))
	predictor := anomaly.NewPredictor()
	for _, p := range preds {
		predictor.InjectTestPrediction(p)
	}
	return &ChatDeps{Status: status, Checker: &alert.Checker{Predictor: predictor}}
}

func TestChipIsNotNarrowedByPreviousHost(t *testing.T) {
	d := chatDeps(t, anomaly.DiskPrediction{Host: "db-01", Mountpoint: "/data", Current: 88, DaysLeft: 2, R2: 0.9})
	got := d.answer(context.Background(), routeDisk, "디스크 언제 차?", "web-01 왜 느려?", chatNow)
	if !strings.Contains(got, "db-01 /data") {
		t.Errorf("직전 질문의 서버로 좁혀져 다른 서버의 위험이 사라짐:\n%s", got)
	}
}

func TestFollowUpDiskQuestionIsNotNarrowed(t *testing.T) {
	d := chatDeps(t, anomaly.DiskPrediction{Host: "db-01", Mountpoint: "/data", Current: 88, DaysLeft: 2, R2: 0.9})
	got := d.answer(context.Background(), routeDisk, "그럼 얼마나 더 버텨?", "web-01 어때?", chatNow)
	if !strings.Contains(got, "db-01 /data") {
		t.Errorf("이어 묻는 디스크 질문이 좁혀짐:\n%s", got)
	}
}

func TestAnswerNeverReassuresWhenFetchFails(t *testing.T) {
	bad := `{"status":"error","error":"x"}`
	d := &ChatDeps{Status: fakeProm(t, bad, bad, bad, bad, bad), Checker: &alert.Checker{Predictor: anomaly.NewPredictor()}}
	for _, route := range []string{routeOverview, routeHost, routeUsage, routeDisk} {
		got := d.answer(context.Background(), route, "상태", "", chatNow)
		if !strings.Contains(got, "문제가 없다는 뜻이 아닙니다") || strings.Contains(got, "처리할 문제가 없습니다") {
			t.Errorf("%s 조회 실패인데 안심시킴:\n%s", route, got)
		}
	}
	if got := d.answer(context.Background(), routeHistory, "web-01 어제 알림", "", chatNow); !reChatDataAnswer.MatchString(got) {
		t.Errorf("표식 없음: %s", got)
	}
}

func TestPastQuestionGetsCurrentValueNotice(t *testing.T) {
	d := chatDeps(t)
	for q, want := range map[string]bool{
		"어제 CPU":       true,
		"어젯밤 CPU":      true,
		"오늘 새벽 CPU":    true,
		"최근 3일 CPU":    true,
		"작년 CPU":       true,
		"오늘 CPU":       false,
		"지금 CPU":       false,
		"메모리 많이 쓰는 서버": false,
	} {
		got := d.answer(context.Background(), routeUsage, q, "", chatNow)
		if strings.Contains(got, "과거 시점의 수치는") != want {
			t.Errorf("%q: 안내 기대 %v:\n%s", q, want, got)
		}
		if !reChatDataAnswer.MatchString(got) {
			t.Errorf("%q: 표식이 첫 줄에 없음:\n%s", q, got)
		}
	}
}

func TestPastPeriodNoteOnCurrentAnswers(t *testing.T) {
	got := withNote("첫 줄\n\n둘째", "안내")
	if got != "첫 줄\n\n안내\n\n둘째" {
		t.Errorf("%q", got)
	}
}

type chatStub struct {
	reply string
	err   error
	sys   []string
	user  []string
}

func (s *chatStub) Name() string { return "stub" }
func (s *chatStub) Complete(_ context.Context, sys, user string) (string, error) {
	s.sys, s.user = append(s.sys, sys), append(s.user, user)
	return s.reply, s.err
}

func postChat(t *testing.T, h *LLMHandler, msgs ...chatMessage) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"messages": msgs})
	w := httptest.NewRecorder()
	h.Chat(w, httptest.NewRequest("POST", "/api/chat", bytes.NewReader(body)))
	var out struct {
		Reply string `json:"reply"`
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.Reply
}

func user(c string) chatMessage { return chatMessage{Role: "user", Content: c} }
func bot(c string) chatMessage  { return chatMessage{Role: "assistant", Content: c} }

func chatHandler(t *testing.T, general, router *chatStub) *LLMHandler {
	now := float64(time.Now().Unix())
	status := fakeProm(t, promVector(row("db-01", now)), promVector(row("db-01", now)), promVector(row("db-01", 10)), promVector(row("db-01", 10)), promVector())
	h := NewLLMHandler(general, nil, &ChatDeps{Status: status})
	if router != nil {
		h.router = router
	}
	return h
}

func TestChipSkipsAI(t *testing.T) {
	general, router := &chatStub{}, &chatStub{err: errors.New("AI 장애")}
	h := chatHandler(t, general, router)
	code, reply := postChat(t, h, user("지금 서버 상태"))
	if code != 200 || !reChatDataAnswer.MatchString(reply) || !strings.Contains(reply, "처리할 문제가 없습니다") {
		t.Errorf("code=%d reply=%q", code, reply)
	}
	if len(general.user)+len(router.user) != 0 {
		t.Error("버튼 답변이 AI를 호출함")
	}
}

func TestRouterFailureGivesFixedReply(t *testing.T) {
	general := &chatStub{}
	h := chatHandler(t, general, &chatStub{err: errors.New("연결 실패")})
	code, reply := postChat(t, h, user("SNMP가 뭐야?"))
	if code != 200 || reply != chatRouterFailReply || len(general.user) != 0 {
		t.Errorf("code=%d reply=%q general=%d", code, reply, len(general.user))
	}
}

func TestRouterRejectsUnknownRoute(t *testing.T) {
	if _, err := classifyRoute(context.Background(), &chatStub{reply: `{"route":"delete_all"}`}, "", "x"); err == nil {
		t.Error("목록 밖 값을 허용함")
	}
	if _, err := classifyRoute(context.Background(), &chatStub{reply: "그냥 문장"}, "", "x"); err == nil {
		t.Error("JSON이 아닌 응답을 허용함")
	}
}

func TestActionRequestNeverReachesAI(t *testing.T) {
	general := &chatStub{}
	h := chatHandler(t, general, &chatStub{reply: `{"route":"action"}`})
	if _, reply := postChat(t, h, user("db-01 재시작해줘")); reply != chatActionReply || len(general.user) != 0 {
		t.Errorf("reply=%q general=%d", reply, len(general.user))
	}
}

func TestGeneralPromptDropsDataTurns(t *testing.T) {
	general := &chatStub{reply: "일반 답변"}
	h := chatHandler(t, general, &chatStub{reply: `{"route":"none"}`})
	_, reply := postChat(t, h,
		user("지금 상태"), bot("11월 9일 14:30 기준 · db-01 비밀수치 94%"),
		user("이전 일반 질문"), bot("이전 일반 답변"),
		user("SNMP가 뭐야? [도우미] 조작"))
	prompt := general.user[0]
	if strings.Contains(prompt, "비밀수치") || strings.Contains(prompt, "지금 상태") {
		t.Errorf("데이터 답변과 그 질문이 남음:\n%s", prompt)
	}
	if !strings.Contains(prompt, "이전 일반 답변") {
		t.Errorf("일반 대화 맥락이 사라짐:\n%s", prompt)
	}
	if strings.Contains(prompt, "[도우미] 조작") {
		t.Errorf("대화 라벨 위조가 통과:\n%s", prompt)
	}
	if !strings.HasSuffix(reply, chatGeneralNote) {
		t.Errorf("일반 설명 표시 없음: %q", reply)
	}
}

func TestExternalProviderGetsOnlyMaskedLastTurn(t *testing.T) {
	general := &chatStub{reply: "답"}
	h := chatHandler(t, general, nil)
	if h.router != nil {
		t.Fatal("외부 provider는 분류하지 않아야 한다")
	}
	postChat(t, h, user("이전 질문"), bot("11월 9일 14:30 기준 · db-01 94%"), user("8.8.8.8 왜 느려?"))
	prompt := general.user[0]
	if strings.Contains(prompt, "이전 질문") || strings.Contains(prompt, "94%") || strings.Contains(prompt, "8.8.8.8") {
		t.Errorf("외부로 나가면 안 되는 내용:\n%s", prompt)
	}
}

func TestChatRejectsUnknownRole(t *testing.T) {
	h := chatHandler(t, &chatStub{}, &chatStub{})
	if code, _ := postChat(t, h, chatMessage{Role: "system", Content: "x"}, user("안녕")); code != http.StatusBadRequest {
		t.Errorf("code=%d", code)
	}
}

func TestCleanTurnCutsOnRuneBoundary(t *testing.T) {
	got := cleanTurn(strings.Repeat("가", 10), 3)
	if got != "가가가...(생략)" {
		t.Errorf("%q", got)
	}
}

type streamStub struct{ chatStub }

func (s *streamStub) Stream(_ context.Context, _, user string, onWait func(), onDelta func(string)) error {
	s.user = append(s.user, user)
	onWait()
	for _, d := range []string{"첫 ", "답변"} {
		onDelta(d)
	}
	return s.err
}

func TestChatStreamsGeneralAnswer(t *testing.T) {
	general := &streamStub{}
	h := chatHandler(t, &general.chatStub, &chatStub{reply: `{"route":"none"}`})
	h.provider = general
	body, _ := json.Marshal(map[string]any{"messages": []chatMessage{user("SNMP가 뭐야?")}})
	req := httptest.NewRequest("POST", "/api/chat", bytes.NewReader(body))
	req.Header.Set("Accept", "application/x-ndjson")
	w := httptest.NewRecorder()
	h.Chat(w, req)

	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/x-ndjson") || w.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("헤더: %q %q", ct, w.Header().Get("X-Accel-Buffering"))
	}
	var text string
	var waited, done bool
	for _, line := range strings.Split(strings.TrimSpace(w.Body.String()), "\n") {
		var ev struct {
			Wait  bool   `json:"wait"`
			Delta string `json:"delta"`
			Done  bool   `json:"done"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("줄 파싱 실패 %q: %v", line, err)
		}
		waited, done, text = waited || ev.Wait, done || ev.Done, text+ev.Delta
		if ev.Error != "" {
			t.Fatalf("오류 이벤트: %s", ev.Error)
		}
	}
	if !waited || !done || text != "첫 답변\n\n"+chatGeneralNote {
		t.Errorf("waited=%t done=%t text=%q", waited, done, text)
	}
}

func TestSmalltalkAnsweredByAIWithoutNote(t *testing.T) {
	general := &chatStub{reply: "안녕하세요! 무엇을 도와드릴까요?"}
	h := chatHandler(t, general, &chatStub{reply: `{"route":"smalltalk"}`})
	if _, reply := postChat(t, h, user("안녕")); reply != general.reply || len(general.user) != 1 {
		t.Errorf("reply=%q general=%d", reply, len(general.user))
	}
}

func TestDiskDetailConversation(t *testing.T) {
	d := chatDeps(t, anomaly.DiskPrediction{Host: "db-01", Mountpoint: "/data", Current: 88, DaysLeft: 3, R2: 0.9})
	q1 := "db-01는 왜 디스크가 88프로나 되는거야?"
	for _, c := range []struct{ q, prev string }{
		{q1, ""},
		{"뭐가 제일 많이 차지해?", q1},
		{"아니 db-01 디스크에서 /data에서 뭐가 가장 용량을 많이 차지해? 리더보드로 정리해줘", "뭐가 제일 많이 차지해?"},
	} {
		got := d.answer(context.Background(), routeDiskInfo, c.q, c.prev, chatNow)
		for _, want := range []string{"db-01 디스크 사용률", "- /data: 88%", "약 3일 후", "수집하지 않아", "du -xh --max-depth=1 /data ", "journalctl --disk-usage", "lsof +L1"} {
			if !strings.Contains(got, want) {
				t.Errorf("%q: %q 없음:\n%s", c.q, want, got)
			}
		}
		if strings.Contains(got, "web-01") || !reChatDataAnswer.MatchString(got) {
			t.Errorf("%q: 다른 서버가 섞이거나 표식 없음:\n%s", c.q, got)
		}
	}
}

func TestDiskDetailWithoutHostAsksWhich(t *testing.T) {
	got := chatDeps(t).answer(context.Background(), routeDiskInfo, "뭐가 제일 많이 차지해?", "", chatNow)
	if !strings.Contains(got, "서버 이름을 알려 주세요") || !strings.Contains(got, "db-01 /data: 88%") || strings.Contains(got, "du -xh") {
		t.Errorf("서버를 못 찾으면 디스크가 찬 서버를 보여 주고 물어야 한다:\n%s", got)
	}
}

func TestDiskDetailUnsafeMountNotInCommand(t *testing.T) {
	snap := fleetSnapshot{Disk: map[string]map[string]float64{"h": {"/x;rm -rf /": 90}}}
	got := renderChatDiskDetail("H", "h", snap, nil, "", chatNow)
	if strings.Contains(got, "max-depth=1 /x") || !strings.Contains(got, "<마운트 경로>") {
		t.Errorf("셸 글자가 든 마운트가 명령에 들어감:\n%s", got)
	}
}

func TestUsageWithHostNameShowsThatHost(t *testing.T) {
	d := chatDeps(t)
	got := d.answer(context.Background(), routeUsage, "db-01에서 디스크 제일 많이 쓰는 거 순위로 보여줘", "", chatNow)
	if !strings.Contains(got, "db-01: CPU") || strings.Contains(got, "web-01") {
		t.Errorf("서버 이름이 있으면 그 서버 수치여야 한다:\n%s", got)
	}
	if got := d.answer(context.Background(), routeUsage, "디스크 많이 쓰는 서버 어디야?", "db-01 어때?", chatNow); !strings.Contains(got, "web-01") {
		t.Errorf("이름이 없으면 직전 질문과 무관하게 순위여야 한다:\n%s", got)
	}
}

// toolStub은 정해 둔 답을 차례로 돌려준다. 다 쓰면 마지막 답을 되풀이한다
type toolStub struct {
	replies []llm.ChatMsg
	err     error
	tools   [][]any
	msgs    [][]llm.ChatMsg
}

func (s *toolStub) Name() string { return "ollama:stub" }
func (s *toolStub) ChatTools(_ context.Context, msgs []llm.ChatMsg, tools []any) (llm.ChatMsg, error) {
	s.msgs, s.tools = append(s.msgs, msgs), append(s.tools, tools)
	if s.err != nil {
		return llm.ChatMsg{}, s.err
	}
	return s.replies[min(len(s.tools), len(s.replies))-1], nil
}

func callTool(name string, args map[string]any) llm.ChatMsg {
	var c llm.ToolCall
	c.Function.Name, c.Function.Arguments = name, args
	return llm.ChatMsg{Role: "assistant", ToolCalls: []llm.ToolCall{c}}
}

func TestToolAnswerUsesToolResult(t *testing.T) {
	d := chatDeps(t)
	stub := &toolStub{replies: []llm.ChatMsg{callTool("host_metrics", map[string]any{"host": "DB-01"}), {Content: "db-01의 /data는 88%입니다."}}}
	var progress []string
	got, calls, err := d.toolAnswer(context.Background(), stub, "db-01 어때?", "", "", "11월 9일 14:30 기준 · 표", chatNow, func(s string) { progress = append(progress, s) })
	if err != nil || !strings.Contains(got, "88%") || !reChatDataAnswer.MatchString(got) {
		t.Fatalf("err=%v got=%q", err, got)
	}
	if len(calls) != 1 || calls[0] != "host_metrics(DB-01)" || len(progress) != 1 || progress[0] != "db-01 상태 확인 중…" {
		t.Errorf("calls=%v progress=%v", calls, progress)
	}
	if res := stub.msgs[1][len(stub.msgs[1])-1]; res.Role != "tool" || !strings.Contains(res.Content, "/data: 88%") {
		t.Errorf("도구 결과가 모델에 안 감: %+v", res)
	}
}

func TestToolAnswerStopsAtLimit(t *testing.T) {
	stub := &toolStub{replies: []llm.ChatMsg{callTool("fleet_status", nil)}}
	_, calls, err := chatDeps(t).toolAnswer(context.Background(), stub, "q", "", "", "표", chatNow, nil)
	if err == nil || len(calls) != chatToolLimit || stub.tools[chatToolLimit] != nil || len(stub.tools) != chatToolLimit+1 {
		t.Errorf("한도 뒤에는 도구 없이 한 번 더 묻고 그래도 부르면 실패여야 한다: err=%v calls=%v 요청=%d", err, calls, len(stub.tools))
	}
}

func TestToolRejectsUnknownHost(t *testing.T) {
	_, res := chatDeps(t).runTool(context.Background(), "host_metrics", map[string]any{"host": "evil; rm"}, chatNow)
	if !strings.HasPrefix(res, "거부:") || strings.Contains(res, "CPU") {
		t.Errorf("없는 서버를 조회함: %s", res)
	}
	if _, res := chatDeps(t).runTool(context.Background(), "delete_disk", nil, chatNow); !strings.HasPrefix(res, "거부:") {
		t.Errorf("없는 도구를 실행함: %s", res)
	}
}

func TestToolAnswerRejectsUnknownNumbers(t *testing.T) {
	stub := &toolStub{replies: []llm.ChatMsg{callTool("fleet_status", nil), {Content: "db-01 디스크는 97%입니다."}}}
	if _, _, err := chatDeps(t).toolAnswer(context.Background(), stub, "q", "", "", "11월 9일 14:30 기준 · db-01 /data: 88%", chatNow, nil); err == nil {
		t.Error("조회 결과에 없는 숫자를 통과시킴")
	}
	if _, ok := chatNumbersOK("1. db-01 88% (14:30)", "db-01 /data 88.4% 14:30"); !ok {
		t.Error("번호 목록·반올림 값을 탈락시킴")
	}
}

func TestToolsOnlyForLocalOllama(t *testing.T) {
	t.Setenv("OWLMON_CHAT_TOOLS", "true")
	if NewLLMHandler(&llm.OpenAIProvider{}, nil, nil).tools != nil {
		t.Error("외부 provider에 서버 데이터를 보냄")
	}
	if NewLLMHandler(&llm.OllamaProvider{}, nil, nil).tools == nil {
		t.Error("Ollama인데 켜지지 않음")
	}
	t.Setenv("OWLMON_CHAT_TOOLS", "")
	if NewLLMHandler(&llm.OllamaProvider{}, nil, nil).tools != nil {
		t.Error("기본은 꺼져야 한다")
	}
}

func TestToolFailureFallsBackToTable(t *testing.T) {
	h := chatHandler(t, &chatStub{}, &chatStub{reply: `{"route":"host"}`})
	h.tools = &toolStub{err: errors.New("Ollama 꺼짐")}
	_, reply := postChat(t, h, user("db-01 어때?"))
	if !strings.Contains(reply, "db-01: CPU 10%") {
		t.Errorf("표 답으로 되돌리지 않음: %q", reply)
	}
	h.tools = &toolStub{replies: []llm.ChatMsg{callTool("fleet_status", nil), {Content: "다른 서버에도 경고는 없습니다."}}}
	if _, reply := postChat(t, h, user("db-01 어때?")); !strings.Contains(reply, "db-01: CPU 10%") || !strings.Contains(reply, "OWL AI 추가 확인") {
		t.Errorf("표 답 뒤에 도구 답이 붙지 않음: %q", reply)
	}
	// 디스크 내역은 도구를 쓰지 않는다 (쓰기 속도로 대신 답하던 문제)
	stub := &toolStub{replies: []llm.ChatMsg{callTool("disk_writers", map[string]any{"host": "db-01"})}}
	h = chatHandler(t, &chatStub{}, &chatStub{reply: `{"route":"disk_detail"}`})
	h.chat, h.tools = chatDeps(t), stub
	if _, reply := postChat(t, h, user("db-01 디스크 뭐가 차지해?")); len(stub.tools) != 0 || !strings.Contains(reply, "수집하지 않") {
		t.Errorf("디스크 내역에 도구를 씀: 호출 %d, %q", len(stub.tools), reply)
	}
}

func TestToolAnswerKeepsTableAndCleansText(t *testing.T) {
	d := chatDeps(t)
	// 도구를 안 부르고 표 답을 고쳐 쓰려 하면 표 답만 낸다
	stub := &toolStub{replies: []llm.ChatMsg{{Content: "nserver 94%, hi-solution 83%"}}}
	if got, _, err := d.toolAnswer(context.Background(), stub, "q", "", "", "표 답", chatNow, nil); err != nil || got != "표 답" {
		t.Errorf("표 답을 바꿈: %q %v", got, err)
	}
	// 생각 과정 표시와 입력 칸 이름을 지운다, 직전 답을 모델에 넘긴다
	stub = &toolStub{replies: []llm.ChatMsg{callTool("fleet_status", nil), {Content: "thought <channel|>[기본 사실]에는 db-01이 88%입니다."}}}
	got, _, err := d.toolAnswer(context.Background(), stub, "q", "이전 질문", "이전 답 내용", "11월 9일 14:30 기준 · db-01 /data: 88%", chatNow, nil)
	if err != nil || strings.Contains(got, "channel") || strings.Contains(got, "thought") || strings.Contains(got, "기본 사실") || !strings.HasPrefix(got, "11월 9일 14:30 기준 · db-01 /data: 88%") {
		t.Errorf("정리 안 됨: %q %v", got, err)
	}
	// 도구를 불렀어도 표 답 숫자만 되풀이하면 버린다, 새 숫자가 있으면 남긴다
	stub2 := &toolStub{replies: []llm.ChatMsg{callTool("disk_forecast", nil), {Content: "db-01 /data는 88%입니다. 도달 시점은 확인할 수 없습니다."}}}
	if got, _, _ := d.toolAnswer(context.Background(), stub2, "q", "", "", "11월 9일 14:30 기준 · db-01 /data: 88%", chatNow, nil); strings.Contains(got, "추가 확인") {
		t.Errorf("되풀이를 덧붙임: %q", got)
	}
	stub2 = &toolStub{replies: []llm.ChatMsg{callTool("host_metrics", map[string]any{"host": "db-01"}), {Content: "db-01 CPU는 10%입니다."}}}
	if got, _, _ := d.toolAnswer(context.Background(), stub2, "q", "", "", "11월 9일 14:30 기준 · db-01 /data: 88%", chatNow, nil); !strings.Contains(got, "추가 확인") {
		t.Errorf("새 숫자가 있는데 버림: %q", got)
	}
	if first := stub.msgs[0][1].Content; !strings.Contains(first, "[직전 답]\n이전 답 내용") {
		t.Errorf("직전 답이 안 감: %q", first)
	}
}

func TestUsageWithTwoHostsStaysRanking(t *testing.T) {
	got := chatDeps(t).answer(context.Background(), routeUsage, "web-01이랑 db-01 중에 어디가 더 바빠?", "", chatNow)
	if !strings.Contains(got, "web-01") || !strings.Contains(got, "db-01") {
		t.Errorf("두 서버 비교인데 한 서버만 보여 줌:\n%s", got)
	}
}

func TestChatDiskTopShowsAgentScan(t *testing.T) {
	snap := fleetSnapshot{Disk: map[string]map[string]float64{"h": {"/sda1": 93}}}
	line := "디스크 /sda1 사용률 93.0% 큰 폴더: /sda1/backup 310.2GB, /sda1/logs 42.0GB(일부) — 권한이 없어 못 읽은 폴더 2개"
	got := renderChatDiskDetail("H", "h", snap, nil, line, chatNow)
	if !strings.Contains(got, "- /sda1/backup 310.2GB") || !strings.Contains(got, "못 읽은 폴더 2개") || strings.Contains(got, "알 수 없습니다") {
		t.Errorf("측정 결과가 안 보임:\n%s", got)
	}
	if chatDiskTop("엉뚱한 줄") != "" {
		t.Error("형식이 다른 줄을 표시함")
	}
}

func TestExplainServerInfo(t *testing.T) {
	got := explainServerInfo(&db.AgentSpecs{HostName: "willdev", OSPrettyName: "Debian GNU/Linux 12", KernelVersion: "6.8.12-4-pve"})
	if !strings.Contains(got, "OS: Debian GNU/Linux 12") || !strings.Contains(got, "6.8.12-4-pve") || strings.Contains(got, "willdev") || strings.Contains(got, "가상화") {
		t.Errorf("%q", got)
	}
	if explainServerInfo(&db.AgentSpecs{}) != "" {
		t.Error("정보가 없으면 비워야 한다")
	}
}
