package prom

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHVStatusAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		var rows []string
		switch {
		case strings.Contains(q, "disk_read"):
			rows = []string{`{"metric":{"source":"lab","vmid":"100"},"value":[0,"512"]}`, `{"metric":{"source":"lab","vmid":"999"},"value":[0,"1"]}`}
		case strings.Contains(q, "rate("):
			_, _ = w.Write([]byte(`{"status":"error"}`)) // IO 조회 하나가 실패해도 나머지는 살아야 함
			return
		default:
			rows = []string{
				`{"metric":{"__name__":"hv_source_up","source":"lab"},"value":[0,"1"]}`,
				`{"metric":{"__name__":"hv_vm_running","source":"lab","vmid":"100"},"value":[0,"1"]}`,
				`{"metric":{"__name__":"hv_vm_cpu","source":"lab","vmid":"100"},"value":[0,"0.25"]}`,
				`{"metric":{"__name__":"hv_vm_memory_max_bytes","source":"lab","vmid":"100"},"value":[0,"4000"]}`,
				`{"metric":{"__name__":"hv_vm_running","source":"lab","vmid":"101"},"value":[0,"0"]}`,
				`{"metric":{"__name__":"hv_storage_used_bytes","source":"lab","node":"a","storage":"local"},"value":[0,"10"]}`,
				`{"metric":{"__name__":"hv_storage_total_bytes","source":"lab","node":"a","storage":"local"},"value":[0,"100"]}`,
			}
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(rows, ",") + `]}}`))
	}))
	defer srv.Close()

	st, err := HVStatusAll(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !st.SourceUp["lab"] {
		t.Fatal("source up")
	}
	vm := st.VMs[HVKey("lab", "100")]
	if vm == nil || !vm.Running || vm.CPU != 0.25 || vm.MemMax != 4000 || vm.DiskReadBps != 512 {
		t.Fatalf("vm 100 = %+v", vm)
	}
	if st.VMs[HVKey("lab", "101")].Running || st.VMs[HVKey("lab", "999")] != nil {
		t.Fatalf("vms = %+v", st.VMs)
	}
	if len(st.Storages) != 1 || st.Storages[0].Used != 10 || st.Storages[0].Total != 100 {
		t.Fatalf("storages = %+v", st.Storages)
	}
}
