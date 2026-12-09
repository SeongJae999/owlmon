package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/seongJae/owlmon/server/db"
)

// demoTokenBy — 등록 토큰 created_by. 지우기에서 이 값으로 토큰 흔적을 찾는다.
const demoTokenBy = "demo-data"

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// enrollKeys — 가짜 서버마다 서버 전용 키를 발급한다 (실제 설치와 같은 등록 경로: 일회용 토큰 → Enroll).
// 로그·스펙 API는 키에 묶인 이름으로 host를 덮어쓰므로 서버마다 키가 있어야 그 이름으로 들어간다.
// 키는 메모리에만 두고, 다시 시작하면 새로 발급한다 (같은 이름이면 예전 키는 바로 무효).
func enrollKeys(ctx context.Context, store *db.AgentStore, fleet []host) (map[string]string, error) {
	keys := make(map[string]string, len(fleet))
	for _, h := range fleet {
		if !isDemoName(h.name) {
			return nil, fmt.Errorf("시연 서버 이름은 %q 로 시작해야 함: %s", demoPrefix, h.name)
		}
		token, key := randHex(24), randHex(32)
		if _, err := store.CreateEnrollToken(ctx, h.name, token, demoTokenBy, 5*time.Minute); err != nil {
			return nil, fmt.Errorf("%s 등록 토큰: %w", h.name, err)
		}
		name, _, err := store.Enroll(ctx, token, key)
		if err != nil {
			return nil, fmt.Errorf("%s 등록: %w", h.name, err)
		}
		keys[name] = key
	}
	return keys, nil
}

type apiClient struct {
	base string
	hc   *http.Client
}

func newAPIClient(base string) *apiClient {
	return &apiClient{base: strings.TrimRight(base, "/"), hc: &http.Client{Timeout: 30 * time.Second}}
}

// waitHealthy — compose에서 서버보다 먼저 뜰 수 있으니 /api/health 가 200 될 때까지 (최대 limit)
func (c *apiClient) waitHealthy(ctx context.Context, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/health", nil)
		resp, err := c.hc.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("서버(%s)가 응답하지 않음: %w", c.base, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (c *apiClient) post(ctx context.Context, path, key string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Key", key)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: HTTP %d %s", path, resp.StatusCode, bytes.TrimSpace(msg))
	}
	return nil
}

// sendLogs — 에이전트(logtail/sender.go)와 같은 /api/logs/ingest 형식, 500줄씩
func (c *apiClient) sendLogs(ctx context.Context, key string, entries []logEntry) error {
	for len(entries) > 0 {
		n := min(500, len(entries))
		if err := c.post(ctx, "/api/logs/ingest", key, map[string]any{"entries": entries[:n]}); err != nil {
			return err
		}
		entries = entries[n:]
	}
	return nil
}

// specs — agent/specs 의 Specs 와 같은 JSON 모양
func (h host) specs() map[string]any {
	cpuModel := "Intel(R) Xeon(R) Silver 4314 CPU @ 2.40GHz"
	if h.role == roleDB {
		cpuModel = "Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz"
	}
	var disks, topo []map[string]any
	for i, m := range h.mounts {
		dev := strings.TrimPrefix(m.device, "/dev/")
		disk := strings.TrimRight(dev, "0123456789")
		size := uint64(m.totalGB * gb)
		rot := m.totalGB >= 2000 // 큰 데이터 디스크는 HDD
		model := "VMware Virtual disk"
		disks = append(disks, map[string]any{"name": disk, "size_bytes": size, "rotational": rot, "model": model})
		part := map[string]any{"name": dev, "type": "part", "size_bytes": size, "fstype": "ext4", "mountpoint": m.path, "rotational": rot}
		children := []map[string]any{part}
		if i == 0 {
			children = []map[string]any{
				{"name": disk + "1", "type": "part", "size_bytes": uint64(gb), "fstype": "vfat", "mountpoint": "/boot/efi", "rotational": rot},
				part,
			}
		}
		topo = append(topo, map[string]any{"name": disk, "type": "disk", "size_bytes": size, "rotational": rot, "model": model, "children": children})
	}
	return map[string]any{
		"host_name":          h.name,
		"cpu":                map[string]any{"model": cpuModel, "cores": h.cores, "sockets": 1},
		"memory_total_bytes": uint64(h.memGB) * gb,
		"disks":              disks,
		"networks":           []map[string]any{{"name": h.iface, "mac": demoMAC(h.name), "ipv4": []string{h.ip + "/24"}}},
		"disk_topology":      topo,
		"os_pretty_name":     "Ubuntu 24.04.1 LTS",
		"kernel_version":     "6.8.0-49-generic",
		"virtualization":     "vmware",
		"arch":               "x86_64",
	}
}

// demoMAC — 로컬 관리 주소(02:...)로 서버마다 고정
func demoMAC(name string) string {
	x := dayHash(name, time.Time{}, "mac")
	return fmt.Sprintf("02:de:%02x:%02x:%02x:%02x", byte(x), byte(x>>8), byte(x>>16), byte(x>>24))
}
