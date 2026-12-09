package db

import (
	"context"
	"os"
	"testing"
)

func TestMACMatch(t *testing.T) {
	idx := MACIndex(map[string][]byte{
		"web":   []byte(`[{"name":"eth0","mac":"BC:24:11:02:C6:F4"},{"name":"lo","mac":"00:00:00:00:00:00"}]`),
		"db":    []byte(`[{"name":"eth0","mac":"52-54-00-aa-bb-cc"}]`),
		"clone": []byte(`[{"name":"eth0","mac":"52:54:00:11:11:11"}]`),
		"twin":  []byte(`[{"name":"eth0","mac":"52:54:00:11:11:11"}]`), // 복제 VM처럼 같은 MAC — 근거로 못 씀
		"bad":   []byte(`not json`),
	})
	cases := []struct {
		macs []string
		want string
	}{
		{[]string{"bc:24:11:02:c6:f4"}, "web"},
		{[]string{"52:54:00:AA:BB:CC", "de:ad:00:00:00:01"}, "db"}, // 하나만 맞아도 됨
		{[]string{"bc:24:11:02:c6:f4", "52:54:00:aa:bb:cc"}, ""},   // 서로 다른 서버와 맞으면 묶지 않음
		{[]string{"52:54:00:11:11:11"}, ""},
		{[]string{"00:00:00:00:00:00"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := MatchHost(c.macs, idx); got != c.want {
			t.Errorf("%v → %q, want %q", c.macs, got, c.want)
		}
	}
}

// 실제 PostgreSQL 필요 — OWLMON_TEST_PG_DSN이 없으면 건너뜀 (빈 테스트 DB를 가리킬 것: hv_*·agent_specs 표를 지움)
func TestHypervisorSave(t *testing.T) {
	dsn := os.Getenv("OWLMON_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("OWLMON_TEST_PG_DSN 미설정")
	}
	ctx := context.Background()
	pool, err := Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS hv_vms, hv_nodes, agent_specs;
		CREATE TABLE agent_specs (host_name TEXT PRIMARY KEY, networks JSONB);
		INSERT INTO agent_specs VALUES ('web', '[{"mac":"bc:24:11:02:c6:f4"}]'), ('pve-a', '[{"mac":"d8:43:ae:00:00:01"}]')`); err != nil {
		t.Fatal(err)
	}
	s := NewHypervisorStore(pool)
	if err := s.EnsureTables(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.SourceCount(ctx); n != 0 {
		t.Fatalf("빈 상태 원본 수 %d", n)
	}
	// 노드 a의 에이전트: 클러스터 노드 둘 다 알리고 자기 VM만
	if err := s.Save(ctx, HVReport{Reporter: "pve-a", Type: "proxmox", Source: "lab", LocalNode: "a",
		Nodes: []HVNode{{Node: "a", Online: true}, {Node: "b", Online: false}},
		VMs:   []HVVM{{VMID: "100", Name: "web", Kind: "qemu", Status: "running", OnBoot: true, MACs: []string{"bc:24:11:02:c6:f4"}}}}); err != nil {
		t.Fatal(err)
	}
	// 노드 b의 에이전트가 살아나 보고 — a의 host_name을 지우면 안 됨
	if err := s.Save(ctx, HVReport{Reporter: "pve-b", Type: "proxmox", Source: "lab", LocalNode: "b",
		Nodes: []HVNode{{Node: "a", Online: true}, {Node: "b", Online: true}},
		VMs:   []HVVM{{VMID: "200", Name: "x", Kind: "lxc", Status: "stopped"}}}); err != nil {
		t.Fatal(err)
	}
	nodes, vms, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[0].HostName != "pve-a" || nodes[1].HostName != "pve-b" || !nodes[1].Online {
		t.Fatalf("nodes = %+v", nodes)
	}
	if len(vms) != 2 || vms[0].MatchedHost != "web" || vms[0].Node != "a" || vms[1].MatchedHost != "" || vms[1].Node != "b" {
		t.Fatalf("vms = %+v", vms)
	}
	if n, _ := s.SourceCount(ctx); n != 1 {
		t.Fatalf("원본 수 %d", n)
	}
}
