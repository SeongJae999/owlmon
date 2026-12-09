package logtail

import (
	"regexp"
	"sync"
	"time"
)

// 같은 IP에서 로그인 실패가 이어진 직후의 성공은 비밀번호를 맞힌 침입 신호인데, 성공 줄은 혼자 보면 정상이라 INFO로 빠졌다
const (
	bruteWindow = 10 * time.Minute
	bruteFails  = 5
	bruteMaxIPs = 4096 // 분산 공격으로 IP가 많아져도 메모리가 계속 늘지 않게
)

var (
	authFailRe = regexp.MustCompile(`(?:Failed \S+ for (?:invalid user )?\S+|Invalid user \S+) from (\S+)`)
	authOKRe   = regexp.MustCompile(`Accepted \S+ for \S+ from (\S+)`)
)

type authWatch struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

// 파일 tail과 journald가 같은 sshd 로그를 함께 보게 하나만 둔다
var bruteWatch = &authWatch{fails: map[string][]time.Time{}}

// level은 실패가 bruteFails번 넘게 쌓인 IP의 로그인 성공 줄만 WARN으로 올리고, 나머지는 그대로 돌려준다.
func (w *authWatch) level(line, level string, now time.Time) string {
	if m := authFailRe.FindStringSubmatch(line); m != nil {
		w.mu.Lock()
		if len(w.fails) >= bruteMaxIPs {
			for ip, ts := range w.fails {
				if now.Sub(ts[len(ts)-1]) > bruteWindow {
					delete(w.fails, ip)
				}
			}
		}
		if len(w.fails) < bruteMaxIPs || w.fails[m[1]] != nil {
			w.fails[m[1]] = append(recent(w.fails[m[1]], now), now)
		}
		w.mu.Unlock()
		return level
	}
	m := authOKRe.FindStringSubmatch(line)
	if m == nil {
		return level
	}
	w.mu.Lock()
	n := len(recent(w.fails[m[1]], now))
	delete(w.fails, m[1]) // 한 번 알리면 다시 세기 시작
	w.mu.Unlock()
	if n >= bruteFails && levelRank[level] < levelRank["WARN"] {
		return "WARN"
	}
	return level
}

func recent(ts []time.Time, now time.Time) []time.Time {
	for len(ts) > 0 && now.Sub(ts[0]) > bruteWindow {
		ts = ts[1:]
	}
	if len(ts) > bruteFails { // 판정엔 bruteFails개면 충분
		ts = ts[len(ts)-bruteFails:]
	}
	return ts
}
