package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/seongJae/owlmon/server/alert"
	"github.com/seongJae/owlmon/server/anomaly"
	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/dpm"
	"github.com/seongJae/owlmon/server/llm"
	"github.com/seongJae/owlmon/server/loginsight"
	"github.com/seongJae/owlmon/server/prom"
	"github.com/seongJae/owlmon/server/ssl"
	"github.com/seongJae/owlmon/server/synthetic"
)

const (
	routeOverview = "overview"
	routeHost     = "host"
	routeUsage    = "usage"
	routeDisk     = "disk_forecast"
	routeDiskInfo = "disk_detail" // 한 서버 디스크 안에서 무엇이 차지하는지 — 폴더·파일별 크기는 수집하지 않는다
	routeSSL      = "ssl"
	routeHistory  = "alert_history"
	routeInsights = "insights"
	routeAction   = "action"
	routeNone     = "none"
	routeSmall    = "smalltalk" // 인사·감사 — AI가 답하되 "일반 설명" 표시는 붙이지 않는다

	chatListLimit       = 8
	chatActionReply     = "OWL AI는 조회와 설명만 할 수 있어 직접 실행하지 못합니다. 작업이 필요하면 설치 업체나 담당자에게 요청해 주세요."
	chatRouterFailReply = "AI 연결에 실패했습니다. 아래 버튼을 누르거나 \"지금 서버 상태\"라고 입력하면 AI 없이 조회합니다."
	chatGeneralNote     = "(일반적인 설명입니다. 이 기관 서버의 실제 상태를 확인한 답변이 아닙니다.)"
	chatFetchFailed     = "상태를 조회하지 못했습니다. 문제가 없다는 뜻이 아닙니다. 잠시 후 다시 시도하거나 '지금 상태' 메뉴를 확인해 주세요."
)

var validRoutes = map[string]bool{
	routeOverview: true, routeHost: true, routeUsage: true, routeDisk: true, routeDiskInfo: true, routeSSL: true,
	routeHistory: true, routeInsights: true, routeAction: true, routeNone: true, routeSmall: true,
}

// 화면 버튼과 글자까지 같아야 한다 — AI가 멈춰도 이 답변은 나가도록 분류를 거치지 않는다
var chipRoutes = map[string]string{
	"지금 서버 상태":    routeOverview,
	"디스크 언제 차?":   routeDisk,
	"인증서 만료 확인":   routeSSL,
	"어제 알림 내역":    routeHistory,
	"AI 로그 분석 결과": routeInsights,
}

var chatKST = time.FixedZone("KST", 9*3600)

// 데이터 답변을 일반 대화 맥락에서 빼는 표식이다. 모든 데이터 답변은 chatHeader로 시작한다
var reChatDataAnswer = regexp.MustCompile(`^\d{1,2}월 \d{1,2}일 \d{2}:\d{2} 기준`)

func chatHeader(now time.Time) string {
	return fmt.Sprintf("%d월 %d일 %02d:%02d 기준", now.Month(), now.Day(), now.Hour(), now.Minute())
}

// 대화 라벨을 넣어 다른 턴처럼 보이게 만드는 것을 막는다
var turnLabels = strings.NewReplacer("[사용자]", "(사용자)", "[도우미]", "(도우미)", "[질문]", "(질문)", "[직전 질문]", "(직전 질문)")

func cleanTurn(s string, maxRunes int) string {
	s = turnLabels.Replace(strings.TrimSpace(s))
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "...(생략)"
	}
	return s
}

func classifyRoute(ctx context.Context, p llm.Provider, prev, q string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	user := "[질문] " + cleanTurn(q, 500)
	if prev != "" {
		user = "[직전 질문] " + cleanTurn(prev, 500) + "\n" + user
	}
	text, err := p.Complete(ctx, llm.SystemPromptChatRouter, user)
	if err != nil {
		return "", err
	}
	var out struct {
		Route string `json:"route"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return "", fmt.Errorf("분류 응답 파싱 실패: %w", err)
	}
	if !validRoutes[out.Route] {
		return "", fmt.Errorf("목록 밖 분류: %q", out.Route)
	}
	return out.Route, nil
}

// viewer도 GET으로 볼 수 있는 데이터만 둔다. 챗봇이 조회 권한을 넓히지 않게 하기 위함이다
type ChatDeps struct {
	Status           *StatusHandler
	Checker          *alert.Checker
	History          *db.AlertHistoryStore
	Insights         *loginsight.Store
	Health           func() loginsight.Health
	SNMP             *db.SNMPDeviceStore
	Synthetic        *db.SyntheticStore
	SyntheticChecker *synthetic.Checker
	DPM              *db.DPMStore
	DPMPoller        *dpm.Poller
	Logs             *db.LogStore // 도구 답변(recent_logs, disk_writers)용. nil이면 그 도구는 꺼져 있다고 답한다
}

// 호스트·마운트는 인증 없는 수집 경로에서 오는 값이라 줄을 위조하거나 서식을 깨지 못하게 한다
func chatLabel(s string) string { return chatCut(s, 64) }

func chatCut(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case r == '*' || r == '`':
			return -1
		}
		return r
	}, s)
	r := []rune(strings.TrimSpace(s))
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return string(r)
}

func capLines(items []string) []string {
	if len(items) <= chatListLimit {
		return items
	}
	out := append([]string{}, items[:chatListLimit]...)
	return append(out, fmt.Sprintf("- 외 %d개 항목", len(items)-chatListLimit))
}

// 안내문은 판정 바로 다음에 둔다. 첫 줄은 데이터 답변 표식이라 앞에 넣을 수 없다
func withNote(answer, note string) string {
	if note == "" {
		return answer
	}
	first, rest, ok := strings.Cut(answer, "\n\n")
	if !ok {
		return joinChat(answer, note)
	}
	return joinChat(first, note, rest)
}

func joinChat(blocks ...string) string {
	out := blocks[:0:0]
	for _, b := range blocks {
		if b != "" {
			out = append(out, b)
		}
	}
	return strings.Join(out, "\n\n")
}

var reChatSafeHost = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func chatFindHost(q string, hosts []string) string {
	q = strings.ToLower(q)
	found := ""
	for _, h := range hosts {
		if !reChatSafeHost.MatchString(h) || len(h) <= len(found) {
			continue
		}
		re := regexp.MustCompile(`(?:^|[^a-z0-9._-])` + regexp.QuoteMeta(strings.ToLower(h)) + `(?:$|[^a-z0-9._-]|\.(?:$|[^a-z0-9]))`)
		if re.MatchString(q) {
			found = h
		}
	}
	return found
}

type chatPeriod struct {
	from, to time.Time
	label    string
}

var (
	reChatUnsupported = regexp.MustCompile(`재작년|작년|지지난|분기|상반기|하반기|올해|연초`)
	reChatDate        = regexp.MustCompile(`(\d{1,2})월(\d{1,2})일`)
	reChatRange       = regexp.MustCompile(`(?:최근|지난)(\d+)(시간|일|주|개월|달)|(\d+)(시간|일|주|개월|달)(?:간|동안|사이)`)
	reChatDaysAgo     = regexp.MustCompile(`(\d+)일전`)
	chatPeriodWords   = strings.NewReplacer("일주일", "1주", "주일", "주", "한달", "1개월", "이틀", "2일", "사흘", "3일")
)

func chatNorm(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), "")) }

// 기간은 AI에게 맡기지 않는다 — 측정에서 "어제 밤"을 24시간으로 잘못 읽었다
func chatParsePeriod(q string, now time.Time) (p chatPeriod, found, unsupported bool) {
	n := chatPeriodWords.Replace(chatNorm(q))
	if reChatUnsupported.MatchString(n) {
		return chatPeriod{}, false, true
	}
	now = now.In(chatKST)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, chatKST)
	monday := today.AddDate(0, 0, -(int(today.Weekday())+6)%7)
	month := today.AddDate(0, 0, 1-today.Day())
	has := func(ws ...string) bool {
		for _, w := range ws {
			if strings.Contains(n, w) {
				return true
			}
		}
		return false
	}
	clip := func(t time.Time) time.Time {
		if t.After(now) {
			return now
		}
		return t
	}
	switch {
	case reChatDate.MatchString(n):
		m := reChatDate.FindStringSubmatch(n)
		mo, _ := strconv.Atoi(m[1])
		d, _ := strconv.Atoi(m[2])
		t := time.Date(now.Year(), time.Month(mo), d, 0, 0, 0, 0, chatKST)
		if t.After(now) {
			t = t.AddDate(-1, 0, 0)
		}
		if t.Month() != time.Month(mo) || t.Day() != d {
			return chatPeriod{}, false, true
		}
		return chatPeriod{t, t.AddDate(0, 0, 1), fmt.Sprintf("%d월 %d일", mo, d)}, true, false
	// 짧은 낱말은 공백을 지운 문장에서 "지금 주요"처럼 단어를 넘어 걸리므로 원문에서 찾는다
	case has("그저께") || strings.Contains(q, "그제"):
		return chatPeriod{today.AddDate(0, 0, -2), today.AddDate(0, 0, -1), "그저께"}, true, false
	case has("어제밤", "어젯밤", "간밤", "지난밤"):
		return chatPeriod{today.Add(-6 * time.Hour), clip(today.Add(6 * time.Hour)), "어젯밤(18시~6시)"}, true, false
	case has("어제", "어저께"):
		return chatPeriod{today.AddDate(0, 0, -1), today, "어제"}, true, false
	case has("오늘새벽"):
		return chatPeriod{today, clip(today.Add(6 * time.Hour)), "오늘 새벽(0시~6시)"}, true, false
	case has("오늘") || strings.Contains(q, "금일"):
		return chatPeriod{today, now, "오늘"}, true, false
	case has("지난주", "저번주"):
		return chatPeriod{monday.AddDate(0, 0, -7), monday, "지난주(월~일)"}, true, false
	case has("이번주") || strings.Contains(q, "금주"):
		return chatPeriod{monday, now, "이번 주"}, true, false
	case has("지난달", "저번달"):
		return chatPeriod{month.AddDate(0, -1, 0), month, "지난달"}, true, false
	case has("이번달") || strings.Contains(q, "금월"):
		return chatPeriod{month, now, "이번 달"}, true, false
	}
	if m := reChatRange.FindStringSubmatch(n); m != nil {
		s, unit := m[1], m[2]
		if s == "" {
			s, unit = m[3], m[4]
		}
		v, err := strconv.Atoi(s)
		if err != nil || v <= 0 || v > 366 {
			return chatPeriod{}, false, true
		}
		var from time.Time
		switch unit {
		case "시간":
			from = now.Add(-time.Duration(v) * time.Hour)
		case "일":
			from = now.AddDate(0, 0, -v)
		case "주":
			from = now.AddDate(0, 0, -7*v)
		default:
			from = now.AddDate(0, -v, 0)
		}
		return chatPeriod{from, now, "최근 " + s + unit}, true, false
	}
	if m := reChatDaysAgo.FindStringSubmatch(n); m != nil {
		v, err := strconv.Atoi(m[1])
		if err != nil || v > 366 {
			return chatPeriod{}, false, true
		}
		t := today.AddDate(0, 0, -v)
		return chatPeriod{t, t.AddDate(0, 0, 1), m[1] + "일 전"}, true, false
	}
	return chatPeriod{}, false, false
}

func (d *ChatDeps) answer(ctx context.Context, route, q, prev string, now time.Time) string {
	now = now.In(chatKST)
	head := chatHeader(now)
	snap := d.Status.snapshot()
	failed := head + " · " + chatFetchFailed

	// 버튼은 전체 조회다. 직전 대화의 서버로 좁히면 다른 서버의 위험이 답변에서 사라진다
	host := ""
	if _, isChip := chipRoutes[strings.TrimSpace(q)]; !isChip {
		host = chatFindHost(q, snap.hosts())
		if host == "" && (route == routeHost || route == routeDiskInfo) {
			host = chatFindHost(prev, snap.hosts())
		}
	}

	note := ""
	switch route {
	case routeOverview, routeHost, routeUsage:
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, chatKST)
		if p, ok, unsupported := chatParsePeriod(q, now); unsupported || (ok && (p.from.Before(today) || p.to.Before(now))) {
			note = "과거 시점의 수치는 조회할 수 없어 지금 기준으로 답합니다."
		}
	case routeHistory, routeInsights:
		if snap.Failed && len(snap.Seen) == 0 {
			note = "서버 목록을 조회하지 못해 서버를 구분하지 않고 전체 기준으로 답합니다."
		}
	}

	switch route {
	case routeHost, routeOverview, routeUsage, routeDisk, routeDiskInfo:
		if snap.Failed {
			return failed
		}
	}

	switch route {
	case routeHost:
		if host != "" {
			return withNote(renderChatHost(head, host, snap, now), note)
		}
		fallthrough
	case routeOverview:
		others, err := d.otherProblems(ctx, snap)
		if err != nil {
			log.Printf("[chat] 장비 상태 조회 실패: %v", err)
			return failed
		}
		high, err := d.highInsights(ctx, now)
		if err != nil {
			log.Printf("[chat] 로그 분석 조회 실패: %v", err)
			return failed
		}
		if route == routeHost {
			note = joinChat("그 이름의 서버를 찾지 못해 전체 현황을 보여드립니다.", note)
		}
		return withNote(renderChatOverview(head, snap, others, high, now), note)
	case routeUsage:
		// 순위 질문이어도 서버 하나를 말했으면 그 서버 수치를 원한 것이다. 둘 이상이면 비교라 순위를 보여 준다
		if host != "" && chatFindHost(strings.ReplaceAll(strings.ToLower(q), strings.ToLower(host), ""), snap.hosts()) == "" {
			return withNote(renderChatHost(head, host, snap, now), note)
		}
		return withNote(renderChatUsage(head, q, snap), note)
	case routeDiskInfo:
		if host == "" {
			return withNote(renderChatUsage(head, "디스크", snap), "어느 서버 디스크인지 서버 이름을 알려 주세요.")
		}
		top := ""
		if d.Logs != nil {
			var err error
			if top, err = d.Logs.LatestLine(ctx, host, "disk-top", now.Add(-24*time.Hour)); err != nil {
				log.Printf("[chat] 큰 폴더 기록 조회 실패: %v", err)
			}
		}
		return renderChatDiskDetail(head, host, snap, d.Checker.Predictor.GetPredictions(), top, now)
	case routeDisk:
		return renderChatDisk(head, d.Checker.Predictor.GetPredictions(), snap, host)
	case routeSSL:
		return renderChatSSL(head, d.Checker.SSLChecker.GetResults(), now)
	case routeHistory:
		return withNote(d.answerHistory(ctx, head, q, host, now), note)
	case routeInsights:
		return withNote(d.answerInsights(ctx, head, host, now), note)
	}
	return failed
}

type chatProblem struct {
	label, unit string
	total       int
	bad         []string
}

func (d *ChatDeps) otherProblems(ctx context.Context, snap fleetSnapshot) ([]chatProblem, error) {
	var out []chatProblem
	if d.SNMP != nil {
		devices, err := d.SNMP.List(ctx)
		if err != nil {
			return nil, err
		}
		if len(devices) > 0 {
			rs, err := prom.Query(d.Status.prometheusURL, "snmp_device_up")
			if err != nil {
				return nil, err
			}
			up := map[string]bool{}
			for _, r := range rs {
				up[r.Metric["device"]] = r.Value > 0
			}
			g := chatProblem{label: "네트워크 장비", unit: "대", total: len(devices)}
			for _, dev := range devices {
				if !up[dev.Name] {
					g.bad = append(g.bad, chatLabel(dev.Name))
				}
			}
			out = append(out, g)
		}
	}

	web := chatProblem{label: "웹사이트", unit: "곳"}
	if d.Synthetic != nil && d.SyntheticChecker != nil {
		monitors, err := d.Synthetic.List(ctx)
		if err != nil {
			return nil, err
		}
		latest := d.SyntheticChecker.GetLatest()
		for _, m := range monitors {
			if !m.Enabled {
				continue
			}
			web.total++
			if r, ok := latest[m.ID]; ok && !r.Success {
				web.bad = append(web.bad, chatLabel(m.Name))
			}
		}
	}
	if d.Checker != nil && d.Checker.SSLChecker != nil {
		for _, c := range d.Checker.SSLChecker.GetResults() {
			web.total++
			if c.Status == "expired" {
				web.bad = append(web.bad, chatLabel(c.Domain)+" 인증서 만료")
			}
		}
	}
	if web.total > 0 {
		out = append(out, web)
	}

	if d.DPM != nil && d.DPMPoller != nil {
		instances, err := d.DPM.List(ctx)
		if err != nil {
			return nil, err
		}
		if len(instances) > 0 {
			latest := d.DPMPoller.GetLatest()
			g := chatProblem{label: "데이터베이스", unit: "개", total: len(instances)}
			for _, inst := range instances {
				if r, ok := latest[inst.ID]; ok && r.Metrics.Error != "" {
					g.bad = append(g.bad, chatLabel(inst.Name))
				}
			}
			out = append(out, g)
		}
	}
	return out, nil
}

func (d *ChatDeps) recentInsights(ctx context.Context, now time.Time) ([]loginsight.Insight, error) {
	return d.Insights.List(ctx, loginsight.Filter{From: now.Add(-24 * time.Hour), Limit: 200})
}

func (d *ChatDeps) highInsights(ctx context.Context, now time.Time) (int, error) {
	if d.Insights == nil || d.Health == nil {
		return 0, nil
	}
	items, err := d.recentInsights(ctx, now)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, g := range groupChatInsights(items, "") {
		if g.severity == loginsight.SeverityCritical || g.severity == loginsight.SeverityHigh {
			n++
		}
	}
	return n, nil
}

func renderChatAlertLine(a ActiveAlert, seen map[string]time.Time, now time.Time) string {
	msg := strings.NewReplacer("임계값", "기준", "(경고 ", "(기준 ").Replace(chatCut(a.Message, 200))
	if a.Category == "down" {
		msg = "서버와 연결이 끊김"
		if t, ok := seen[a.Host]; ok {
			msg += fmt.Sprintf(" (마지막 수신 %s 전)", chatAgo(now.Sub(t)))
		}
	}
	line := "- " + chatLabel(a.Host) + ": " + msg
	if a.Acked {
		line += " (확인함)"
	}
	return line
}

func chatAgo(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%d일", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%d시간", int(d.Hours()))
	}
	return fmt.Sprintf("%d분", int(d.Minutes()))
}

func sortChatAlerts(alerts []ActiveAlert) {
	rank := func(a ActiveAlert) int {
		r := 2
		switch {
		case a.Category == "down":
			r = 0
		case a.Severity == "critical":
			r = 1
		}
		if a.Acked {
			r += 3
		}
		return r
	}
	sort.SliceStable(alerts, func(i, j int) bool {
		if ri, rj := rank(alerts[i]), rank(alerts[j]); ri != rj {
			return ri < rj
		}
		if alerts[i].Value != alerts[j].Value {
			return alerts[i].Value > alerts[j].Value
		}
		return alerts[i].Host < alerts[j].Host
	})
}

func renderChatOverview(head string, snap fleetSnapshot, others []chatProblem, highInsights int, now time.Time) string {
	var active []ActiveAlert
	for _, a := range snap.Alerts {
		if !a.InMaintenance {
			active = append(active, a)
		}
	}
	sortChatAlerts(active)

	var critical, warning, acked []string
	crit, warn, ackN := 0, 0, 0
	for _, a := range active {
		line := renderChatAlertLine(a, snap.Seen, now)
		switch {
		case a.Acked:
			ackN++
			acked = append(acked, line)
		case a.Severity == "critical":
			crit++
			critical = append(critical, line)
		default:
			warn++
			warning = append(warning, line)
		}
	}

	badOthers := 0
	var otherLines []string
	var fine []string
	for _, g := range others {
		if len(g.bad) == 0 {
			fine = append(fine, g.label)
			continue
		}
		badOthers += len(g.bad)
		names := g.bad
		more := ""
		if len(names) > 3 {
			more = fmt.Sprintf(" 외 %d%s", len(names)-3, g.unit)
			names = names[:3]
		}
		otherLines = append(otherLines, fmt.Sprintf("- %s 문제 %d%s: %s%s", g.label, len(g.bad), g.unit, strings.Join(names, ", "), more))
	}

	hosts := snap.hosts()
	verdict := ""
	switch {
	case len(hosts) == 0:
		verdict = "등록된 서버가 없습니다"
	case len(snap.Down) == len(hosts):
		verdict = fmt.Sprintf("서버 %d대 모두 응답이 없습니다. 서버가 아니라 수집 경로 문제일 수도 있습니다", len(hosts))
	case crit+warn > 0:
		verdict = fmt.Sprintf("처리할 문제 %d건 (위험 %d · 주의 %d)", crit+warn, crit, warn)
	case badOthers > 0:
		verdict = "서버 경고는 없지만 다른 장비에 문제가 있습니다"
	default:
		verdict = "처리할 문제가 없습니다"
	}

	section := func(title string, lines []string) string {
		if len(lines) == 0 {
			return ""
		}
		return "**" + title + "**\n" + strings.Join(capLines(lines), "\n")
	}

	var extra []string
	if ackN > 0 {
		extra = append(extra, fmt.Sprintf("확인함 %d건", ackN))
	}
	if n := len(snap.Maint); n > 0 {
		extra = append(extra, fmt.Sprintf("점검 중 %d대 제외", n))
	}
	if len(fine) > 0 {
		extra = append(extra, strings.Join(fine, "·")+" 문제 없음")
	}

	insightLine := ""
	if highInsights > 0 {
		insightLine = fmt.Sprintf("AI 로그 분석(AI 추정)에서 위험 이상 %d건이 있습니다. '로그' 메뉴의 'AI 분석 결과'에서 확인해 주세요.", highInsights)
	}

	return joinChat(
		head+" · "+verdict,
		section("위험", critical),
		section("주의", warning),
		section("확인함", acked),
		section("다른 장비", otherLines),
		strings.Join(extra, " · "),
		insightLine,
		"자세히 보기: '지금 상태' 메뉴 (서비스 점검 결과는 포함하지 않습니다)",
	)
}

func renderChatHost(head, host string, snap fleetSnapshot, now time.Time) string {
	name := chatLabel(host)
	maint := ""
	for _, m := range snap.Maint {
		if m == host {
			maint = "점검 중입니다 (알림 꺼짐)."
		}
	}
	if snap.Down[host] {
		return joinChat(
			fmt.Sprintf("%s · %s: 응답 없음 (마지막 수신 %s 전)", head, name, chatAgo(now.Sub(snap.Seen[host]))),
			"현재 수치는 알 수 없습니다.",
			maint,
			"자세히 보기: '지금 상태' 메뉴",
		)
	}

	var mounts []string
	for m := range snap.Disk[host] {
		mounts = append(mounts, m)
	}
	sort.Slice(mounts, func(i, j int) bool { return snap.Disk[host][mounts[i]] > snap.Disk[host][mounts[j]] })
	var disks []string
	for _, m := range mounts {
		disks = append(disks, fmt.Sprintf("- %s: %.0f%%", chatLabel(m), snap.Disk[host][m]))
	}

	var alerts []ActiveAlert
	for _, a := range snap.Alerts {
		if a.Host == host {
			alerts = append(alerts, a)
		}
	}
	sortChatAlerts(alerts)
	alertBlock := "현재 경고 없음"
	if len(alerts) > 0 {
		var lines []string
		for _, a := range alerts {
			label := "주의"
			if a.Severity == "critical" {
				label = "위험"
			}
			lines = append(lines, strings.Replace(renderChatAlertLine(a, snap.Seen, now), "- "+name+":", "- "+label+":", 1))
		}
		alertBlock = "**경고**\n" + strings.Join(capLines(lines), "\n")
	}

	diskBlock := ""
	if len(disks) > 0 {
		diskBlock = "**디스크**\n" + strings.Join(capLines(disks), "\n")
	}
	return joinChat(
		fmt.Sprintf("%s · %s: CPU %.0f%% · 메모리 %.0f%%", head, name, snap.CPU[host], snap.Mem[host]),
		diskBlock,
		alertBlock,
		maint,
		"자세히 보기: '지금 상태' 메뉴",
	)
}

func renderChatUsage(head, q string, snap fleetSnapshot) string {
	n := chatNorm(q)
	wantCPU := strings.Contains(n, "cpu") || strings.Contains(n, "씨피유")
	wantMem := strings.Contains(n, "메모리") || strings.Contains(n, "램")
	wantDisk := strings.Contains(n, "디스크") || strings.Contains(n, "용량")
	all := !wantCPU && !wantMem && !wantDisk

	type row struct {
		label string
		value float64
	}
	block := func(title string, rows []row) string {
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].value > rows[j].value })
		lines := make([]string, 0, len(rows))
		for _, r := range rows {
			lines = append(lines, fmt.Sprintf("- %s: %.0f%%", r.label, r.value))
		}
		return "**" + title + "**\n" + strings.Join(capLines(lines), "\n")
	}
	metric := func(values map[string]float64) []row {
		var rows []row
		for h, v := range values {
			if !snap.Down[h] {
				rows = append(rows, row{chatLabel(h), v})
			}
		}
		return rows
	}

	var up, down []string
	for _, h := range snap.hosts() {
		if snap.Down[h] {
			down = append(down, chatLabel(h))
		} else {
			up = append(up, h)
		}
	}
	first := fmt.Sprintf("%s · 응답 중인 서버 %d대 기준", head, len(up))
	if len(down) > 0 {
		names := down
		more := ""
		if len(names) > 3 {
			more = fmt.Sprintf(" 외 %d대", len(names)-3)
			names = names[:3]
		}
		first += " (제외: " + strings.Join(names, ", ") + more + ", 응답 없음)"
	}
	if len(up) == 0 {
		return first
	}

	cpu, mem, disk := "", "", ""
	if all || wantCPU {
		cpu = block("CPU 사용률", metric(snap.CPU))
	}
	if all || wantMem {
		mem = block("메모리 사용률", metric(snap.Mem))
	}
	if all || wantDisk {
		var rows []row
		for h, mounts := range snap.Disk {
			if snap.Down[h] {
				continue
			}
			best, bestV := "", -1.0
			for m, v := range mounts {
				if v > bestV {
					best, bestV = m, v
				}
			}
			rows = append(rows, row{chatLabel(h) + " " + chatLabel(best), bestV})
		}
		disk = block("디스크 사용률 (서버별 최대)", rows)
	}
	return joinChat(first, cpu, mem, disk, "자세히 보기: '지금 상태'에서 서버를 누른 뒤 '사용량 추이'")
}

func renderChatDisk(head string, preds []anomaly.DiskPrediction, snap fleetSnapshot, host string) string {
	footer := "최근 최대 6시간의 추세로 계산한 추정치입니다. 자세히 보기: '지금 상태'에서 서버를 누른 뒤 '사용량 추이'"
	scope := ""
	if host != "" {
		scope = chatLabel(host) + " "
	}
	var growing []anomaly.DiskPrediction
	flat, unstable, total, down := 0, 0, 0, 0
	for _, p := range preds {
		if host != "" && p.Host != host {
			continue
		}
		if snap.Down[p.Host] {
			down++
			continue
		}
		// 예측은 서버 재시작 전까지 메모리에 남는다. 더 이상 수집되지 않는 서버·마운트는 현재 값처럼 내보내지 않는다
		if _, live := snap.Disk[p.Host][p.Mountpoint]; !live {
			continue
		}
		total++
		switch {
		case p.DaysLeft < 0:
			flat++
		case p.R2 < 0.5:
			unstable++
		default:
			growing = append(growing, p)
		}
	}
	if total == 0 && down > 0 {
		return joinChat(head+" · "+scope+"응답이 없는 서버라 디스크 예측을 표시하지 않습니다.", "자세히 보기: '지금 상태' 메뉴")
	}
	if total == 0 {
		return joinChat(head+" · "+scope+"아직 디스크 예측 데이터가 없습니다. 서버 시작 후 1시간 정도 지나야 예측할 수 있습니다.", "자세히 보기: '지금 상태'에서 서버를 누른 뒤 '사용량 추이'")
	}
	sort.Slice(growing, func(i, j int) bool { return growing[i].DaysLeft < growing[j].DaysLeft })
	lines := make([]string, 0, len(growing))
	for _, p := range growing {
		if p.Current >= 95 {
			lines = append(lines, fmt.Sprintf("- %s %s: 현재 %.0f%%, 이미 95%% 이상입니다", chatLabel(p.Host), chatLabel(p.Mountpoint), p.Current))
			continue
		}
		when := fmt.Sprintf("약 %.0f일 후", p.DaysLeft)
		if p.DaysLeft < 1 {
			when = "하루 안에"
		}
		lines = append(lines, fmt.Sprintf("- %s %s: 현재 %.0f%%, 이 추세면 %s 95%% 도달", chatLabel(p.Host), chatLabel(p.Mountpoint), p.Current, when))
	}
	first := head + " · " + scope + "디스크가 늘어나는 추세가 뚜렷한 곳이 없습니다"
	if len(lines) > 0 {
		first = fmt.Sprintf("%s · %s디스크가 늘어나는 곳 %d개 (추정)", head, scope, len(lines))
	}
	var rest []string
	if flat > 0 {
		rest = append(rest, fmt.Sprintf("늘어나는 추세 없음 %d개", flat))
	}
	if unstable > 0 {
		rest = append(rest, fmt.Sprintf("추세가 불규칙해 예측 불가 %d개", unstable))
	}
	body := ""
	if len(lines) > 0 {
		body = strings.Join(capLines(lines), "\n")
	}
	return joinChat(first, body, strings.Join(rest, " · "), footer)
}

// 명령에 그대로 붙여 넣으므로 셸에서 특별한 뜻이 있는 글자가 든 마운트는 쓰지 않는다
var reChatSafeMount = regexp.MustCompile(`^/[A-Za-z0-9._/-]{0,63}$`)

// chatDiskTop은 에이전트의 큰 폴더 측정 줄("디스크 /x 사용률 93.0% 큰 폴더: a 3GB, b 1GB — 메모")을 목록으로 바꾼다
func chatDiskTop(line string) string {
	_, rest, ok := strings.Cut(line, "큰 폴더: ")
	if !ok {
		return ""
	}
	list, note, _ := strings.Cut(rest, " — ")
	var items []string
	for _, it := range strings.Split(list, ", ") {
		items = append(items, "- "+chatCut(it, 120))
	}
	out := "**큰 폴더 (에이전트가 최근 24시간 안에 잰 값)**\n" + strings.Join(capLines(items), "\n")
	if note != "" {
		out += "\n" + chatCut(note, 120) + ". (일부)는 그 폴더 안을 다 못 읽어 실제보다 작게 잡힌 값입니다."
	}
	return out
}

func renderChatDiskDetail(head, host string, snap fleetSnapshot, preds []anomaly.DiskPrediction, top string, now time.Time) string {
	mounts := make([]string, 0, len(snap.Disk[host]))
	for m := range snap.Disk[host] {
		mounts = append(mounts, m)
	}
	sort.Slice(mounts, func(i, j int) bool { return snap.Disk[host][mounts[i]] > snap.Disk[host][mounts[j]] })
	target := "<마운트 경로>"
	for _, m := range mounts {
		if reChatSafeMount.MatchString(m) {
			target = m
			break
		}
	}
	intro := "OWLmon은 마운트별 사용률만 수집하고 폴더·파일별 사용량은 수집하지 않아 무엇이 차지하는지는 알 수 없습니다. 그 서버에서 아래 명령으로 직접 확인하세요 (조회만 하는 명령입니다)."
	topBlock := chatDiskTop(top)
	if topBlock != "" {
		intro = "에이전트는 권한이 있는 폴더만 읽습니다. 정확히 보려면 그 서버에서 아래 명령으로 확인하세요 (조회만 하는 명령입니다)."
	}
	guide := joinChat(
		intro,
		"- 큰 폴더 순서: `sudo du -xh --max-depth=1 "+target+" 2>/dev/null | sort -h | tail -15`\n"+
			"- 로그(journal)가 쓰는 용량: `sudo journalctl --disk-usage`\n"+
			"- 지웠지만 아직 열려 있어 공간을 차지하는 파일: `sudo lsof +L1`",
		"지우거나 정리하기 전에는 설치 업체나 담당자와 상의하세요.",
	)
	if snap.Down[host] || len(mounts) == 0 {
		return joinChat(renderChatHost(head, host, snap, now), guide)
	}
	lines := make([]string, 0, len(mounts))
	for _, m := range mounts {
		lines = append(lines, fmt.Sprintf("- %s: %.0f%%", chatLabel(m), snap.Disk[host][m]))
	}
	// 예측 답의 머리말은 빼고 본문만 붙인다
	forecast := strings.TrimPrefix(renderChatDisk(head, preds, snap, host), head+" · ")
	return joinChat(
		fmt.Sprintf("%s · %s 디스크 사용률 (마운트별)", head, chatLabel(host)),
		strings.Join(capLines(lines), "\n"),
		"**가득 차는 시점**\n"+forecast,
		topBlock,
		guide,
	)
}

func renderChatSSL(head string, certs []ssl.CertInfo, now time.Time) string {
	footer := "6시간마다 점검합니다. 자세히 보기: '장비 → 웹사이트' 메뉴"
	if len(certs) == 0 {
		return joinChat(head+" · 등록된 인증서 점검 대상이 없습니다.", "자세히 보기: '장비 → 웹사이트' 메뉴")
	}
	sorted := append([]ssl.CertInfo{}, certs...)
	days := func(c ssl.CertInfo) int { return int(c.NotAfter.Sub(now).Hours() / 24) }
	sort.SliceStable(sorted, func(i, j int) bool {
		ei, ej := sorted[i].Status == "error", sorted[j].Status == "error"
		if ei != ej {
			return ei
		}
		return days(sorted[i]) < days(sorted[j])
	})
	soon, failed := 0, 0
	lines := make([]string, 0, len(sorted))
	for _, c := range sorted {
		name := chatLabel(c.Domain)
		if c.Status == "error" {
			failed++
			lines = append(lines, "- "+name+": 점검 실패 (만료일 모름)")
			continue
		}
		left := days(c)
		expiry := c.NotAfter.In(chatKST).Format("2006년 1월 2일")
		if c.NotAfter.Before(now) {
			soon++
			lines = append(lines, fmt.Sprintf("- %s: 만료됨 (%s)", name, expiry))
			continue
		}
		if left <= 30 {
			soon++
		}
		lines = append(lines, fmt.Sprintf("- %s: %d일 남음 (%s 만료)", name, left, expiry))
	}
	first := fmt.Sprintf("%s · 인증서 %d개 중 30일 안에 만료 %d개", head, len(sorted), soon)
	if failed > 0 {
		first += fmt.Sprintf(", 점검 실패 %d개", failed)
	}
	return joinChat(first, strings.Join(capLines(lines), "\n"), footer)
}

const chatHistoryLimit = 10000

func (d *ChatDeps) answerHistory(ctx context.Context, head, q, host string, now time.Time) string {
	p, found, unsupported := chatParsePeriod(q, now)
	if unsupported {
		return joinChat(head+" · 그 기간은 조회할 수 없습니다.", "어제, 지난주, 이번 달, 최근 N일처럼 물어봐 주세요. 자세히 보기: 화면 위쪽 종 아이콘(지난 알림)")
	}
	if d.History == nil {
		return joinChat(head+" · 알림 기록 저장소가 꺼져 있어 조회할 수 없습니다.", "자세히 보기: 화면 위쪽 종 아이콘(지난 알림)")
	}
	defaulted := false
	if !found {
		p = chatPeriod{now.Add(-24 * time.Hour), now, "최근 24시간"}
		defaulted = true
	}
	records, err := d.History.Search(ctx, db.AlertHistoryFilter{From: p.from, To: p.to, Host: host, Limit: chatHistoryLimit})
	if err != nil {
		log.Printf("[chat] 알림 기록 조회 실패: %v", err)
		return head + " · " + chatFetchFailed
	}
	return renderChatHistory(head, records, p, host, defaulted)
}

func renderChatHistory(head string, records []db.AlertRecord, p chatPeriod, host string, defaulted bool) string {
	crit, warn, info, recovered := 0, 0, 0, 0
	byTarget := map[string]int{}
	for _, r := range records {
		// info 등급에는 복구 말고 인증서 갱신 안내 등도 있어 제목으로 구분한다
		if strings.HasPrefix(r.Subject, "[복구]") {
			recovered++
			continue
		}
		switch r.Severity {
		case "critical":
			crit++
		case "warning":
			warn++
		default:
			info++
		}
		byTarget[chatLabel(r.Host)]++
	}
	total := crit + warn + info
	scope := p.label + " 전체"
	if host != "" {
		scope = p.label + " " + chatLabel(host)
	}
	count := fmt.Sprintf("%d건", total)
	if len(records) >= chatHistoryLimit {
		count += " 이상"
	}

	notes := "알림 건수는 장애 횟수가 아니며, 같은 문제가 30분마다 다시 기록될 수 있습니다. 점검 중인 서버의 알림은 기록되지 않습니다."
	if defaulted {
		notes = "지정한 기간이 없거나 해석하지 못해 최근 24시간 기준입니다. " + notes
	}
	footer := "자세히 보기: 화면 위쪽 종 아이콘(지난 알림)"
	if total == 0 {
		line := head + " · " + scope + ": 알림 기록이 없습니다"
		if recovered > 0 {
			line += fmt.Sprintf(" (복구 안내 %d건)", recovered)
		}
		return joinChat(line, notes, footer)
	}

	targets := make([]string, 0, len(byTarget))
	for t := range byTarget {
		targets = append(targets, t)
	}
	sort.Slice(targets, func(i, j int) bool {
		if byTarget[targets[i]] != byTarget[targets[j]] {
			return byTarget[targets[i]] > byTarget[targets[j]]
		}
		return targets[i] < targets[j]
	})
	lines := make([]string, 0, len(targets))
	for _, t := range targets {
		lines = append(lines, fmt.Sprintf("- %s: %d건", t, byTarget[t]))
	}
	first := fmt.Sprintf("%s · %s: 알림 %s (위험 %d · 주의 %d · 정보 %d)", head, scope, count, crit, warn, info)
	if recovered > 0 {
		first += fmt.Sprintf(" · 복구 안내 %d건 별도", recovered)
	}
	return joinChat(first, "**대상별**\n"+strings.Join(capLines(lines), "\n"), notes, footer)
}

type chatInsightGroup struct {
	hosts    []string
	severity loginsight.Severity
	category loginsight.Category
	count    int
}

var chatSeverityRank = map[loginsight.Severity]int{
	loginsight.SeverityCritical: 3, loginsight.SeverityHigh: 2, loginsight.SeverityMedium: 1, loginsight.SeverityLow: 0,
}

var chatSeverityLabel = map[loginsight.Severity]string{
	loginsight.SeverityCritical: "긴급", loginsight.SeverityHigh: "위험", loginsight.SeverityMedium: "주의", loginsight.SeverityLow: "정보",
}

var chatCategoryLabel = map[loginsight.Category]string{
	loginsight.CatAuth: "인증", loginsight.CatNetwork: "네트워크", loginsight.CatDisk: "디스크", loginsight.CatDB: "데이터베이스",
	loginsight.CatApp: "프로그램", loginsight.CatSecurity: "보안", loginsight.CatOther: "기타",
}

// 화면 카드와 같은 키로 묶는다. 요약문은 공격자가 로그로 유도할 수 있어 등급·분류만 쓴다
func groupChatInsights(items []loginsight.Insight, host string) []chatInsightGroup {
	index := map[string]int{}
	var out []chatInsightGroup
	for _, it := range items {
		if host != "" && it.HostName != host {
			continue
		}
		key := it.IncidentKey
		if key == "" {
			key = it.HostName + "|" + it.TemplateHash
		}
		if i, ok := index[key]; ok {
			out[i].count++
			if !slices.Contains(out[i].hosts, it.HostName) {
				out[i].hosts = append(out[i].hosts, it.HostName)
			}
			if chatSeverityRank[it.Severity] > chatSeverityRank[out[i].severity] {
				out[i].severity = it.Severity
			}
			continue
		}
		index[key] = len(out)
		out = append(out, chatInsightGroup{hosts: []string{it.HostName}, severity: it.Severity, category: it.Category, count: 1})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := chatSeverityRank[out[i].severity], chatSeverityRank[out[j].severity]; a != b {
			return a > b
		}
		return out[i].count > out[j].count
	})
	return out
}

func (d *ChatDeps) answerInsights(ctx context.Context, head, host string, now time.Time) string {
	footer := "내용과 조치 방법은 '로그' 메뉴의 'AI 분석 결과'에서 확인해 주세요."
	if d.Insights == nil || d.Health == nil {
		return joinChat(head+" · AI 로그 분석이 꺼져 있어 결과가 없습니다.", "'로그' 메뉴에서 원본 로그를 확인할 수 있습니다.")
	}
	items, err := d.recentInsights(ctx, now)
	if err != nil {
		log.Printf("[chat] 로그 분석 조회 실패: %v", err)
		return head + " · " + chatFetchFailed
	}
	return renderChatInsights(head, items, host, d.Health(), footer)
}

func renderChatInsights(head string, items []loginsight.Insight, host string, health loginsight.Health, footer string) string {
	groups := groupChatInsights(items, host)
	scope := "최근 24시간 전체"
	if host != "" {
		scope = "최근 24시간 " + chatLabel(host)
	}
	stale := ""
	if health.Failing() {
		stale = "AI 로그 분석이 최근 실패하고 있어 새 문제는 반영되지 않았을 수 있습니다."
		if health.LastSuccessAt != nil {
			stale = fmt.Sprintf("AI 로그 분석이 최근 실패하고 있어 %s 이후의 문제는 반영되지 않았을 수 있습니다.", health.LastSuccessAt.In(chatKST).Format("1월 2일 15:04"))
		}
	}
	if len(groups) == 0 {
		return joinChat(
			fmt.Sprintf("%s · AI 로그 분석 %s: 분석 결과가 없습니다", head, scope),
			stale,
			"로그 수집이 안 될 때도 0건으로 보이므로 이상이 없다는 뜻은 아닙니다.",
			footer,
		)
	}

	count := map[loginsight.Severity]int{}
	security := false
	var lines []string
	for _, g := range groups {
		count[g.severity]++
		if g.category == loginsight.CatSecurity || g.category == loginsight.CatAuth {
			security = true
		}
		if g.severity == loginsight.SeverityLow {
			continue
		}
		name := chatLabel(g.hosts[0])
		if n := len(g.hosts); n > 1 {
			name += fmt.Sprintf(" 외 %d대", n-1)
		}
		lines = append(lines, fmt.Sprintf("- %s · %s · %s · %d회 분석", name, chatSeverityLabel[g.severity], chatCategoryLabel[g.category], g.count))
	}
	first := fmt.Sprintf("%s · AI 로그 분석(AI 추정) %s: 문제 %d가지 (긴급 %d · 위험 %d · 주의 %d · 정보 %d)",
		head, scope, len(groups), count[loginsight.SeverityCritical], count[loginsight.SeverityHigh], count[loginsight.SeverityMedium], count[loginsight.SeverityLow])
	body := ""
	if len(lines) > 0 {
		body = strings.Join(capLines(lines), "\n")
	}
	secNote := ""
	if security {
		secNote = "보안 항목의 실제 침해 여부는 이 결과만으로 판단할 수 없습니다."
	}
	return joinChat(first, body, stale, secNote, footer)
}

// ── 도구 답변 (절충형): 분류된 표 답을 기본 사실로 주고, 모자라면 모델이 읽기 전용 도구를 더 부른다 ──

// ToolChatter — 도구 호출을 지원하는 로컬 모델 (지금은 Ollama만). 외부 provider는 서버 데이터가 밖으로 나가 쓰지 않는다
type ToolChatter interface {
	ChatTools(ctx context.Context, msgs []llm.ChatMsg, tools []any) (llm.ChatMsg, error)
	Name() string
}

const chatToolLimit = 3

func chatToolSpec(name, desc string, params ...[3]string) any {
	props := map[string]any{}
	var required []string
	for _, p := range params {
		props[p[0]] = map[string]any{"type": "string", "description": p[1]}
		if p[2] == "required" {
			required = append(required, p[0])
		}
	}
	return map[string]any{"type": "function", "function": map[string]any{
		"name": name, "description": desc,
		"parameters": map[string]any{"type": "object", "properties": props, "required": required},
	}}
}

var (
	toolHost    = [3]string{"host", "서버 이름 (조회 결과에 나온 이름 그대로)", "required"}
	toolHostOpt = [3]string{"host", "서버 이름. 비우면 전체 서버", ""}
	toolPeriod  = [3]string{"period", "기간. 예: 어제, 지난주, 최근 3일, 11월 3일. 비우면 최근 24시간", ""}
	chatTools   = []any{
		chatToolSpec("fleet_status", "전체 서버의 지금 상태: 응답 없는 서버, 경고, 장비·서비스 문제 요약"),
		chatToolSpec("host_metrics", "서버 하나의 지금 CPU·메모리·디스크(마운트별) 사용률과 경고", toolHost),
		chatToolSpec("disk_forecast", "디스크가 언제 95%에 도달할지 추세 예측", toolHostOpt),
		chatToolSpec("recent_logs", "수집된 원본 로그 최근 20줄", toolHostOpt,
			[3]string{"level", "로그 수준. ERROR, WARN, INFO 중 하나. 비우면 전체", ""}, toolPeriod),
		chatToolSpec("log_insights", "AI 로그 분석이 찾은 문제(해킹 시도, 백업 실패 등)", toolHostOpt),
		chatToolSpec("alert_history", "과거 기간에 보낸 알림 기록과 건수", toolPeriod, toolHostOpt),
		chatToolSpec("disk_writers", "최근 24시간 디스크가 급증했을 때 기록된 쓰기 많은 프로세스. 쓰는 속도일 뿐, 디스크 공간을 무엇이 차지하는지는 알 수 없다", toolHost),
	}
	chatToolLabels = map[string]string{
		"fleet_status": "전체 서버 상태", "host_metrics": "상태", "disk_forecast": "디스크 예측", "recent_logs": "로그",
		"log_insights": "AI 로그 분석 결과", "alert_history": "알림 기록", "disk_writers": "디스크 쓰기 기록",
	}
	reChatLogLevel = regexp.MustCompile(`^(?i:error|warn|warning|info|debug|fatal|critical)$`)
)

func toolArg(args map[string]any, k string) string {
	v, _ := args[k].(string)
	return strings.TrimSpace(v)
}

// runTool은 기존 답 함수를 그대로 부른다. host는 실제 서버 목록에 있는 이름만 받는다
func (d *ChatDeps) runTool(ctx context.Context, name string, args map[string]any, now time.Time) (label, result string) {
	head := chatHeader(now.In(chatKST))
	host := toolArg(args, "host")
	if host != "" {
		canon := ""
		for _, h := range d.Status.snapshot().hosts() {
			if strings.EqualFold(h, host) {
				canon = h
			}
		}
		if canon == "" {
			return "서버 이름 확인", "거부: " + chatLabel(host) + " 서버는 목록에 없습니다. 조회 결과에 나온 서버 이름만 쓰세요."
		}
		host = canon
	}
	label = chatToolLabels[name]
	if host != "" && name != "fleet_status" {
		label = chatLabel(host) + " " + label
	}
	label += " 확인 중…"
	needHost := func() bool { return host == "" && (name == "host_metrics" || name == "disk_writers") }
	if needHost() {
		return label, "거부: host가 필요합니다."
	}
	period := chatCut(toolArg(args, "period"), 40)
	switch name {
	case "fleet_status":
		return label, d.answer(ctx, routeOverview, "", "", now)
	case "host_metrics":
		return label, d.answer(ctx, routeHost, host, "", now)
	case "disk_forecast":
		return label, d.answer(ctx, routeDisk, host, "", now)
	case "log_insights":
		return label, d.answer(ctx, routeInsights, host, "", now)
	case "alert_history":
		return label, d.answer(ctx, routeHistory, strings.TrimSpace(period+" "+host), "", now)
	case "recent_logs":
		return label, d.recentLogs(ctx, head, host, toolArg(args, "level"), period, now.In(chatKST))
	case "disk_writers":
		if d.Logs == nil {
			return label, head + " · 로그 수집이 꺼져 있어 디스크 쓰기 기록이 없습니다."
		}
		line, err := d.Logs.LatestLine(ctx, host, "disk-watch", now.Add(-24*time.Hour))
		if err != nil {
			log.Printf("[chat] 디스크 쓰기 기록 조회 실패: %v", err)
			return label, head + " · " + chatFetchFailed
		}
		if line == "" {
			return label, head + " · " + chatLabel(host) + ": 최근 24시간 디스크 급증 기록이 없습니다. 에이전트는 10분 사이 1%p 이상 오를 때만 쓰기가 많은 프로세스를 기록합니다."
		}
		return label, head + " · " + chatLabel(host) + " 최근 디스크 급증 기록: " + chatCut(line, 300)
	}
	return "도구 확인", "거부: 없는 도구입니다."
}

func (d *ChatDeps) recentLogs(ctx context.Context, head, host, level, period string, now time.Time) string {
	if d.Logs == nil {
		return head + " · 로그 수집이 꺼져 있어 조회할 수 없습니다."
	}
	p, found, unsupported := chatParsePeriod(period, now)
	if !found || unsupported {
		p = chatPeriod{now.Add(-24 * time.Hour), now, "최근 24시간"}
	}
	if !reChatLogLevel.MatchString(level) {
		level = ""
	}
	res, err := d.Logs.Search(ctx, db.LogSearchParams{Host: host, Level: strings.ToUpper(level), From: p.from, To: p.to, Limit: 20})
	if err != nil {
		log.Printf("[chat] 로그 조회 실패: %v", err)
		return head + " · " + chatFetchFailed
	}
	scope := "전체 서버"
	if host != "" {
		scope = chatLabel(host)
	}
	lines := []string{fmt.Sprintf("%s · %s %s 로그 %d건 (최근 %d줄)", head, scope, p.label, res.Total, len(res.Records))}
	for _, r := range res.Records {
		lines = append(lines, fmt.Sprintf("- %s %s %s: %s", r.Timestamp.In(chatKST).Format("01-02 15:04"), chatLabel(r.Host), chatCut(r.Level, 10), chatCut(r.Line, 200)))
	}
	return strings.Join(lines, "\n")
}

var reChatNumber = regexp.MustCompile(`\d+(?:\.\d+)?`)
var reChatListNo = regexp.MustCompile(`(?m)^\s*\d+\.\s`)

// chatNumbersOK는 답의 숫자가 모두 조회 결과에 있는지 본다. 반올림한 값(88.4 → 88)까지는 허용한다
func chatNumbersOK(answer, sources string) (bad string, ok bool) {
	have := map[float64]bool{}
	for _, m := range reChatNumber.FindAllString(sources, -1) {
		v, _ := strconv.ParseFloat(m, 64)
		have[v] = true
		have[float64(int64(v+0.5))] = true
	}
	for _, m := range reChatNumber.FindAllString(reChatListNo.ReplaceAllString(answer, ""), -1) {
		if v, _ := strconv.ParseFloat(m, 64); !have[v] {
			return m, false
		}
	}
	return "", true
}

// 모델이 생각 과정 표시(<|channel|>thought …)나 입력 칸 이름을 답에 흘리는 것을 지운다
var (
	reChatThought   = regexp.MustCompile(`(?s)^.*<\|?channel\|?>`)
	reChatSpecialTk = regexp.MustCompile(`<\|[^<>|]{1,30}\|>|^\s*thought\b`)
	reChatInputTag  = regexp.MustCompile(`\[(?:기본 사실|질문|직전 질문|직전 답)\]`)
)

func chatCleanModelText(s string) string {
	s = reChatThought.ReplaceAllString(s, "")
	s = reChatSpecialTk.ReplaceAllString(s, "")
	s = reChatInputTag.ReplaceAllString(s, "조회 결과")
	return strings.TrimSpace(strings.ReplaceAll(s, "기본 사실", "조회 결과"))
}

// toolAnswer는 표 답(facts)을 그대로 두고, 모델이 도구로 새로 확인한 내용만 뒤에 덧붙인다.
// 도구를 안 불렀으면 facts만 낸다. 실패·시간 초과·수치 검사 탈락이면 err — 부른 쪽은 facts를 그대로 낸다
func (d *ChatDeps) toolAnswer(ctx context.Context, tc ToolChatter, q, prev, prevAnswer, facts string, now time.Time, progress func(string)) (answer string, calls []string, err error) {
	user := "[질문] " + cleanTurn(q, 500) + "\n\n[기본 사실]\n" + facts
	if prevAnswer != "" {
		user = "[직전 답]\n" + cleanTurn(prevAnswer, 1200) + "\n\n" + user
	}
	if prev != "" {
		user = "[직전 질문] " + cleanTurn(prev, 500) + "\n" + user
	}
	msgs := []llm.ChatMsg{{Role: "system", Content: llm.SystemPromptChatTools}, {Role: "user", Content: user}}
	sources := facts + "\n" + q // 질문의 기준값(예: 80% 넘는)을 되풀이하는 것은 지어낸 숫자가 아니다
	for {
		tools := chatTools
		if len(calls) >= chatToolLimit {
			tools = nil // 한도를 다 쓰면 도구 없이 답만 받는다
		}
		m, err := tc.ChatTools(ctx, msgs, tools)
		if err != nil {
			return "", calls, err
		}
		if len(m.ToolCalls) == 0 {
			if len(calls) == 0 {
				return facts, calls, nil // 새로 확인한 게 없으면 표 답을 고쳐 쓰지 않는다
			}
			text := chatCleanModelText(m.Content)
			if text == "" || text == "없음" {
				return facts, calls, nil
			}
			if bad, ok := chatNumbersOK(text, sources); !ok {
				return "", calls, fmt.Errorf("수치 검사 탈락: %s", bad)
			}
			// 숫자가 모두 표 답에 이미 있으면 새로 알아낸 게 없는 되풀이로 본다
			if _, same := chatNumbersOK(text, facts); same && reChatNumber.MatchString(reChatListNo.ReplaceAllString(text, "")) {
				return facts, calls, nil
			}
			return facts + "\n\n**OWL AI 추가 확인**\n" + text, calls, nil
		}
		if tools == nil {
			return "", calls, fmt.Errorf("도구 한도(%d회)를 넘겨 부름", chatToolLimit)
		}
		msgs = append(msgs, llm.ChatMsg{Role: "assistant", Content: m.Content, ToolCalls: m.ToolCalls})
		for _, c := range m.ToolCalls {
			name := c.Function.Name
			result := "거부: 도구 호출 한도(" + strconv.Itoa(chatToolLimit) + "회)를 넘었습니다. 지금까지의 결과로 답하세요."
			if len(calls) < chatToolLimit {
				var label string
				label, result = d.runTool(ctx, name, c.Function.Arguments, now)
				calls = append(calls, name+"("+chatCut(toolArg(c.Function.Arguments, "host"), 64)+")")
				if progress != nil {
					progress(label)
				}
				sources += "\n" + result
			}
			msgs = append(msgs, llm.ChatMsg{Role: "tool", ToolName: name, Content: result})
		}
	}
}
