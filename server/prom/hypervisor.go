package prom

import (
	"fmt"
	"log"
)

// HVVMStats는 VM 하나의 최신 사용량 (호스트 관점). 정지 VM은 MemMax만 있음
type HVVMStats struct {
	Running      bool    `json:"running"`
	CPU          float64 `json:"cpu"` // 0~1
	MemUsed      float64 `json:"mem_used"`
	MemMax       float64 `json:"mem_max"`
	DiskUsed     float64 `json:"disk_used,omitempty"` // 컨테이너만
	DiskMax      float64 `json:"disk_max,omitempty"`
	UptimeSec    float64 `json:"uptime_sec"`
	DiskReadBps  float64 `json:"disk_read_bps"`
	DiskWriteBps float64 `json:"disk_write_bps"`
	NetRxBps     float64 `json:"net_rx_bps"`
	NetTxBps     float64 `json:"net_tx_bps"`
}

type HVStorage struct {
	Source  string  `json:"source"`
	Node    string  `json:"node"`
	Storage string  `json:"storage"`
	Used    float64 `json:"used"`
	Total   float64 `json:"total"`
}

// HVStatus는 가상화 화면 한 번에 필요한 시계열 값
type HVStatus struct {
	SourceUp map[string]bool       // 원본(클러스터) → 마지막 수집 성공
	VMs      map[string]*HVVMStats // "원본/vmid" →
	Storages []HVStorage
}

// HVKey는 VM 키 — vmid는 원본 안에서만 고유
func HVKey(source, vmid string) string { return source + "/" + vmid }

// 에이전트 hypervisor 패키지의 OTLP 이름이 Collector에서 바뀐 이름 (By → _bytes, s → _seconds, 누적 → _total)
const hvGauges = `{__name__=~"hv_source_up|hv_vm_running|hv_vm_cpu|hv_vm_memory_used_bytes|hv_vm_memory_max_bytes|hv_vm_disk_used_bytes|hv_vm_disk_max_bytes|hv_vm_uptime_seconds|hv_storage_used_bytes|hv_storage_total_bytes"}`

var hvRates = []struct {
	metric string
	set    func(*HVVMStats, float64)
}{
	{"hv_vm_disk_read_bytes_total", func(s *HVVMStats, v float64) { s.DiskReadBps = v }},
	{"hv_vm_disk_write_bytes_total", func(s *HVVMStats, v float64) { s.DiskWriteBps = v }},
	{"hv_vm_net_rx_bytes_total", func(s *HVVMStats, v float64) { s.NetRxBps = v }},
	{"hv_vm_net_tx_bytes_total", func(s *HVVMStats, v float64) { s.NetTxBps = v }},
}

// HVStatusAll — 상태·사용량 1번 + 초당 IO 4번 조회 (VM 수와 상관없이 고정)
func HVStatusAll(prometheusURL string) (*HVStatus, error) {
	r, err := query(prometheusURL, hvGauges)
	if err == nil && r.Status != "success" {
		err = fmt.Errorf("prometheus 응답 상태: %s", r.Status)
	}
	if err != nil {
		return nil, err
	}
	st := &HVStatus{SourceUp: map[string]bool{}, VMs: map[string]*HVVMStats{}}
	vm := func(m map[string]string) *HVVMStats {
		k := HVKey(m["source"], m["vmid"])
		if st.VMs[k] == nil {
			st.VMs[k] = &HVVMStats{}
		}
		return st.VMs[k]
	}
	storages := map[string]*HVStorage{}
	for _, x := range r.Data.Result {
		m, v := x.Metric, valFloat(x.Value[1])
		switch m["__name__"] {
		case "hv_source_up":
			st.SourceUp[m["source"]] = v > 0
		case "hv_vm_running":
			vm(m).Running = v > 0
		case "hv_vm_cpu":
			vm(m).CPU = v
		case "hv_vm_memory_used_bytes":
			vm(m).MemUsed = v
		case "hv_vm_memory_max_bytes":
			vm(m).MemMax = v
		case "hv_vm_disk_used_bytes":
			vm(m).DiskUsed = v
		case "hv_vm_disk_max_bytes":
			vm(m).DiskMax = v
		case "hv_vm_uptime_seconds":
			vm(m).UptimeSec = v
		case "hv_storage_used_bytes", "hv_storage_total_bytes":
			k := m["source"] + "/" + m["node"] + "/" + m["storage"]
			s := storages[k]
			if s == nil {
				s = &HVStorage{Source: m["source"], Node: m["node"], Storage: m["storage"]}
				storages[k] = s
			}
			if m["__name__"] == "hv_storage_used_bytes" {
				s.Used = v
			} else {
				s.Total = v
			}
		}
	}
	for _, s := range storages {
		st.Storages = append(st.Storages, *s)
	}
	for _, rq := range hvRates {
		r, err := query(prometheusURL, `max by (source, vmid) (rate(`+rq.metric+`[4m]))`)
		if err != nil || r.Status != "success" {
			log.Printf("[가상화] %s 조회 실패: %v", rq.metric, err) // IO만 비우고 상태·사용량은 살림
			continue
		}
		for _, x := range r.Data.Result {
			if s := st.VMs[HVKey(x.Metric["source"], x.Metric["vmid"])]; s != nil {
				rq.set(s, valFloat(x.Value[1]))
			}
		}
	}
	return st, nil
}
