package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/prom"
)

// HypervisorHandler — 하이퍼바이저 연동 (쓰는 곳만 켜는 선택 기능)
type HypervisorHandler struct {
	store         *db.HypervisorStore
	prometheusURL string
}

func NewHypervisorHandler(store *db.HypervisorStore, prometheusURL string) *HypervisorHandler {
	return &HypervisorHandler{store: store, prometheusURL: prometheusURL}
}

// agent/hypervisor/inventory.go의 Inventory와 같은 모양
type hvPayload struct {
	Host      string `json:"host"`
	Type      string `json:"type"`
	Source    string `json:"source"`
	LocalNode string `json:"local_node"`
	Nodes     []struct {
		Name   string `json:"name"`
		Online bool   `json:"online"`
	} `json:"nodes"`
	VMs []struct {
		ID     string   `json:"id"`
		Name   string   `json:"name"`
		Kind   string   `json:"kind"`
		Node   string   `json:"node"`
		Status string   `json:"status"`
		OnBoot bool     `json:"onboot"`
		MACs   []string `json:"macs"`
	} `json:"vms"`
}

const (
	hvMaxBody  = 8 << 20
	hvMaxItems = 10000
	hvMaxText  = 256
)

// toReport는 에이전트 입력을 검사한다 — 키만 있으면 아무 내용이나 넣을 수 있는 입구라 크기·값을 제한
func (p hvPayload) toReport(reporter string) (db.HVReport, error) {
	if p.Type != "proxmox" {
		return db.HVReport{}, errors.New("type은 proxmox만")
	}
	if !hvText(p.Source) || !hvText(p.LocalNode) {
		return db.HVReport{}, errors.New("source·local_node 누락 또는 너무 김")
	}
	if len(p.Nodes) > hvMaxItems || len(p.VMs) > hvMaxItems {
		return db.HVReport{}, errors.New("항목이 너무 많음")
	}
	r := db.HVReport{Reporter: reporter, Type: p.Type, Source: p.Source, LocalNode: p.LocalNode}
	for _, n := range p.Nodes {
		if !hvText(n.Name) {
			return db.HVReport{}, errors.New("노드 이름 누락 또는 너무 김")
		}
		r.Nodes = append(r.Nodes, db.HVNode{Node: n.Name, Online: n.Online})
	}
	for _, v := range p.VMs {
		if !hvText(v.ID) || len(v.Name) > hvMaxText || !hvText(v.Status) || len(v.MACs) > 32 {
			return db.HVReport{}, errors.New("VM 항목 형식 오류")
		}
		if v.Kind != "qemu" && v.Kind != "lxc" {
			return db.HVReport{}, errors.New("VM 종류는 qemu·lxc만")
		}
		// 다른 노드의 VM을 대신 적어 덮어쓰지 못하게 — VM은 보낸 에이전트 자기 노드 것만 받음
		if v.Node != p.LocalNode {
			return db.HVReport{}, errors.New("VM은 local_node 것만 보낼 수 있음")
		}
		macs := []string{}
		for _, m := range v.MACs {
			if m = db.NormMAC(m); len(m) == 17 {
				macs = append(macs, m)
			}
		}
		r.VMs = append(r.VMs, db.HVVM{VMID: v.ID, Name: v.Name, Kind: v.Kind, Status: v.Status, OnBoot: v.OnBoot, MACs: macs})
	}
	return r, nil
}

func hvText(s string) bool { return s != "" && len(s) <= hvMaxText }

// Ingest POST /api/agent/hypervisor — 하이퍼바이저 호스트 에이전트가 목록이 바뀔 때·5분마다 보냄
func (h *HypervisorHandler) Ingest(w http.ResponseWriter, r *http.Request) {
	var p hvPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, hvMaxBody)).Decode(&p); err != nil {
		http.Error(w, "잘못된 요청 본문", http.StatusBadRequest)
		return
	}
	reporter := AgentName(r.Context()) // 키에 묶인 이름이 우선 — 다른 서버를 사칭 못 함
	if reporter == "" {
		reporter = p.Host
	}
	if !hvText(reporter) {
		http.Error(w, "host 누락", http.StatusBadRequest)
		return
	}
	rep, err := p.toReport(reporter)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.store.Save(r.Context(), rep); err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Summary GET /api/hypervisor/summary — 웹이 가상화 화면·링크를 그릴지 정함 (0이면 아무것도 안 그림)
func (h *HypervisorHandler) Summary(w http.ResponseWriter, r *http.Request) {
	n, err := h.store.SourceCount(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	writeHVJSON(w, map[string]int{"sources": n})
}

type hvVMOut struct {
	db.HVVM
	Stats *prom.HVVMStats `json:"stats,omitempty"`
}

// List GET /api/hypervisor — 노드·VM 목록 + 최신 사용량. Prometheus가 안 되면 목록만 (stats_error)
func (h *HypervisorHandler) List(w http.ResponseWriter, r *http.Request) {
	nodes, vms, err := h.store.List(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "서버 내부 오류", err)
		return
	}
	out := struct {
		Nodes      []db.HVNode      `json:"nodes"`
		VMs        []hvVMOut        `json:"vms"`
		Storages   []prom.HVStorage `json:"storages"`
		SourceUp   map[string]bool  `json:"source_up"`
		StatsError string           `json:"stats_error,omitempty"`
	}{Nodes: nodes, VMs: make([]hvVMOut, 0, len(vms)), Storages: []prom.HVStorage{}, SourceUp: map[string]bool{}}
	var st *prom.HVStatus
	if len(vms) > 0 || len(nodes) > 0 {
		if st, err = prom.HVStatusAll(h.prometheusURL); err != nil {
			out.StatsError = "사용량 조회 실패"
		} else {
			out.Storages, out.SourceUp = st.Storages, st.SourceUp
			if out.Storages == nil {
				out.Storages = []prom.HVStorage{}
			}
		}
	}
	for _, v := range vms {
		o := hvVMOut{HVVM: v}
		if st != nil {
			o.Stats = st.VMs[prom.HVKey(v.Source, v.VMID)]
		}
		out.VMs = append(out.VMs, o)
	}
	writeHVJSON(w, out)
}

func writeHVJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
