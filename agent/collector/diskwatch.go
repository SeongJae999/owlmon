package collector

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/process"
)

// 서버 알림은 "디스크가 찼다"만 알고 무엇이 채우는지 몰라 관제사가 손쓸 수 없었다.
// 디스크가 빠르게 찰 때만 그 순간 쓰기가 많은 프로세스를 재서 로그 한 줄로 보낸다 (평소엔 사용률만 읽음).
const (
	diskWatchEvery   = time.Minute
	diskWatchSamples = 10  // 10분 전 사용률과 비교
	diskWatchRise    = 1.0 // %p — 10분 +1%p(시간당 약 +6%p)면 서버 급증 알림(+5%p/1h)보다 먼저 남는다
	diskWatchMeasure = 5 * time.Second
	topWriters       = 3

	// 디스크가 거의 찼을 때 "무엇이 차지하나"에 답할 수 있게 큰 폴더를 잰다. 디스크를 많이 읽으므로 드물게, 짧게
	diskTopAt    = 90.0
	diskTopEvery = 6 * time.Hour
	diskTopLimit = 10 * time.Second
	diskTopN     = 10
)

// StartDiskWatch는 디스크 급증 감시를 시작합니다. report는 서버로 보낼 로그 한 줄과 종류(disk-watch|disk-top)를 받습니다.
func StartDiskWatch(ctx context.Context, report func(kind, line string)) {
	go func() {
		w := diskRise{hist: map[string][]float64{}}
		scanned := map[string]time.Time{}
		t := time.NewTicker(diskWatchEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			_ = forEachDisk(func(p disk.PartitionStat, u *disk.UsageStat) {
				if u.UsedPercent >= diskTopAt && time.Since(scanned[p.Mountpoint]) >= diskTopEvery {
					scanned[p.Mountpoint] = time.Now()
					report("disk-top", describeTop(p.Mountpoint, u.UsedPercent, topDirs(ctx, p.Mountpoint, diskTopLimit)))
				}
				from, ok := w.observe(p.Mountpoint, u.UsedPercent)
				if !ok {
					return
				}
				ws, note := topDiskWriters(ctx, diskWatchMeasure)
				report("disk-watch", describeRise(p.Mountpoint, from, u.UsedPercent, ws, note))
			})
		}
	}()
}

// diskRise는 마운트별 최근 사용률을 기억해 diskWatchSamples분 사이 diskWatchRise 이상 오르면 알린다.
type diskRise struct{ hist map[string][]float64 }

func (d diskRise) observe(mount string, pct float64) (from float64, rose bool) {
	h := append(d.hist[mount], pct)
	if len(h) > diskWatchSamples+1 {
		h = h[1:]
	}
	d.hist[mount] = h
	if len(h) == diskWatchSamples+1 && pct-h[0] >= diskWatchRise {
		d.hist[mount] = h[len(h)-1:] // 같은 증가를 매분 다시 보내지 않게 기준을 지금으로 옮김
		return h[0], true
	}
	return 0, false
}

type diskWriter struct {
	label       string // "unzip(pid 1234, will, /home/will/dev)" 또는 "mysql.service"
	bytesPerSec float64
}

// topDiskWriters는 d 동안 디스크에 가장 많이 쓴 프로세스를 잰다.
// 에이전트는 전용 계정으로 돌아 다른 계정 프로세스의 쓰기량(/proc/PID/io, 소유자만 읽기)을 못 읽는다.
// 절반 넘게 못 읽으면 누구나 읽을 수 있는 cgroup io.stat으로 서비스·컨테이너·사용자 세션 단위를 대신 보여 준다.
func topDiskWriters(ctx context.Context, d time.Duration) (ws []diskWriter, note string) {
	first, total := writeBytes(ctx)
	root, file := cgroupRoot, "io.stat"
	cgFirst := cgroupWriteBytes(root, file)
	if len(cgFirst) == 0 { // cgroup v1(CentOS 7·8 등)은 blkio 아래에 같은 값을 둔다
		root, file = filepath.Join(cgroupRoot, "blkio"), "blkio.throttle.io_service_bytes"
		cgFirst = cgroupWriteBytes(root, file)
	}
	select {
	case <-ctx.Done():
		return nil, ""
	case <-time.After(d):
	}
	if len(first) >= total/2 {
		second, _ := writeBytes(ctx)
		for pid, b := range second {
			if a, ok := first[pid]; ok && b > a {
				ws = append(ws, diskWriter{label: processLabel(ctx, pid), bytesPerSec: float64(b-a) / d.Seconds()})
			}
		}
		return top(ws), ""
	}
	if len(cgFirst) == 0 {
		return nil, fmt.Sprintf("프로세스 %d개 중 %d개만 확인 (다른 계정 프로세스를 읽을 수 없고 cgroup 쓰기 통계도 없음)", total, len(first))
	}
	for path, b := range cgroupWriteBytes(root, file) {
		if a, ok := cgFirst[path]; ok && b > a {
			ws = append(ws, diskWriter{label: cgroupLabel(root, path), bytesPerSec: float64(b-a) / d.Seconds()})
		}
	}
	return top(ws), ""
}

func top(ws []diskWriter) []diskWriter {
	sort.Slice(ws, func(i, j int) bool { return ws[i].bytesPerSec > ws[j].bytesPerSec })
	if len(ws) > topWriters {
		ws = ws[:topWriters]
	}
	return ws
}

func processLabel(ctx context.Context, pid int32) string {
	p := &process.Process{Pid: pid}
	name, _ := p.NameWithContext(ctx)
	l := fmt.Sprintf("%s(pid %d", name, pid)
	if u, _ := p.UsernameWithContext(ctx); u != "" {
		l += ", " + u
	}
	if cwd, _ := p.CwdWithContext(ctx); cwd != "" {
		l += ", " + cwd
	}
	return l + ")"
}

func writeBytes(ctx context.Context) (map[int32]uint64, int) {
	ps, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, 0
	}
	m := make(map[int32]uint64, len(ps))
	for _, p := range ps {
		if io, err := p.IOCountersWithContext(ctx); err == nil {
			m[p.Pid] = io.WriteBytes
		}
	}
	return m, len(ps)
}

const cgroupRoot = "/sys/fs/cgroup"

// cgroupWriteBytes는 cgroup별 누적 쓰기 바이트를 읽는다. 최상위(system.slice 등) 아래에 io.stat이 있으면
// 그 하위(서비스·컨테이너)를, 없으면(user.slice는 사용자별로 안 나뉨) 최상위 자체를 쓴다. 키는 root 기준 경로.
// v2 io.stat("8:0 rbytes=1 wbytes=2 ...")과 v1 blkio("8:0 Write 2") 둘 다 장치별 줄을 더한다.
func cgroupWriteBytes(root, file string) map[string]uint64 {
	m := map[string]uint64{}
	tops, _ := filepath.Glob(filepath.Join(root, "*", file))
	for _, t := range tops {
		files, _ := filepath.Glob(filepath.Join(filepath.Dir(t), "*", file))
		if len(files) == 0 {
			files = []string{t}
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var sum uint64
			fields := strings.Fields(string(data))
			for i, field := range fields {
				v, ok := strings.CutPrefix(field, "wbytes=")
				if !ok && i > 0 && fields[i-1] == "Write" {
					v, ok = field, true
				}
				if ok {
					n, _ := strconv.ParseUint(v, 10, 64)
					sum += n
				}
			}
			rel, _ := filepath.Rel(root, filepath.Dir(f))
			m[rel] = sum
		}
	}
	return m
}

// cgroupLabel은 cgroup 경로를 관제사가 알아볼 이름으로 바꾼다.
func cgroupLabel(root, path string) string {
	base := filepath.Base(path)
	if id, ok := strings.CutPrefix(strings.TrimSuffix(base, ".scope"), "docker-"); ok || filepath.Base(filepath.Dir(path)) == "docker" {
		if !ok {
			id = base
		}
		return "Docker 컨테이너 " + id[:min(12, len(id))]
	}
	if path != "user.slice" {
		return base
	}
	var names []string
	dirs, _ := filepath.Glob(filepath.Join(root, "user.slice", "user-*.slice"))
	for _, d := range dirs {
		uid := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(d), "user-"), ".slice")
		if u, err := user.LookupId(uid); err == nil {
			uid = u.Username
		}
		names = append(names, uid)
	}
	if len(names) == 0 { // v1 blkio는 사용자별로 안 나뉜다
		return "사용자 로그인 세션"
	}
	return "사용자 로그인 세션(" + strings.Join(names, ", ") + ")"
}

func describeRise(mount string, from, to float64, ws []diskWriter, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "디스크 %s 사용률이 %d분 사이 %.1f%% → %.1f%% (+%.1f%%p) 급증. 쓰기 상위: ",
		mount, diskWatchSamples, from, to, to-from)
	if len(ws) == 0 {
		b.WriteString("없음")
	}
	for i, w := range ws {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s %.1fMB/s", w.label, w.bytesPerSec/1e6)
	}
	if note != "" {
		b.WriteString(" — " + note)
	}
	return b.String()
}

type dirSize struct {
	path    string
	bytes   uint64
	partial bool // 권한이 없거나 시간이 모자라 일부만 잼
}

type dirScan struct {
	dirs       []dirSize
	unreadable int  // 권한 없어 못 읽은 폴더 수
	timedOut   bool // limit 안에 다 못 잼
}

// topDirs는 mount 바로 아래 폴더별 크기를 limit 안에서 잰다. 다른 마운트(/proc, /home 등)로는 넘어가지 않는다.
// 에이전트 전용 계정 권한 그대로 읽으므로 다른 계정 폴더는 못 읽고 unreadable로 센다.
func topDirs(ctx context.Context, mount string, limit time.Duration) dirScan {
	var res dirScan
	mounts := map[string]bool{}
	if ps, err := disk.Partitions(true); err == nil {
		for _, p := range ps {
			if p.Mountpoint != mount {
				mounts[p.Mountpoint] = true
			}
		}
	}
	entries, err := os.ReadDir(mount)
	if err != nil {
		res.unreadable++
		return res
	}
	deadline := time.Now().Add(limit)
	for _, e := range entries {
		full := filepath.Join(mount, e.Name())
		if !e.IsDir() || mounts[full] {
			continue
		}
		d := dirSize{path: full}
		_ = filepath.WalkDir(full, func(path string, de fs.DirEntry, err error) error {
			if err != nil {
				if de != nil && de.IsDir() || path == full {
					res.unreadable++
					d.partial = true
				}
				return nil
			}
			if ctx.Err() != nil || time.Now().After(deadline) {
				res.timedOut, d.partial = true, true
				return filepath.SkipAll
			}
			if de.IsDir() && path != full && mounts[path] {
				return filepath.SkipDir
			}
			if de.Type().IsRegular() {
				if info, err := de.Info(); err == nil {
					d.bytes += uint64(info.Size())
				}
			}
			return nil
		})
		res.dirs = append(res.dirs, d)
		if res.timedOut {
			break
		}
	}
	sort.Slice(res.dirs, func(i, j int) bool { return res.dirs[i].bytes > res.dirs[j].bytes })
	if len(res.dirs) > diskTopN {
		res.dirs = res.dirs[:diskTopN]
	}
	return res
}

func humanBytes(b uint64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1fGB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0fMB", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%.0fKB", float64(b)/(1<<10))
}

func describeTop(mount string, pct float64, s dirScan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "디스크 %s 사용률 %.1f%% 큰 폴더: ", mount, pct)
	if len(s.dirs) == 0 {
		b.WriteString("없음")
	}
	for i, d := range s.dirs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.path + " " + humanBytes(d.bytes))
		if d.partial {
			b.WriteString("(일부)")
		}
	}
	var notes []string
	if s.unreadable > 0 {
		notes = append(notes, fmt.Sprintf("권한이 없어 못 읽은 폴더 %d개", s.unreadable))
	}
	if s.timedOut {
		notes = append(notes, fmt.Sprintf("%.0f초 안에 다 못 잼", diskTopLimit.Seconds()))
	}
	if len(notes) > 0 {
		b.WriteString(" — " + strings.Join(notes, ", "))
	}
	return b.String()
}
