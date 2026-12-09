import { Link } from 'react-router-dom'
import type { HVVM } from '../api/hypervisor'
import { Meter } from './DeviceTable'
import { cn } from '../utils/cn'

// VM 사용률엔 알림 기준이 없음 — 막대는 늘 중립색
const NO_LIMIT = Infinity

function state(v: HVVM, nodeOnline: boolean) {
  if (!nodeOnline) return { dot: 'bg-base-500', label: '확인 불가 (노드 연결 끊김)' }
  if (v.status === 'running') return { dot: 'bg-emerald-400', label: '실행 중' }
  // 자동 시작으로 둔 VM이 꺼져 있으면 의도와 다른 상태
  if (v.onboot) return { dot: 'bg-amber-400', label: '꺼짐 (자동 시작 VM)' }
  return { dot: 'bg-base-600', label: '꺼짐' }
}

const pct = (used?: number, max?: number) => (used != null && max ? (used / max) * 100 : null)

export default function VMTable({ vms, nodeOnline }: { vms: HVVM[]; nodeOnline: boolean }) {
  if (vms.length === 0) return <p className="px-4 py-4 text-sm text-base-500">VM 없음</p>
  const rows = [...vms].sort((a, b) => a.name.localeCompare(b.name, 'ko'))
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <thead>
          <tr className="border-b border-base-800 text-left text-xs text-base-500">
            <th className="px-4 py-2 font-medium w-10"><span className="sr-only">상태</span></th>
            <th className="px-3 py-2 font-medium">이름</th>
            <th className="px-3 py-2 font-medium w-40">종류</th>
            <th className="px-3 py-2 font-medium">지표</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-base-800/70">
          {rows.map(v => {
            const s = state(v, nodeOnline)
            const on = nodeOnline && v.status === 'running' && v.stats?.running
            return (
              <tr key={v.vmid} className="h-11">
                <td className="px-4 whitespace-nowrap">
                  <span title={s.label} className={cn('inline-block h-2.5 w-2.5 rounded-full align-middle', s.dot)} />
                  <span className="sr-only">{s.label}</span>
                </td>
                <td className="px-3 max-w-0 w-[28%]">
                  {/* 에이전트가 깔린 VM은 그 서버 상세로 */}
                  {v.matched_host ? (
                    <Link to={`/detail?host=${encodeURIComponent(v.matched_host)}`} className="block truncate text-base-200 hover:underline" title={`서버 ${v.matched_host}`}>
                      {v.name}
                    </Link>
                  ) : <span className="block truncate text-base-200">{v.name}</span>}
                </td>
                <td className="px-3 text-base-400 whitespace-nowrap">
                  {v.kind === 'lxc' ? '컨테이너' : 'VM'}<span className="ml-1.5 text-xs text-base-500">#{v.vmid}</span>
                </td>
                <td className="px-3 whitespace-nowrap">
                  {on ? (
                    <span className="inline-flex items-center gap-3">
                      <Meter label="CPU" value={v.stats!.cpu * 100} warn={NO_LIMIT} crit={NO_LIMIT} />
                      <Meter label="메모리" value={pct(v.stats!.mem_used, v.stats!.mem_max)} warn={NO_LIMIT} crit={NO_LIMIT} />
                      {v.kind === 'lxc' && <Meter label="디스크" value={pct(v.stats!.disk_used, v.stats!.disk_max)} warn={NO_LIMIT} crit={NO_LIMIT} />}
                    </span>
                  ) : <span className="text-base-500">{v.status === 'running' && nodeOnline ? '—' : s.label}</span>}
                </td>
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}
