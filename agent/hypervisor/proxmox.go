// Package hypervisor는 하이퍼바이저 호스트에 깐 에이전트가 자기 노드의 VM을 읽는다.
// 관리 API를 로컬(127.0.0.1)로 읽기 전용 토큰만 써서 부른다 — 에이전트는 비root 그대로.
package hypervisor

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Node는 클러스터 노드 하나. 죽은 노드의 에이전트는 말을 못 하니 다른 노드가 대신 알린다
type Node struct {
	Name   string
	Online bool
}

// VM은 자기 노드에서 도는 VM·컨테이너 하나 (하이퍼바이저 공통 형식)
type VM struct {
	ID      string // 하이퍼바이저 안 고유 번호 (Proxmox vmid)
	Name    string
	Kind    string // qemu | lxc
	Node    string
	Status  string // running | stopped | paused …
	OnBoot  bool
	MACs    []string // 소문자 aa:bb:… — 에이전트 깔린 서버와 묶는 근거
	CPU     float64  // 0~1, 호스트 관점
	MemUsed float64
	MemMax  float64
	// 디스크 사용량은 LXC만 의미 있음 (qemu는 게스트 에이전트 없이 항상 0이라 HasDisk=false)
	HasDisk                            bool
	DiskUsed, DiskMax                  float64
	DiskRead, DiskWrite, NetIn, NetOut float64 // 누적 바이트
	Uptime                             float64
}

// Storage는 자기 노드의 저장소 하나
type Storage struct {
	Node, Name  string
	Active      bool
	Used, Total float64
}

// Snapshot은 마지막 수집 결과
type Snapshot struct {
	Source    string // 클러스터 이름, 단독 노드면 노드 이름
	LocalNode string
	OK        bool
	Err       string
	At        time.Time
	Nodes     []Node
	VMs       []VM
	Storages  []Storage
}

// Proxmox는 Proxmox VE API 수집기
type Proxmox struct {
	base     string
	auth     string
	client   *http.Client
	fallback string // 클러스터 정보를 못 받았을 때 원본 이름 (호스트명)

	// 클러스터 이름·자기 노드는 거의 안 바뀜 — 시작 때·1시간마다·실패 뒤에만 다시 읽음
	source, local string
	statusAt      time.Time
	// VM 구성(MAC·자동 시작)은 새 VM이 보일 때와 10분마다만 읽음
	conf   map[string]vmConf
	confAt time.Time

	mu   sync.RWMutex
	snap Snapshot
}

type vmConf struct {
	onBoot bool
	macs   []string
}

const (
	statusTTL = time.Hour
	confTTL   = 10 * time.Minute
)

// NewProxmox — token은 "user@realm!id=secret", tlsConf가 nil이면 시스템 CA로 검증
func NewProxmox(url, token string, tlsConf *tls.Config, fallback string) (*Proxmox, error) {
	if i := strings.Index(token, "!"); i <= 0 || !strings.Contains(token[i:], "=") {
		return nil, fmt.Errorf("hypervisor.token 형식 오류 — \"user@realm!tokenid=secret\"")
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	if tlsConf != nil {
		t.TLSClientConfig = tlsConf
	}
	return &Proxmox{
		base:     strings.TrimRight(url, "/") + "/api2/json",
		auth:     "PVEAPIToken=" + token,
		client:   &http.Client{Timeout: 10 * time.Second, Transport: t},
		fallback: fallback,
		conf:     map[string]vmConf{},
	}, nil
}

// Snapshot은 마지막 수집 결과 복사본
func (p *Proxmox) Snapshot() Snapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.snap
}

// Start는 별도 고루틴에서 주기 수집 — 느리거나 실패해도 기존 메트릭 수집에 영향 없음
func (p *Proxmox) Start(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			p.Poll(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	log.Printf("[가상화] Proxmox 수집 시작: %s, 주기 %s", strings.TrimSuffix(p.base, "/api2/json"), interval)
}

// Poll은 한 번 수집해 Snapshot을 바꾼다
func (p *Proxmox) Poll(ctx context.Context) {
	now := time.Now()
	s, err := p.poll(ctx, now)
	if err != nil {
		p.statusAt = time.Time{} // 다음엔 클러스터 정보부터 다시
		s = Snapshot{Source: p.sourceName(), LocalNode: p.local, Err: err.Error(), At: now}
		p.mu.RLock()
		failed := !p.snap.OK && p.snap.Err == s.Err
		p.mu.RUnlock()
		if !failed { // 같은 실패를 주기마다 찍지 않음
			log.Printf("[가상화] 수집 실패: %v", err)
		}
	}
	p.mu.Lock()
	p.snap = s
	p.mu.Unlock()
}

func (p *Proxmox) sourceName() string {
	if p.source != "" {
		return p.source
	}
	return p.fallback
}

func (p *Proxmox) poll(ctx context.Context, now time.Time) (Snapshot, error) {
	if p.local == "" || now.Sub(p.statusAt) > statusTTL {
		if err := p.loadStatus(ctx); err != nil {
			return Snapshot{}, err
		}
		p.statusAt = now
	}
	var res []resource
	if err := p.get(ctx, "/cluster/resources", &res); err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{Source: p.sourceName(), LocalNode: p.local, OK: true, At: now}
	fresh := now.Sub(p.confAt) > confTTL
	for _, r := range res {
		switch r.Type {
		case "node":
			s.Nodes = append(s.Nodes, Node{Name: r.Node, Online: r.Status == "online"})
		case "storage":
			if r.Node == p.local {
				s.Storages = append(s.Storages, Storage{Node: r.Node, Name: r.Storage, Active: r.Status == "available", Used: r.Disk, Total: r.MaxDisk})
			}
		case "qemu", "lxc":
			// 다른 노드의 VM은 그 노드 에이전트가 보고 — 클러스터에서 중복 없이, 옮겨 가면 새 노드가 이어 받음
			if r.Node != p.local || r.Template == 1 {
				continue
			}
			id := strconv.Itoa(r.VMID)
			if _, ok := p.conf[id]; !ok {
				fresh = true
			}
			s.VMs = append(s.VMs, VM{
				ID: id, Name: r.Name, Kind: r.Type, Node: r.Node, Status: r.Status,
				CPU: r.CPU, MemUsed: r.Mem, MemMax: r.MaxMem,
				HasDisk: r.Type == "lxc", DiskUsed: r.Disk, DiskMax: r.MaxDisk,
				DiskRead: r.DiskRead, DiskWrite: r.DiskWrite, NetIn: r.NetIn, NetOut: r.NetOut,
				Uptime: r.Uptime,
			})
		}
	}
	if fresh {
		p.loadConf(ctx, s.VMs)
		p.confAt = now
	}
	for i := range s.VMs {
		c := p.conf[s.VMs[i].ID]
		s.VMs[i].OnBoot, s.VMs[i].MACs = c.onBoot, c.macs
	}
	return s, nil
}

func (p *Proxmox) loadStatus(ctx context.Context) error {
	var st []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Local int    `json:"local"`
	}
	if err := p.get(ctx, "/cluster/status", &st); err != nil {
		return err
	}
	p.source, p.local = "", ""
	for _, x := range st {
		switch {
		case x.Type == "cluster":
			p.source = x.Name
		case x.Type == "node" && x.Local == 1:
			p.local = x.Name
		}
	}
	if p.local == "" {
		return fmt.Errorf("자기 노드를 찾지 못함 (/cluster/status에 local 노드 없음)")
	}
	if p.source == "" { // 클러스터가 아닌 단독 노드
		p.source = p.local
	}
	return nil
}

// loadConf는 VM 구성에서 MAC·자동 시작만 읽는다 (나머지 값은 버림). 실패한 VM은 지난 값을 둠
func (p *Proxmox) loadConf(ctx context.Context, vms []VM) {
	next := make(map[string]vmConf, len(vms))
	for _, v := range vms {
		var c map[string]any
		if err := p.get(ctx, fmt.Sprintf("/nodes/%s/%s/%s/config", p.local, v.Kind, v.ID), &c); err != nil {
			next[v.ID] = p.conf[v.ID]
			continue
		}
		next[v.ID] = parseConf(c)
	}
	p.conf = next
}

func parseConf(c map[string]any) vmConf {
	var out vmConf
	if n, ok := c["onboot"].(float64); ok && n == 1 {
		out.onBoot = true
	}
	for k, v := range c {
		s, ok := v.(string)
		if !ok || !strings.HasPrefix(k, "net") {
			continue
		}
		if _, err := strconv.Atoi(k[3:]); err != nil {
			continue
		}
		if mac := macOf(s); mac != "" {
			out.macs = append(out.macs, mac)
		}
	}
	return out
}

// macOf — qemu "virtio=BC:24:11:02:C6:F4,bridge=vmbr0", lxc "name=eth0,hwaddr=BC:…,bridge=vmbr0"
func macOf(net string) string {
	for _, part := range strings.Split(net, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if k == "hwaddr" || (len(v) == 17 && strings.Count(v, ":") == 5) {
			return strings.ToLower(v)
		}
	}
	return ""
}

// resource는 /cluster/resources 항목 — 숫자는 정수·실수가 섞여 와서 float64로 받음
type resource struct {
	Type      string  `json:"type"`
	Node      string  `json:"node"`
	Status    string  `json:"status"`
	VMID      int     `json:"vmid"`
	Name      string  `json:"name"`
	Template  int     `json:"template"`
	Storage   string  `json:"storage"`
	CPU       float64 `json:"cpu"`
	Mem       float64 `json:"mem"`
	MaxMem    float64 `json:"maxmem"`
	Disk      float64 `json:"disk"`
	MaxDisk   float64 `json:"maxdisk"`
	DiskRead  float64 `json:"diskread"`
	DiskWrite float64 `json:"diskwrite"`
	NetIn     float64 `json:"netin"`
	NetOut    float64 `json:"netout"`
	Uptime    float64 `json:"uptime"`
}

func (p *Proxmox) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", p.auth)
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("Proxmox API 연결 실패: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return fmt.Errorf("Proxmox 토큰 거부 (401) — hypervisor.token 확인")
	case http.StatusForbidden:
		return fmt.Errorf("Proxmox 권한 부족 (403 %s) — 토큰 사용자에 / 경로 PVEAuditor 필요 (privsep 토큰이면 토큰에도)", path)
	default:
		return fmt.Errorf("Proxmox API %s 응답 %d", path, resp.StatusCode)
	}
	var body struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&body); err != nil {
		return fmt.Errorf("Proxmox API %s 응답 해석 실패: %w", path, err)
	}
	return json.Unmarshal(body.Data, out)
}
