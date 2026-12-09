package main

import (
	"fmt"
	"hash/fnv"
	"time"
)

// incident — 지난 며칠 사이 잠깐 기준을 넘었다가 돌아온 일. 그래프와 알림 기록이 서로 맞게
// 같은 정의에서 둘 다 만든다. 날짜(KST)와 서버 이름만으로 정해지므로 언제 다시 넣어도 같은 시각·같은 값이다.
type incident struct {
	host     string
	category string // cpu | memory (서버 알림 checker와 같은 키)
	start    time.Time
	dur      time.Duration
	peak     float64
}

func (i incident) end() time.Time { return i.start.Add(i.dur) }

func (i incident) covers(t time.Time) bool { return !t.Before(i.start) && t.Before(i.end()) }

func dayHash(host string, day time.Time, salt string) uint64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s|%s|%s", host, day.Format("2006-01-02"), salt)
	return h.Sum64()
}

// incidentOn — 그 날짜(KST 0시)에 그 서버에 일이 있었으면 돌려준다. 하루 약 15% 확률, 업무시간 중 시작.
func (h host) incidentOn(day time.Time) (incident, bool) {
	switch h.role {
	case roleWeb, roleWAS, roleDB:
	default:
		return incident{}, false
	}
	x := dayHash(h.name, day, "incident")
	if x%100 >= 15 {
		return incident{}, false
	}
	cat, peak := "cpu", 92+float64(x/100%50)/10 // 92.0~96.9
	if h.role == roleWAS && (x/7)%2 == 0 {
		cat, peak = "memory", 95.5+float64(x/100%30)/10 // 95.5~98.4
	}
	minute := 9*60 + int(x/1000%(8*60)) // 09:00~16:59
	return incident{
		host:     h.name,
		category: cat,
		start:    day.Add(time.Duration(minute) * time.Minute),
		dur:      time.Duration(10+x/10000%16) * time.Minute, // 10~25분
		peak:     peak,
	}, true
}

func kstDay(t time.Time) time.Time {
	k := t.In(kst)
	return time.Date(k.Year(), k.Month(), k.Day(), 0, 0, 0, 0, kst)
}

// incidentAt — t 시각에 걸쳐 있는 일 (장애 연출 서버는 지금 장애와 겹치지 않게 빼 둠)
func (h host) incidentAt(t time.Time, category string) (incident, bool) {
	if h.trouble != troubleNone {
		return incident{}, false
	}
	if i, ok := h.incidentOn(kstDay(t)); ok && i.category == category && i.covers(t) {
		return i, true
	}
	return incident{}, false
}

// incidentsBetween — [from, to) 안에서 끝난 일 (알림 기록 채우기용 — 지금 진행 중인 일은 서버 checker가 직접 알림을 남김)
func incidentsBetween(fleet []host, from, to time.Time) []incident {
	var out []incident
	for d := kstDay(from); d.Before(to); d = d.AddDate(0, 0, 1) {
		for _, h := range fleet {
			if h.trouble != troubleNone {
				continue
			}
			if i, ok := h.incidentOn(d); ok && !i.start.Before(from) && i.end().Before(to) {
				out = append(out, i)
			}
		}
	}
	return out
}
