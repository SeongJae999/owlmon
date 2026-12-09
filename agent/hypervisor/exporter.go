package hypervisor

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// RegisterMetrics는 마지막 수집 결과를 OTLP 메트릭으로 내보낸다 (agent/snmp/exporter.go와 같은 방식).
//
//	hv.source.up               — 수집 성공 1/실패 0
//	hv.node.up                 — 클러스터 관점 노드 온라인
//	hv.vm.running              — running 1, 그 외 0
//	hv.vm.cpu                  — 0~1, 호스트 관점
//	hv.vm.memory.used / .max   — 바이트
//	hv.vm.disk.used / .max     — LXC만 (qemu는 항상 0이라 내보내지 않음)
//	hv.vm.disk.read / .write, hv.vm.net.rx / .tx — 누적 바이트 (rate는 Prometheus가 계산)
//	hv.vm.uptime               — 초
//	hv.storage.used / .total   — 바이트
func RegisterMetrics(meter metric.Meter, p *Proxmox) error {
	g := func(name, desc, unit string) (metric.Float64ObservableGauge, error) {
		return meter.Float64ObservableGauge(name, metric.WithDescription(desc), metric.WithUnit(unit))
	}
	c := func(name, desc string) (metric.Float64ObservableCounter, error) {
		return meter.Float64ObservableCounter(name, metric.WithDescription(desc), metric.WithUnit("By"))
	}
	var err error
	must := func(x metric.Float64ObservableGauge, e error) metric.Float64ObservableGauge {
		if err == nil {
			err = e
		}
		return x
	}
	mustC := func(x metric.Float64ObservableCounter, e error) metric.Float64ObservableCounter {
		if err == nil {
			err = e
		}
		return x
	}
	srcUp := must(g("hv.source.up", "하이퍼바이저 수집 성공 (1=OK, 0=실패)", ""))
	nodeUp := must(g("hv.node.up", "하이퍼바이저 노드 온라인 (1=online)", ""))
	running := must(g("hv.vm.running", "VM 실행 중 (1=running)", ""))
	cpu := must(g("hv.vm.cpu", "VM CPU 사용률 (0~1, 호스트 관점)", "")) // 단위 "1"이면 Collector가 이름에 _ratio를 붙여 이름이 흔들림
	memUsed := must(g("hv.vm.memory.used", "VM 메모리 사용 (호스트 관점)", "By"))
	memMax := must(g("hv.vm.memory.max", "VM 메모리 할당", "By"))
	diskUsed := must(g("hv.vm.disk.used", "컨테이너 디스크 사용", "By"))
	diskMax := must(g("hv.vm.disk.max", "컨테이너 디스크 크기", "By"))
	uptime := must(g("hv.vm.uptime", "VM 가동 시간", "s"))
	stUsed := must(g("hv.storage.used", "저장소 사용", "By"))
	stTotal := must(g("hv.storage.total", "저장소 크기", "By"))
	dRead := mustC(c("hv.vm.disk.read", "VM 디스크 누적 읽기"))
	dWrite := mustC(c("hv.vm.disk.write", "VM 디스크 누적 쓰기"))
	nRx := mustC(c("hv.vm.net.rx", "VM 네트워크 누적 수신"))
	nTx := mustC(c("hv.vm.net.tx", "VM 네트워크 누적 송신"))
	if err != nil {
		return err
	}

	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		s := p.Snapshot()
		if s.At.IsZero() {
			return nil // 첫 수집 전
		}
		src := attribute.String("source", s.Source)
		up := 0.0
		if s.OK {
			up = 1
		}
		o.ObserveFloat64(srcUp, up, metric.WithAttributes(src))
		if !s.OK {
			return nil // 실패 때 지난 값을 계속 내보내면 멈춘 값을 살아 있는 값으로 보게 됨
		}
		for _, n := range s.Nodes {
			o.ObserveFloat64(nodeUp, b2f(n.Online), metric.WithAttributes(src, attribute.String("node", n.Name)))
		}
		for _, v := range s.VMs {
			a := metric.WithAttributes(src, attribute.String("node", v.Node), attribute.String("vmid", v.ID),
				attribute.String("vm", v.Name), attribute.String("kind", v.Kind))
			o.ObserveFloat64(running, b2f(v.Status == "running"), a)
			o.ObserveFloat64(memMax, v.MemMax, a)
			if v.HasDisk {
				o.ObserveFloat64(diskMax, v.DiskMax, a)
			}
			if v.Status != "running" {
				continue
			}
			o.ObserveFloat64(cpu, v.CPU, a)
			o.ObserveFloat64(memUsed, v.MemUsed, a)
			o.ObserveFloat64(uptime, v.Uptime, a)
			if v.HasDisk {
				o.ObserveFloat64(diskUsed, v.DiskUsed, a)
			}
			o.ObserveFloat64(dRead, v.DiskRead, a)
			o.ObserveFloat64(dWrite, v.DiskWrite, a)
			o.ObserveFloat64(nRx, v.NetIn, a)
			o.ObserveFloat64(nTx, v.NetOut, a)
		}
		for _, st := range s.Storages {
			if !st.Active {
				continue
			}
			a := metric.WithAttributes(src, attribute.String("node", st.Node), attribute.String("storage", st.Name))
			o.ObserveFloat64(stUsed, st.Used, a)
			o.ObserveFloat64(stTotal, st.Total, a)
		}
		return nil
	}, srcUp, nodeUp, running, cpu, memUsed, memMax, diskUsed, diskMax, uptime, stUsed, stTotal, dRead, dWrite, nRx, nTx)
	return err
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
