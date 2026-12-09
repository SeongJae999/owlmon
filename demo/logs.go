package main

import (
	"fmt"
	"time"
)

type logEntry struct {
	Timestamp string `json:"timestamp"`
	Host      string `json:"host"`
	Source    string `json:"source"`
	FilePath  string `json:"file_path"`
	Line      string `json:"line"`
	Level     string `json:"level"`
}

type logTpl struct {
	level, source, path string
	weight              int                   // 같은 역할 안에서 나오는 비율
	line                func(r uint64) string // r은 시각·서버마다 정해진 수 — 숫자·IP를 바꿔 끼움
}

func ip4(r uint64) string { return fmt.Sprintf("10.20.%d.%d", r%8, 10+r/8%200) }

var roleLogs = map[role][]logTpl{
	roleWeb: {
		{"INFO", "nginx", "/var/log/nginx/access.log", 60, func(r uint64) string {
			paths := []string{"/", "/login", "/api/notice", "/board/list", "/static/app.js"}
			return fmt.Sprintf(`%s - - "GET %s HTTP/1.1" 200 %d "-" "Mozilla/5.0"`, ip4(r), paths[r%5], 512+r%40000)
		}},
		{"WARN", "nginx", "/var/log/nginx/error.log", 6, func(r uint64) string {
			return fmt.Sprintf(`upstream response time %d.%03ds exceeded threshold, upstream: "http://10.10.1.2%d:8080/api/board/list"`, 3+r%4, r%1000, 1+r%3)
		}},
		{"ERROR", "nginx", "/var/log/nginx/error.log", 3, func(r uint64) string {
			return fmt.Sprintf(`connect() failed (111: Connection refused) while connecting to upstream, client: %s, upstream: "http://10.10.1.2%d:8080/api/login"`, ip4(r), 1+r%3)
		}},
	},
	roleWAS: {
		{"INFO", "tomcat", "/opt/app/logs/app.log", 50, func(r uint64) string {
			return fmt.Sprintf("[http-nio-8080-exec-%d] INFO  c.d.board.BoardController - list page=%d size=20 took=%dms", 1+r%40, 1+r%30, 20+r%180)
		}},
		{"WARN", "tomcat", "/opt/app/logs/app.log", 6, func(r uint64) string {
			return fmt.Sprintf("[HikariPool-1 housekeeper] WARN  com.zaxxer.hikari.pool.HikariPool - HikariPool-1 - Connection is not available, request timed out after %dms (active=%d, idle=0, waiting=%d)", 30000+r%500, 20, 3+r%12)
		}},
		{"ERROR", "tomcat", "/opt/app/logs/app.log", 3, func(r uint64) string {
			return fmt.Sprintf("[http-nio-8080-exec-%d] ERROR o.a.c.c.C.[dispatcherServlet] - Servlet.service() threw exception: java.lang.OutOfMemoryError: Java heap space (heap used %d MB / 4096 MB)", 1+r%40, 4000+r%90)
		}},
		{"ERROR", "tomcat", "/opt/app/logs/app.log", 2, func(r uint64) string {
			return fmt.Sprintf("[scheduler-%d] ERROR c.d.mail.MailSender - SMTP 전송 실패: Connection timed out (connect to 10.10.4.11:25) after %dms", 1+r%4, 10000+r%300)
		}},
	},
	roleDB: {
		{"INFO", "postgresql", "/var/log/postgresql/postgresql-16-main.log", 40, func(r uint64) string {
			return fmt.Sprintf("LOG:  checkpoint complete: wrote %d buffers (%d.%d%%); 0 WAL file(s) added, %d removed", 1000+r%9000, r%9, r%10, r%4)
		}},
		{"WARN", "postgresql", "/var/log/postgresql/postgresql-16-main.log", 8, func(r uint64) string {
			return fmt.Sprintf("LOG:  duration: %d.%03d ms  statement: SELECT * FROM board_post WHERE title LIKE '%%공지%%' ORDER BY created_at DESC LIMIT 50", 2000+r%9000, r%1000)
		}},
		{"ERROR", "postgresql", "/var/log/postgresql/postgresql-16-main.log", 2, func(r uint64) string {
			return fmt.Sprintf("ERROR:  deadlock detected  DETAIL:  Process %d waits for ShareLock on transaction %d; blocked by process %d.", 20000+r%9000, 800000+r%99999, 20000+(r/7)%9000)
		}},
	},
	roleBatch: {
		{"INFO", "cron", "/var/log/batch/nightly.log", 30, func(r uint64) string {
			return fmt.Sprintf("INFO  job=daily-aggregate step=%d/5 rows=%d elapsed=%ds", 1+r%5, 10000+r%900000, 5+r%300)
		}},
		{"WARN", "cron", "/var/log/batch/nightly.log", 4, func(r uint64) string {
			return fmt.Sprintf("WARN  job=daily-aggregate retry %d/3: read timeout from 10.10.2.11:5432 after %ds", 1+r%3, 30+r%30)
		}},
		{"ERROR", "cron", "/var/log/batch/nightly.log", 2, func(r uint64) string {
			return fmt.Sprintf("ERROR job=export-report failed: pq: canceling statement due to statement timeout (elapsed %ds)", 600+r%120)
		}},
	},
	roleFile: {
		{"INFO", "smbd", "/var/log/samba/log.smbd", 30, func(r uint64) string {
			return fmt.Sprintf("smbd: connect to service share initially as user user%03d (uid=%d) from %s", r%300, 1000+r%300, ip4(r))
		}},
		{"WARN", "smbd", "/var/log/samba/log.smbd", 3, func(r uint64) string {
			return fmt.Sprintf("smbd: NT_STATUS_ACCESS_DENIED for user user%03d on share 'share' from %s", r%300, ip4(r))
		}},
	},
	roleMail: {
		{"INFO", "postfix", "/var/log/mail.log", 30, func(r uint64) string {
			return fmt.Sprintf("postfix/smtp[%d]: %X: to=<user%03d@example.com>, relay=mx.example.com[192.0.2.25]:25, delay=%d.%d, status=sent (250 2.0.0 OK)", 1000+r%30000, r%0xFFFFF, r%300, r%5, r%10)
		}},
		{"WARN", "postfix", "/var/log/mail.log", 4, func(r uint64) string {
			return fmt.Sprintf("postfix/smtp[%d]: %X: to=<user%03d@example.com>, status=deferred (connect to mx.example.com[192.0.2.25]:25: Connection timed out)", 1000+r%30000, r%0xFFFFF, r%300)
		}},
	},
	roleBackup: {
		{"INFO", "backup", "/var/log/backup/backup.log", 20, func(r uint64) string {
			return fmt.Sprintf("INFO  backup target=demo-db-0%d size=%d MB elapsed=%ds status=OK", 1+r%2, 20000+r%5000, 300+r%600)
		}},
		{"ERROR", "backup", "/var/log/backup/backup.log", 1, func(r uint64) string {
			return fmt.Sprintf("ERROR backup target=demo-file-01 rsync error: some files/attrs were not transferred (code 23) files=%d", 1+r%40)
		}},
	},
}

// 장애 연출 서버가 지금 쏟아내는 로그 — AI 로그 분석에 바로 잡히게 ERROR/WARN
var troubleLogs = map[trouble][]logTpl{
	troubleCPU: {
		{"ERROR", "postgresql", "/var/log/postgresql/postgresql-16-main.log", 3, func(r uint64) string {
			return fmt.Sprintf("FATAL:  sorry, too many clients already (max_connections=200) from %s", ip4(r))
		}},
		{"WARN", "postgresql", "/var/log/postgresql/postgresql-16-main.log", 4, func(r uint64) string {
			return fmt.Sprintf("LOG:  duration: %d.%03d ms  statement: SELECT o.*, c.* FROM orders o JOIN customer c ON c.id = o.customer_id WHERE o.ordered_at >= '2026-12-01'", 15000+r%40000, r%1000)
		}},
	},
	troubleDiskWarn: {
		{"WARN", "cron", "/var/log/batch/nightly.log", 2, func(r uint64) string {
			return fmt.Sprintf("WARN  /data usage %d%% — old export files not rotated (oldest %d days)", 86+r%3, 40+r%30)
		}},
	},
}

// pick — 가중치대로 하나 고름 (r로 정해짐)
func pick(tpls []logTpl, r uint64) logTpl {
	total := 0
	for _, t := range tpls {
		total += t.weight
	}
	n := int(r % uint64(total))
	for _, t := range tpls {
		if n < t.weight {
			return t
		}
		n -= t.weight
	}
	return tpls[len(tpls)-1]
}

func (h host) logLine(t time.Time, seq int, now time.Time) logEntry {
	r := dayHash(h.name, t, fmt.Sprintf("log|%d|%d", t.Unix(), seq))
	tpls := roleLogs[h.role]
	// 장애 서버는 장애가 시작된 뒤(지금 기준 90분 안)엔 절반쯤 장애 로그
	if extra, ok := troubleLogs[h.trouble]; ok && now.Sub(t) < 90*time.Minute && r%2 == 0 {
		tpls = extra
	}
	tp := pick(tpls, r>>8)
	return logEntry{
		Timestamp: t.UTC().Format(time.RFC3339),
		Host:      h.name,
		Source:    tp.source,
		FilePath:  tp.path,
		Line:      tp.line(r >> 16),
		Level:     tp.level,
	}
}

// logsBetween — [from, until) 사이 every마다 perSlot줄
func (h host) logsBetween(from, until time.Time, every time.Duration, perSlot int, now time.Time) []logEntry {
	var out []logEntry
	for t := from.Truncate(every); t.Before(until); t = t.Add(every) {
		if t.Before(from) {
			continue
		}
		for i := range perSlot {
			ts := t.Add(time.Duration(i) * every / time.Duration(perSlot))
			out = append(out, h.logLine(ts, i, now))
		}
	}
	return out
}

// recentLogs — 지난 span 안에 n줄을 고르게 (실시간용 — 미래 시각이 나오지 않게 now 직전까지)
func (h host) recentLogs(now time.Time, span time.Duration, n int) []logEntry {
	out := make([]logEntry, 0, n)
	for i := range n {
		ts := now.Add(-span + time.Duration(i+1)*span/time.Duration(n+1)).Truncate(time.Second)
		out = append(out, h.logLine(ts, i, now))
	}
	return out
}
