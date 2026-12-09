package handler

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHVPayloadValidation(t *testing.T) {
	ok := `{"type":"proxmox","source":"lab","local_node":"a","nodes":[{"name":"a","online":true}],
		"vms":[{"id":"100","name":"web","kind":"qemu","node":"a","status":"running","macs":["BC-24-11-02-C6-F4","junk"]}]}`
	var p hvPayload
	if err := json.Unmarshal([]byte(ok), &p); err != nil {
		t.Fatal(err)
	}
	r, err := p.toReport("pve-a")
	if err != nil {
		t.Fatal(err)
	}
	if r.Reporter != "pve-a" || len(r.VMs) != 1 || strings.Join(r.VMs[0].MACs, ",") != "bc:24:11:02:c6:f4" {
		t.Fatalf("report = %+v", r)
	}

	bad := map[string]string{
		"종류":       `"type":"vmware"`,
		"원본 없음":    `"source":""`,
		"다른 노드 VM": `"vms":[{"id":"1","kind":"qemu","node":"b","status":"running"}]`,
		"VM 종류":    `"vms":[{"id":"1","kind":"docker","node":"a","status":"running"}]`,
		"긴 이름":     `"local_node":"` + strings.Repeat("x", 300) + `"`,
	}
	for name, field := range bad {
		var p hvPayload
		body := `{"type":"proxmox","source":"lab","local_node":"a","vms":[],` + field + `}`
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := p.toReport("pve-a"); err == nil {
			t.Errorf("%s: 거부해야 함", name)
		}
	}
}
