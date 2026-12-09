package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// 과거 며칠치는 Collector(remote write)로 보내지 않고 promtool 로 TSDB 블록을 만들어 Prometheus 데이터 폴더에 넣는다.
// remote write 로 지난 시각을 넣으려면 out_of_order_time_window 를 켜야 하는데, 그렇게 넣은 값은
// 관리 API(delete_series)로 지워지지 않는다 (v2.51·v2.55·v3.5 에서 확인). 블록은 지워진다.
// Prometheus는 1분마다 데이터 폴더의 새 블록을 읽어 들인다 (재시작 불필요).

// promNames — Collector(prometheusremotewrite, 단위 접미사 붙임)가 실제로 만드는 이름. 개발 스택에서 확인한 값
var promNames = map[string]string{
	mCPU:      "system_cpu_usage_percent",
	mMemPct:   "system_memory_usage_percent",
	mMemUsed:  "system_memory_used_bytes",
	mDiskPct:  "system_disk_usage_percent",
	mDiskUsed: "system_disk_used_bytes",
	mDiskTot:  "system_disk_total_bytes",
	mNetRx:    "system_network_rx_bytes_per_second",
	mNetTx:    "system_network_tx_bytes_per_second",
	mInfo:     "owlmon_agent_info",
}

// resourceLabels — resource_to_telemetry_conversion 으로 붙는 라벨 (job 은 service.name 에서)
func resourceLabels(r *resource.Resource) []string {
	var ls []string
	for _, kv := range r.Attributes() {
		k, v := string(kv.Key), kv.Value.AsString()
		if k == string(semconv.ServiceNameKey) {
			ls = append(ls, fmt.Sprintf(`job=%q`, v))
		}
		ls = append(ls, fmt.Sprintf(`%s=%q`, promLabel(k), v))
	}
	return ls
}

func promLabel(k string) string { return strings.NewReplacer(".", "_", "-", "_").Replace(k) }

func seriesLabels(res []string, attrs attribute.Set) string {
	ls := append([]string(nil), res...)
	for _, kv := range attrs.ToSlice() {
		ls = append(ls, fmt.Sprintf(`%s=%q`, promLabel(string(kv.Key)), kv.Value.Emit()))
	}
	sort.Strings(ls)
	return "{" + strings.Join(ls, ",") + "}"
}

type omSample struct {
	labels string
	t      time.Time
	v      float64
}

// writeOpenMetrics — 메트릭 이름별로 모아서(OpenMetrics는 이름 묶음이 섞이면 안 됨), 시계열마다 시각 순으로.
// 누적 카운터(_total)도 gauge로 적는다 — TSDB는 종류를 저장하지 않아 rate()는 그대로 됨
func writeOpenMetrics(w io.Writer, rms []metricdata.ResourceMetrics) error {
	byName := map[string][]omSample{}
	for _, rm := range rms {
		res := resourceLabels(rm.Resource)
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				name, ok := promNames[m.Name]
				if !ok {
					return fmt.Errorf("Prometheus 이름 모름: %s", m.Name)
				}
				add := func(a attribute.Set, t time.Time, v float64) {
					byName[name] = append(byName[name], omSample{seriesLabels(res, a), t, v})
				}
				switch d := m.Data.(type) {
				case metricdata.Gauge[float64]:
					for _, p := range d.DataPoints {
						add(p.Attributes, p.Time, p.Value)
					}
				case metricdata.Gauge[int64]:
					for _, p := range d.DataPoints {
						add(p.Attributes, p.Time, float64(p.Value))
					}
				case metricdata.Sum[int64]:
					for _, p := range d.DataPoints {
						add(p.Attributes, p.Time, float64(p.Value))
					}
				default:
					return fmt.Errorf("%s: 모르는 종류 %T", m.Name, m.Data)
				}
			}
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	bw := bufio.NewWriterSize(w, 1<<20)
	for _, n := range names {
		ss := byName[n]
		sort.SliceStable(ss, func(i, j int) bool {
			if ss[i].labels != ss[j].labels {
				return ss[i].labels < ss[j].labels
			}
			return ss[i].t.Before(ss[j].t)
		})
		fmt.Fprintf(bw, "# TYPE %s gauge\n", n)
		for _, s := range ss {
			bw.WriteString(n)
			bw.WriteString(s.labels)
			bw.WriteByte(' ')
			bw.WriteString(strconv.FormatFloat(s.v, 'f', -1, 64))
			bw.WriteByte(' ')
			bw.WriteString(strconv.FormatFloat(float64(s.t.UnixMilli())/1000, 'f', 3, 64))
			bw.WriteByte('\n')
		}
	}
	bw.WriteString("# EOF\n")
	return bw.Flush()
}

// dayChunks — [from, until) 를 UTC 0시 경계로 자름 (promtool 블록이 2시간 단위로 정렬되므로 파일끼리 겹치지 않게)
func dayChunks(from, until time.Time) [][2]time.Time {
	var out [][2]time.Time
	for s := from; s.Before(until); {
		e := s.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		if e.After(until) {
			e = until
		}
		out = append(out, [2]time.Time{s, e})
		s = e
	}
	return out
}

type blockBackfill struct {
	promtool, dataDir string
}

// run — 하루씩 OpenMetrics 파일을 만들어 promtool 로 블록 생성. 하루치 14대 ≈ 150MB 임시 파일
// gen — 그 시각들의 메트릭 (서버·장비 묶음마다 하나씩)
func (b blockBackfill) run(ctx context.Context, gen func(times []time.Time) []metricdata.ResourceMetrics, from, until time.Time, step time.Duration) error {
	for _, c := range dayChunks(from, until) {
		var times []time.Time
		for _, chunk := range backfillTimes(c[0], c[1], step, 1<<30) {
			times = append(times, chunk...)
		}
		if len(times) == 0 {
			continue
		}
		f, err := os.CreateTemp("", "owlmon-demo-*.om")
		if err != nil {
			return err
		}
		err = writeOpenMetrics(f, gen(times))
		f.Close()
		if err == nil {
			cmd := exec.CommandContext(ctx, b.promtool, "tsdb", "create-blocks-from", "openmetrics", "-q", f.Name(), b.dataDir)
			if out, e := cmd.CombinedOutput(); e != nil {
				err = fmt.Errorf("promtool: %v: %s", e, strings.TrimSpace(string(out)))
			}
		}
		os.Remove(f.Name())
		if err != nil {
			return fmt.Errorf("%s~%s: %w", c[0].Format(time.DateTime), c[1].Format(time.DateTime), err)
		}
	}
	return nil
}

func (b blockBackfill) usable() error {
	if b.dataDir == "" {
		return fmt.Errorf("OWLMON_DEMO_PROM_DATA(Prometheus 데이터 폴더)가 비어 있음")
	}
	if st, err := os.Stat(filepath.Join(b.dataDir, "wal")); err != nil || !st.IsDir() {
		return fmt.Errorf("%s 는 Prometheus 데이터 폴더가 아님 (wal 없음)", b.dataDir)
	}
	if _, err := exec.LookPath(b.promtool); err != nil {
		return fmt.Errorf("promtool 없음: %w", err)
	}
	return nil
}
