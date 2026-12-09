package db

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// HypervisorStore — 하이퍼바이저 호스트 에이전트가 보낸 노드·VM 목록 (구성 정보만, 사용량은 Prometheus)
type HypervisorStore struct{ pool *pgxpool.Pool }

func NewHypervisorStore(pool *pgxpool.Pool) *HypervisorStore { return &HypervisorStore{pool: pool} }

func (s *HypervisorStore) EnsureTables(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
CREATE TABLE IF NOT EXISTS hv_nodes (
    source    TEXT NOT NULL,
    node      TEXT NOT NULL,
    host_name TEXT NOT NULL DEFAULT '',   -- 이 노드에 깔린 OWLmon 에이전트 (자기 노드로 보고한 에이전트)
    online    BOOLEAN NOT NULL,
    last_seen TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (source, node)
);
CREATE TABLE IF NOT EXISTS hv_vms (
    source       TEXT NOT NULL,
    vmid         TEXT NOT NULL,
    type         TEXT NOT NULL,           -- proxmox
    name         TEXT NOT NULL DEFAULT '',
    kind         TEXT NOT NULL,           -- qemu | lxc
    node         TEXT NOT NULL,
    status       TEXT NOT NULL,
    onboot       BOOLEAN NOT NULL DEFAULT false,
    macs         TEXT[] NOT NULL DEFAULT '{}',
    matched_host TEXT,                    -- MAC이 같은 OWLmon 서버 (없거나 둘 이상이면 NULL)
    reporter     TEXT NOT NULL,
    last_seen    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (source, vmid)
);
CREATE INDEX IF NOT EXISTS hv_vms_matched ON hv_vms (matched_host) WHERE matched_host IS NOT NULL;`)
	return err
}

type HVNode struct {
	Source   string    `json:"source"`
	Node     string    `json:"node"`
	HostName string    `json:"host_name"`
	Online   bool      `json:"online"`
	LastSeen time.Time `json:"last_seen"`
}

type HVVM struct {
	Source      string    `json:"source"`
	VMID        string    `json:"vmid"`
	Type        string    `json:"type"`
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	Node        string    `json:"node"`
	Status      string    `json:"status"`
	OnBoot      bool      `json:"onboot"`
	MACs        []string  `json:"macs"`
	MatchedHost string    `json:"matched_host,omitempty"`
	Reporter    string    `json:"reporter"`
	LastSeen    time.Time `json:"last_seen"`
}

// HVReport는 에이전트 한 대가 보낸 목록 — VMs는 그 에이전트 노드(LocalNode)의 것만
type HVReport struct {
	Reporter, Type, Source, LocalNode string
	Nodes                             []HVNode
	VMs                               []HVVM
}

// 이 기간 안 보인 VM·노드는 지운다 (지워졌거나 에이전트를 끈 것). 화면은 last_seen으로 "사라짐"을 표시
const hvRetention = 7 * 24 * time.Hour

// Save는 보고 하나를 반영한다. 매칭은 받을 때마다 다시 계산 — 에이전트가 나중에 깔려도 다음 보고에서 묶임
func (s *HypervisorStore) Save(ctx context.Context, r HVReport) error {
	macHost, err := s.macHosts(ctx)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, n := range r.Nodes {
		// host_name은 그 노드가 자기 노드로 보고할 때만 바꿈 — 다른 노드가 대신 알린 온라인 여부로 덮지 않음
		host := ""
		if n.Node == r.LocalNode {
			host = r.Reporter
		}
		if _, err := tx.Exec(ctx, `INSERT INTO hv_nodes (source, node, host_name, online, last_seen) VALUES ($1, $2, $3, $4, NOW())
			ON CONFLICT (source, node) DO UPDATE SET online = EXCLUDED.online, last_seen = NOW(),
			host_name = CASE WHEN EXCLUDED.host_name <> '' THEN EXCLUDED.host_name ELSE hv_nodes.host_name END`,
			r.Source, n.Node, host, n.Online); err != nil {
			return err
		}
	}
	for _, v := range r.VMs {
		if v.MACs == nil {
			v.MACs = []string{} // nil은 NULL로 들어가 NOT NULL에 걸림
		}
		var matched *string
		if h := MatchHost(v.MACs, macHost); h != "" && h != r.Reporter {
			matched = &h
		}
		if _, err := tx.Exec(ctx, `INSERT INTO hv_vms (source, vmid, type, name, kind, node, status, onboot, macs, matched_host, reporter, last_seen)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW())
			ON CONFLICT (source, vmid) DO UPDATE SET type = EXCLUDED.type, name = EXCLUDED.name, kind = EXCLUDED.kind, node = EXCLUDED.node,
			status = EXCLUDED.status, onboot = EXCLUDED.onboot, macs = EXCLUDED.macs, matched_host = EXCLUDED.matched_host,
			reporter = EXCLUDED.reporter, last_seen = NOW()`,
			r.Source, v.VMID, r.Type, v.Name, v.Kind, r.LocalNode, v.Status, v.OnBoot, v.MACs, matched, r.Reporter); err != nil {
			return err
		}
	}
	cut := time.Now().Add(-hvRetention)
	if _, err := tx.Exec(ctx, `DELETE FROM hv_vms WHERE last_seen < $1`, cut); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM hv_nodes WHERE last_seen < $1`, cut); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// macHosts는 에이전트 스펙의 MAC → 서버 이름. 두 서버에 같은 MAC이 있으면 ""(묶지 않음)
func (s *HypervisorStore) macHosts(ctx context.Context) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT host_name, networks FROM agent_specs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	specs := map[string][]byte{}
	for rows.Next() {
		var host string
		var nets []byte
		if err := rows.Scan(&host, &nets); err != nil {
			return nil, err
		}
		specs[host] = nets
	}
	return MACIndex(specs), rows.Err()
}

// MACIndex는 서버 이름 → networks JSON([{name,mac,ipv4}])에서 MAC → 서버 이름 표를 만든다
func MACIndex(specs map[string][]byte) map[string]string {
	out := map[string]string{}
	for host, raw := range specs {
		var nets []struct {
			MAC string `json:"mac"`
		}
		if json.Unmarshal(raw, &nets) != nil {
			continue
		}
		for _, n := range nets {
			m := NormMAC(n.MAC)
			if m == "" || m == "00:00:00:00:00:00" {
				continue
			}
			if prev, ok := out[m]; ok && prev != host {
				out[m] = "" // 두 서버에 같은 MAC — 근거로 못 씀
				continue
			}
			out[m] = host
		}
	}
	return out
}

// MatchHost는 VM의 MAC 중 하나라도 한 서버와 맞으면 그 서버. 서로 다른 서버와 맞으면 ""
func MatchHost(macs []string, index map[string]string) string {
	found := ""
	for _, m := range macs {
		h := index[NormMAC(m)]
		if h == "" {
			continue
		}
		if found != "" && found != h {
			return ""
		}
		found = h
	}
	return found
}

// NormMAC — 대소문자·구분자(-) 차이를 없앰
func NormMAC(m string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(m)), "-", ":")
}

// SourceCount — 웹이 가상화 화면을 그릴지 정하는 값. 0이면 기능을 안 쓰는 곳
func (s *HypervisorStore) SourceCount(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(DISTINCT source) FROM hv_nodes`).Scan(&n)
	return n, err
}

func (s *HypervisorStore) List(ctx context.Context) ([]HVNode, []HVVM, error) {
	nodes := []HVNode{}
	rows, err := s.pool.Query(ctx, `SELECT source, node, host_name, online, last_seen FROM hv_nodes ORDER BY source, node`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var n HVNode
		if err := rows.Scan(&n.Source, &n.Node, &n.HostName, &n.Online, &n.LastSeen); err != nil {
			rows.Close()
			return nil, nil, err
		}
		nodes = append(nodes, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	vms := []HVVM{}
	rows, err = s.pool.Query(ctx, `SELECT source, vmid, type, name, kind, node, status, onboot, macs, COALESCE(matched_host, ''), reporter, last_seen
		FROM hv_vms ORDER BY source, node, name`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v HVVM
		if err := rows.Scan(&v.Source, &v.VMID, &v.Type, &v.Name, &v.Kind, &v.Node, &v.Status, &v.OnBoot, &v.MACs, &v.MatchedHost, &v.Reporter, &v.LastSeen); err != nil {
			return nil, nil, err
		}
		vms = append(vms, v)
	}
	return nodes, vms, rows.Err()
}
