package main

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// 이름·단위·라벨은 agent/collector 와 똑같이 — Collector가 Prometheus 이름으로 바꾸는 규칙
// (단위 % → _percent 등)도 같아야 웹·서버 쿼리(system_cpu_usage_percent{host_name=...})에 잡힌다.
const (
	mCPU      = "system.cpu.usage"
	mMemPct   = "system.memory.usage_percent"
	mMemUsed  = "system.memory.used_bytes"
	mDiskPct  = "system.disk.usage_percent"
	mDiskUsed = "system.disk.used_bytes"
	mDiskTot  = "system.disk.total_bytes"
	mNetRx    = "system.network.rx_bytes_per_second"
	mNetTx    = "system.network.tx_bytes_per_second"
	mInfo     = "owlmon.agent.info"
)

const gb = 1 << 30

func (h host) resource() *resource.Resource {
	return resource.NewWithAttributes(semconv.SchemaURL,
		semconv.ServiceName("owlmon-agent"),
		semconv.ServiceVersion("0.1.0"),
		semconv.HostName(h.name),
	)
}

func f64(name, unit string, pts []metricdata.DataPoint[float64]) metricdata.Metrics {
	return metricdata.Metrics{Name: name, Unit: unit, Data: metricdata.Gauge[float64]{DataPoints: pts}}
}

func i64(name, unit string, pts []metricdata.DataPoint[int64]) metricdata.Metrics {
	return metricdata.Metrics{Name: name, Unit: unit, Data: metricdata.Gauge[int64]{DataPoints: pts}}
}

// buildMetrics — 한 서버의 times 시각들 값을 한 묶음으로 (과거값은 여러 시각, 실시간은 한 시각)
func (h host) buildMetrics(times []time.Time, now time.Time) metricdata.ResourceMetrics {
	var cpu, memPct, diskPct, rx, tx []metricdata.DataPoint[float64]
	var memUsed, diskUsed, diskTot, info []metricdata.DataPoint[int64]
	ifAttr := attribute.NewSet(attribute.String("interface", h.iface))
	ipAttr := attribute.NewSet(attribute.String("host.ip", h.ip))
	for _, t := range times {
		c, m := h.cpuPercent(t, now), h.memPercent(t, now)
		cpu = append(cpu, metricdata.DataPoint[float64]{Time: t, Value: c})
		memPct = append(memPct, metricdata.DataPoint[float64]{Time: t, Value: m})
		memUsed = append(memUsed, metricdata.DataPoint[int64]{Time: t, Value: int64(m / 100 * float64(h.memGB) * gb)})
		for _, mt := range h.mounts {
			a := attribute.NewSet(attribute.String("mountpoint", mt.path), attribute.String("device", mt.device))
			p := h.diskPercent(mt, t, now)
			total := mt.totalGB * gb
			diskPct = append(diskPct, metricdata.DataPoint[float64]{Attributes: a, Time: t, Value: p})
			diskUsed = append(diskUsed, metricdata.DataPoint[int64]{Attributes: a, Time: t, Value: int64(p / 100 * total)})
			diskTot = append(diskTot, metricdata.DataPoint[int64]{Attributes: a, Time: t, Value: int64(total)})
		}
		r, x := h.netBytesPerSec(t)
		rx = append(rx, metricdata.DataPoint[float64]{Attributes: ifAttr, Time: t, Value: r})
		tx = append(tx, metricdata.DataPoint[float64]{Attributes: ifAttr, Time: t, Value: x})
		info = append(info, metricdata.DataPoint[int64]{Attributes: ipAttr, Time: t, Value: 1})
	}
	return metricdata.ResourceMetrics{
		Resource: h.resource(),
		ScopeMetrics: []metricdata.ScopeMetrics{{
			Scope: instrumentation.Scope{Name: "owlmon.agent"},
			Metrics: []metricdata.Metrics{
				f64(mCPU, "%", cpu),
				f64(mMemPct, "%", memPct),
				i64(mMemUsed, "By", memUsed),
				f64(mDiskPct, "%", diskPct),
				i64(mDiskUsed, "By", diskUsed),
				i64(mDiskTot, "By", diskTot),
				f64(mNetRx, "", rx),
				f64(mNetTx, "", tx),
				i64(mInfo, "", info),
			},
		}},
	}
}

type metricSender struct {
	exp metric.Exporter
}

func newMetricSender(ctx context.Context, endpoint string) (*metricSender, error) {
	exp, err := otlpmetricgrpc.New(ctx,
		otlpmetricgrpc.WithEndpoint(endpoint),
		otlpmetricgrpc.WithInsecure(), // Collector에 직접 (nginx 안 거침) — 서버 안 127.0.0.1 / compose 내부망만
		otlpmetricgrpc.WithTimeout(10*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("OTLP exporter: %w", err)
	}
	return &metricSender{exp: exp}, nil
}

func (s *metricSender) send(ctx context.Context, rm metricdata.ResourceMetrics) error {
	return s.exp.Export(ctx, &rm)
}

func (s *metricSender) close(ctx context.Context) { _ = s.exp.Shutdown(ctx) }

// backfillTimes — [from, until) 를 step 간격으로, chunk개씩 묶어서 (한 번에 보내는 크기 제한)
func backfillTimes(from, until time.Time, step time.Duration, chunk int) [][]time.Time {
	var out [][]time.Time
	var cur []time.Time
	for t := from.Truncate(step); t.Before(until); t = t.Add(step) {
		if t.Before(from) {
			continue
		}
		cur = append(cur, t)
		if len(cur) == chunk {
			out = append(out, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
