package hypervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/seongJae/owlmon/agent/config"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// willdev 실측(2026-12-09, PVE 8.4)과 같은 모양 — 노드 b는 offline이라 그쪽 VM·저장소는 unknown에 값 없음
const statusCluster = `{"data":[{"type":"cluster","name":"lab","nodes":2},
{"type":"node","name":"a","local":1,"online":1},{"type":"node","name":"b","local":0,"online":0}]}`

const statusSingle = `{"data":[{"type":"node","name":"solo","local":1,"online":1}]}`

const resources = `{"data":[
{"type":"node","node":"a","status":"online"},
{"type":"node","node":"b","status":"offline"},
{"type":"qemu","vmid":100,"name":"web","node":"a","status":"running","template":0,"cpu":0.25,"mem":1000,"maxmem":4000,"disk":0,"maxdisk":50000,"diskread":10,"diskwrite":20,"netin":30,"netout":40,"uptime":99},
{"type":"qemu","vmid":101,"name":"old","node":"a","status":"stopped","template":0,"mem":0,"maxmem":2000,"disk":0,"maxdisk":9000},
{"type":"qemu","vmid":9001,"name":"tmpl","node":"a","status":"stopped","template":1},
{"type":"lxc","vmid":112,"name":"ct","node":"a","status":"running","cpu":0.5,"mem":10,"maxmem":20,"disk":300,"maxdisk":900,"uptime":5},
{"type":"qemu","vmid":200,"node":"b","status":"unknown"},
{"type":"storage","storage":"local","node":"a","status":"available","disk":1.5e9,"maxdisk":2e9},
{"type":"storage","storage":"nfs","node":"a","status":"unknown"},
{"type":"storage","storage":"local","node":"b","status":"unknown"},
{"type":"pool","pool":"p"},{"type":"sdn","sdn":"x","node":"a"}]}`

var configs = map[string]string{
	"/api2/json/nodes/a/qemu/100/config": `{"data":{"name":"web","onboot":1,"net0":"virtio=BC:24:11:02:C6:F4,bridge=vmbr0","net1":"e1000=52:54:00:AA:BB:CC,bridge=vmbr1","cipassword":"**********"}}`,
	"/api2/json/nodes/a/qemu/101/config": `{"data":{"name":"old","net0":"virtio=52:54:00:44:31:49,bridge=vmbr0"}}`,
	"/api2/json/nodes/a/lxc/112/config":  `{"data":{"hostname":"ct","onboot":0,"net0":"name=eth0,bridge=vmbr0,hwaddr=BC:24:11:9F:00:01,ip=dhcp"}}`,
}

type fake struct {
	status   string
	res      string
	code     int
	confHits atomic.Int32
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "PVEAPIToken=owlmon@pve!monitor=secret" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.code != 0 {
		w.WriteHeader(f.code)
		return
	}
	switch p := r.URL.Path; {
	case p == "/api2/json/cluster/status":
		w.Write([]byte(f.status))
	case p == "/api2/json/cluster/resources":
		w.Write([]byte(f.res))
	case configs[p] != "":
		f.confHits.Add(1)
		w.Write([]byte(configs[p]))
	default:
		http.NotFound(w, r)
	}
}

func newPVE(t *testing.T, f *fake) (*Proxmox, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	fp := sha256.Sum256(srv.Certificate().Raw)
	tc, err := config.PinnedTLS("test", hex.EncodeToString(fp[:]), "지문 불일치")
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProxmox(srv.URL, "owlmon@pve!monitor=secret", tc, "host-fallback")
	if err != nil {
		t.Fatal(err)
	}
	return p, srv
}

func TestPollCluster(t *testing.T) {
	f := &fake{status: statusCluster, res: resources}
	p, _ := newPVE(t, f)
	p.Poll(context.Background())
	s := p.Snapshot()
	if !s.OK || s.Source != "lab" || s.LocalNode != "a" {
		t.Fatalf("snapshot = %+v", s)
	}
	// 노드 온라인은 클러스터 전체 — 죽은 노드 b를 a가 대신 알림
	if len(s.Nodes) != 2 || !s.Nodes[0].Online || s.Nodes[1].Online {
		t.Fatalf("nodes = %+v", s.Nodes)
	}
	// 자기 노드 VM만, 템플릿 제외 — b의 unknown VM은 b의 일
	ids := []string{}
	for _, v := range s.VMs {
		ids = append(ids, v.ID)
	}
	if strings.Join(ids, ",") != "100,101,112" {
		t.Fatalf("vms = %v", ids)
	}
	web, ct := s.VMs[0], s.VMs[2]
	if !web.OnBoot || strings.Join(web.MACs, ",") == "" || web.HasDisk || web.CPU != 0.25 {
		t.Fatalf("web = %+v", web)
	}
	macs := slices.Sorted(slices.Values(web.MACs))
	if got := strings.Join(macs, ","); got != "52:54:00:aa:bb:cc,bc:24:11:02:c6:f4" {
		t.Fatalf("web macs = %s", got)
	}
	if ct.Kind != "lxc" || !ct.HasDisk || ct.DiskUsed != 300 || ct.OnBoot || len(ct.MACs) != 1 || ct.MACs[0] != "bc:24:11:9f:00:01" {
		t.Fatalf("ct = %+v", ct)
	}
	if len(s.Storages) != 2 || s.Storages[0].Name != "local" || !s.Storages[0].Active || s.Storages[1].Active {
		t.Fatalf("storages = %+v", s.Storages)
	}
}

func TestPollSingleNodeUsesNodeName(t *testing.T) {
	p, _ := newPVE(t, &fake{status: statusSingle, res: `{"data":[]}`})
	p.Poll(context.Background())
	if s := p.Snapshot(); !s.OK || s.Source != "solo" || s.LocalNode != "solo" {
		t.Fatalf("snapshot = %+v", s)
	}
}

// VM 구성은 새 VM이 보일 때만 다시 읽음 — 주기마다 VM 수만큼 호출하지 않게
func TestConfigCached(t *testing.T) {
	f := &fake{status: statusCluster, res: resources}
	p, _ := newPVE(t, f)
	p.Poll(context.Background())
	p.Poll(context.Background())
	if n := f.confHits.Load(); n != 3 {
		t.Fatalf("config 호출 %d번, 3번이어야 함", n)
	}
	f.res = strings.Replace(resources, `{"type":"pool"`, `{"type":"qemu","vmid":102,"name":"new","node":"a","status":"running"},{"type":"pool"`, 1)
	p.Poll(context.Background())
	if n := f.confHits.Load(); n != 6 { // 새 VM 102(구성 없음 → 실패) 포함 다시 읽음
		t.Fatalf("새 VM 뒤 config 호출 %d번", n)
	}
}

func TestForbiddenIsReported(t *testing.T) {
	p, _ := newPVE(t, &fake{code: http.StatusForbidden})
	p.Poll(context.Background())
	s := p.Snapshot()
	if s.OK || !strings.Contains(s.Err, "PVEAuditor") || s.Source != "host-fallback" {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestPinMismatchRejected(t *testing.T) {
	srv := httptest.NewTLSServer(&fake{status: statusCluster, res: resources})
	defer srv.Close()
	tc, _ := config.PinnedTLS("test", strings.Repeat("ab", 32), "지문 불일치")
	p, _ := NewProxmox(srv.URL, "owlmon@pve!monitor=secret", tc, "h")
	p.Poll(context.Background())
	if s := p.Snapshot(); s.OK || !strings.Contains(s.Err, "지문 불일치") {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestTokenFormat(t *testing.T) {
	for _, tok := range []string{"", "secret", "owlmon@pve=secret", "!id=x"} {
		if _, err := NewProxmox("https://x", tok, nil, "h"); err == nil {
			t.Errorf("%q 통과하면 안 됨", tok)
		}
	}
}

func TestMetrics(t *testing.T) {
	p, _ := newPVE(t, &fake{status: statusCluster, res: resources})
	reader := metric.NewManualReader()
	if err := RegisterMetrics(metric.NewMeterProvider(metric.WithReader(reader)).Meter("t"), p); err != nil {
		t.Fatal(err)
	}
	p.Poll(context.Background())
	got := collect(t, reader)
	if got["hv.source.up"] != 1 || got["hv.node.up"] != 2 || got["hv.vm.running"] != 3 || got["hv.vm.cpu"] != 2 {
		t.Fatalf("points = %v", got)
	}
	// qemu 디스크 사용량(항상 0)은 내보내지 않음 — 컨테이너 1개만. 정지 VM은 사용량 없음
	if got["hv.vm.disk.used"] != 1 || got["hv.vm.memory.used"] != 2 || got["hv.vm.memory.max"] != 3 || got["hv.storage.used"] != 1 {
		t.Fatalf("points = %v", got)
	}

	// 실패하면 원본 up=0만 — 지난 값을 살아 있는 값처럼 내보내지 않음
	p.base = "https://127.0.0.1:1/api2/json"
	p.statusAt = p.statusAt.AddDate(-1, 0, 0)
	p.Poll(context.Background())
	got = collect(t, reader)
	if len(got) != 1 || got["hv.source.up"] != 1 {
		t.Fatalf("실패 뒤 points = %v", got)
	}
}

// collect는 메트릭 이름 → 데이터 포인트 수
func collect(t *testing.T, r *metric.ManualReader) map[string]int {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Gauge[float64]:
				out[m.Name] = len(d.DataPoints)
			case metricdata.Sum[float64]:
				out[m.Name] = len(d.DataPoints)
			}
			if out[m.Name] == 0 {
				delete(out, m.Name)
			}
		}
	}
	return out
}

// 서버로 보내는 VM 목록 — 사용량은 빼고 구성만, MAC 없으면 빈 배열 (null이면 서버가 매칭 칸을 비움)
func TestInventoryOf(t *testing.T) {
	inv := inventoryOf(Snapshot{Source: "lab", LocalNode: "a", Nodes: []Node{{"a", true}},
		VMs: []VM{{ID: "100", Name: "web", Kind: "qemu", Node: "a", Status: "running", OnBoot: true, CPU: 0.5}}}, "host-a")
	b, _ := json.Marshal(inv)
	want := `{"host":"host-a","type":"proxmox","source":"lab","local_node":"a","nodes":[{"name":"a","online":true}],"vms":[{"id":"100","name":"web","kind":"qemu","node":"a","status":"running","onboot":true,"macs":[]}]}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}
