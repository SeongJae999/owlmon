package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"strings"
	"time"
)

// 웹사이트·SSL 화면 — 서버가 직접 HTTP 요청·TLS 접속으로 점검하고 결과를 메모리에만 둔다.
// 그래서 DB에 결과를 넣는 대신 이 도구가 가짜 사이트를 띄우고, 서버가 실제로 여기를 점검하게 한다.
//
// 도메인은 <이름>.localhost (RFC 6761 — 외부 DNS에 묻지 않고 루프백으로 풀리는 이름).
//   - 개발 맥(네이티브 서버): macOS 리졸버가 127.0.0.1·::1 로 풀어 줌 → 도구 컨테이너가 같은 포트를 127.0.0.1에 연다
//   - compose(oserver): 순수 Go 리졸버는 .localhost 를 DNS에 묻으므로 owlmon-demo 서비스의 네트워크 별칭으로
//     Docker 내부 DNS가 이 컨테이너 IP를 돌려주게 함 (docker-compose.demo.yml)

type siteKind string

const (
	siteOK   siteKind = "ok"
	siteSlow siteKind = "slow" // 3초 넘게 — 상황판 '느림'(3000ms 초과)
	siteDown siteKind = "down" // 503 — '응답 없음', 3회 연속 실패로 위험 알림
	siteMid  siteKind = "mid"  // 늘 2.5초 — 기준 3000ms 에선 정상, 사이트별 기준을 2000ms 로 낮추면 느림
)

// 기준을 따로 안 정한 사이트의 '느림' 기준 (서버 synthetic.DefaultSlowMs 와 같음)
const defaultSlowMs = 3000

type site struct {
	monitor  string   // 웹사이트 감시 이름 (빈 값이면 SSL 인증서만)
	sub      string   // 도메인 앞부분 — demoPrefix 로 시작
	kind     siteKind //
	certDays int      // 인증서 남은 날 (음수 = 만료)
	memo     string
	slowMs   int // 이 사이트의 '느림' 기준(ms). 0이면 3000
}

func (s site) slowThreshold() int {
	if s.slowMs > 0 {
		return s.slowMs
	}
	return defaultSlowMs
}

func demoSites() []site {
	return []site{
		{"demo-홈페이지", "demo-www", siteOK, 182, "회사 홈페이지", 0},
		{"demo-사내포털", "demo-portal", siteOK, 96, "사내 포털", 0},
		{"demo-쇼핑몰", "demo-shop", siteSlow, 24, "쇼핑몰 (30일 안에 갱신)", 0},
		{"demo-고객센터", "demo-support", siteDown, 140, "고객센터", 0},
		{"demo-웹메일", "demo-mail", siteOK, 5, "웹메일 (7일 안에 만료)", 0},
		{"demo-회의실예약", "demo-booking", siteOK, 61, "회의실 예약", 0},
		{"", "demo-vpn", siteOK, -3, "SSL VPN (만료됨)", 0},
		{"", "demo-api", siteOK, 47, "공개 API", 0},
		// 같은 2.5초 응답 — 사이트별 느림 기준에 따라 한 곳은 느림, 한 곳은 정상
		{"demo-깐깐한사이트", "demo-strict", siteMid, 150, "응답 2.5초 · 느림 기준 2000ms → 느림", 2000},
		{"demo-느긋한사이트", "demo-lenient", siteMid, 150, "응답 2.5초 · 느림 기준 5000ms → 정상", 5000},
	}
}

func (s site) domain() string { return s.sub + ".localhost" }

// 사이트가 다운된 지 이만큼 — 과거 점검 기록도 이때부터 실패
const siteDownFor = 45 * time.Minute

// certNotAfter — 그날 23:59 (KST) 기준 certDays 일 뒤. 같은 날 다시 켜도 같은 값
func (s site) certNotAfter(now time.Time) time.Time {
	d := now.In(kst)
	return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 0, 0, kst).AddDate(0, 0, s.certDays)
}

// siteLatency — 정상 사이트 응답 시간 (80~250ms), 느린 사이트는 3.4~3.9초
func (s site) latency(t time.Time) time.Duration {
	n := (noise(s.sub, "latency", t) + 1) / 2 // 0~1
	if s.kind == siteMid {
		return 2500 * time.Millisecond
	}
	if s.kind == siteSlow {
		return time.Duration(3400+500*n) * time.Millisecond
	}
	return time.Duration(80+170*n) * time.Millisecond
}

// siteCerts — 도메인마다 인증서 하나 (시연용 CA가 서명). 서버 SSL 점검은 체인을 검증하지 않고 만료일만 본다
func siteCerts(sites []site, now time.Time) (map[string]*tls.Certificate, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "OWLmon Demo CA", Organization: []string{"OWLmon 시연용"}},
		NotBefore:             now.AddDate(-2, 0, 0),
		NotAfter:              now.AddDate(5, 0, 0),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ca, _ := x509.ParseCertificate(caDER)
	out := map[string]*tls.Certificate{}
	for i, s := range sites {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		na := s.certNotAfter(now)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(int64(100 + i)),
			Subject:      pkix.Name{CommonName: s.domain()},
			DNSNames:     []string{s.domain()},
			NotBefore:    na.AddDate(-1, 0, 0),
			NotAfter:     na,
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
		if err != nil {
			return nil, err
		}
		out[s.domain()] = &tls.Certificate{Certificate: [][]byte{der, caDER}, PrivateKey: key}
	}
	return out, nil
}

// siteHandler — Host 로 사이트를 골라 정상(200)·느림(200, 3초+)·다운(503)
func siteHandler(sites []site) http.Handler {
	by := map[string]site{}
	for _, s := range sites {
		by[s.domain()] = s
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		s, ok := by[strings.ToLower(host)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		select {
		case <-time.After(s.latency(time.Now())):
		case <-r.Context().Done():
			return
		}
		if s.kind == siteDown {
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<!doctype html><title>%s</title><h1>%s</h1><p>OWLmon 시연용 가짜 사이트</p>\n", s.memo, s.memo)
	})
}

// serveSites — HTTP(웹사이트 감시)·HTTPS(SSL 점검) 둘 다. ctx 가 끝나면 닫힘
func serveSites(ctx context.Context, httpAddr, tlsAddr string, sites []site) error {
	certs, err := siteCerts(sites, time.Now())
	if err != nil {
		return fmt.Errorf("인증서 만들기: %w", err)
	}
	h := siteHandler(sites)
	servers := []*http.Server{
		{Addr: httpAddr, Handler: h, ReadHeaderTimeout: 5 * time.Second},
		{Addr: tlsAddr, Handler: h, ReadHeaderTimeout: 5 * time.Second, TLSConfig: &tls.Config{
			GetCertificate: func(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
				if c := certs[strings.ToLower(hi.ServerName)]; c != nil {
					return c, nil
				}
				return nil, fmt.Errorf("모르는 도메인: %q", hi.ServerName)
			},
		}},
	}
	errc := make(chan error, len(servers))
	for _, s := range servers {
		ln, err := net.Listen("tcp", s.Addr)
		if err != nil {
			return fmt.Errorf("가짜 사이트 %s: %w", s.Addr, err)
		}
		go func(s *http.Server, ln net.Listener) {
			if s.TLSConfig != nil {
				ln = tls.NewListener(ln, s.TLSConfig)
			}
			if err := s.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(s, ln)
	}
	log.Printf("가짜 사이트 %d개 — http %s, https %s (*.localhost)", len(sites), httpAddr, tlsAddr)
	select {
	case <-ctx.Done():
	case err := <-errc:
		log.Printf("가짜 사이트 서버 멈춤: %v", err)
	}
	for _, s := range servers {
		_ = s.Close()
	}
	return nil
}
