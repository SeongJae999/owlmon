package hypervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/seongJae/owlmon/agent/config"
)

// Inventory는 서버에 보내는 VM 목록 (시계열이 아닌 구성 정보 — 사용량은 메트릭으로 감)
type Inventory struct {
	Host      string    `json:"host"` // 보낸 에이전트 (키에 묶인 이름이 있으면 서버가 그걸 씀)
	Type      string    `json:"type"`
	Source    string    `json:"source"`
	LocalNode string    `json:"local_node"`
	Nodes     []InvNode `json:"nodes"`
	VMs       []InvVM   `json:"vms"`
}

type InvNode struct {
	Name   string `json:"name"`
	Online bool   `json:"online"`
}

type InvVM struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Kind   string   `json:"kind"`
	Node   string   `json:"node"`
	Status string   `json:"status"`
	OnBoot bool     `json:"onboot"`
	MACs   []string `json:"macs"`
}

func inventoryOf(s Snapshot, host string) Inventory {
	inv := Inventory{Host: host, Type: "proxmox", Source: s.Source, LocalNode: s.LocalNode, Nodes: []InvNode{}, VMs: []InvVM{}}
	for _, n := range s.Nodes {
		inv.Nodes = append(inv.Nodes, InvNode(n))
	}
	for _, v := range s.VMs {
		macs := v.MACs
		if macs == nil {
			macs = []string{}
		}
		inv.VMs = append(inv.VMs, InvVM{ID: v.ID, Name: v.Name, Kind: v.Kind, Node: v.Node, Status: v.Status, OnBoot: v.OnBoot, MACs: macs})
	}
	return inv
}

// StartInventory는 목록이 바뀌었을 때(상태 포함)와 5분마다 서버로 보낸다. 수집 실패 중엔 보내지 않음 — 끊김은 hv.source.up으로 알림
func StartInventory(ctx context.Context, p *Proxmox, serverURL, agentKey, host string) {
	url := strings.TrimRight(serverURL, "/") + "/api/agent/hypervisor"
	go func() {
		var last []byte
		var sentAt time.Time
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s := p.Snapshot()
			if !s.OK {
				continue
			}
			body, err := json.Marshal(inventoryOf(s, host))
			if err != nil {
				continue
			}
			if bytes.Equal(body, last) && time.Since(sentAt) < 5*time.Minute {
				continue
			}
			if err := send(ctx, url, agentKey, body); err != nil {
				if last != nil || sentAt.IsZero() { // 같은 실패를 15초마다 찍지 않음
					log.Printf("[가상화] VM 목록 전송 실패 (메트릭엔 영향 없음): %v", err)
				}
				last, sentAt = nil, time.Now()
				continue
			}
			last, sentAt = body, time.Now()
		}
	}()
}

func send(ctx context.Context, url, agentKey string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if agentKey != "" {
		req.Header.Set("X-Agent-Key", agentKey)
	}
	resp, err := config.ServerClient(10 * time.Second).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("응답 %d", resp.StatusCode)
	}
	return nil
}
