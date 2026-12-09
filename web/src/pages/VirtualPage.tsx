import { useEffect } from 'react'
import { Link, useLocation } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { Boxes } from 'lucide-react'
import PageToolbar from '../components/PageToolbar'
import Loading from '../components/Loading'
import VMTable from '../components/VMTable'
import { Meter } from '../components/DeviceTable'
import { useHypervisor } from '../hooks/useHypervisor'
import { getAlertConfig, thresholds } from '../api/alert'
import { formatBytes } from '../api/specs'
import { cn } from '../utils/cn'

// 가상화 화면 — 메뉴엔 없고 지금 상태의 서버 카드 아래 링크로만 들어옴 (연동한 곳만)
export default function VirtualPage() {
  const { data, isPending, isError } = useHypervisor()
  const { data: alertCfg } = useQuery({ queryKey: ['alertConfig'], queryFn: getAlertConfig })
  const th = thresholds(alertCfg) // 저장소는 서버 디스크와 같은 기준
  // 서버 목록의 VM 줄(#원본/노드)에서 들어오면 그 노드로 내림 — 목록이 그려진 뒤에
  const { hash } = useLocation()
  const ready = !!data
  useEffect(() => {
    if (ready && hash) document.getElementById(decodeURIComponent(hash.slice(1)))?.scrollIntoView({ block: 'start' })
  }, [ready, hash])

  if (isPending) return <Loading label="가상화 정보를 불러오는 중…" rows={6} />
  const nodes = data?.nodes ?? []
  const sources = [...new Set(nodes.map(n => n.source))].sort()

  return (
    <div className="space-y-6">
      <PageToolbar icon={Boxes} title="가상화" description="하이퍼바이저 노드와 그 위의 VM" />
      {isError && <p role="alert" className="text-sm text-amber-300">가상화 정보 조회 실패</p>}
      {!isError && nodes.length === 0 && (
        <p className="text-sm text-base-400">
          연동된 하이퍼바이저가 없습니다. Proxmox 노드에 깐 에이전트의 <code className="text-base-300">config.yaml</code>에서 <code className="text-base-300">hypervisor</code>를 켜면 여기에 나옵니다.
        </p>
      )}
      {data?.stats_error && <p role="status" className="text-sm text-amber-300">{data.stats_error} — 목록만 표시</p>}

      {sources.map(src => (
        <section key={src} className="space-y-3" aria-label={`원본 ${src}`}>
          <div className="flex items-center gap-2.5">
            <div className="w-1 h-5 bg-brand-500 rounded-full" />
            <h2 className="text-base font-bold text-base-100">{src}</h2>
            {data?.source_up[src] === false && <span className="text-xs font-semibold text-amber-300">수집 끊김 — 아래 값은 마지막 수집 기준</span>}
          </div>
          {nodes.filter(n => n.source === src).sort((a, b) => a.node.localeCompare(b.node)).map(n => {
            const vms = data!.vms.filter(v => v.source === src && v.node === n.node)
            const stores = data!.storages.filter(s => s.source === src && s.node === n.node).sort((a, b) => a.storage.localeCompare(b.storage))
            return (
              <div key={n.node} id={`${src}/${n.node}`} className="scroll-mt-20 rounded-xl border border-base-800 bg-base-900/50">
                <div className="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-2 border-b border-base-800">
                  <span className="inline-flex items-center gap-2 text-sm font-semibold text-base-100">
                    <span title={n.online ? '켜짐' : '연결 끊김'} className={cn('inline-block h-2.5 w-2.5 rounded-full', n.online ? 'bg-emerald-400' : 'bg-rose-500')} />
                    <span className="sr-only">{n.online ? '켜짐' : '연결 끊김'}</span>
                    {n.host_name ? <Link to={`/detail?host=${encodeURIComponent(n.host_name)}`} className="hover:underline">{n.node}</Link> : n.node}
                  </span>
                  <span className="text-xs text-base-500 tabular-nums">VM {vms.length}개{vms.length > 0 && ` · 실행 ${vms.filter(v => v.status === 'running').length}`}</span>
                  {!n.online && <span className="text-xs text-rose-300">노드 연결 끊김</span>}
                  {stores.map(s => (
                    <span key={s.storage} title={`${s.storage}: ${formatBytes(s.used)} / ${formatBytes(s.total)}`}>
                      <Meter label={s.storage} value={s.total ? (s.used / s.total) * 100 : null} warn={th.diskWarn} crit={th.diskCrit} wide />
                    </span>
                  ))}
                </div>
                {/* 에이전트가 없는 노드의 VM은 보고되지 않음 */}
                {vms.length === 0 && !n.host_name
                  ? <p className="px-4 py-4 text-sm text-base-500">이 노드엔 가상화 수집을 켠 에이전트가 없어 VM 목록이 없습니다</p>
                  : <VMTable vms={vms} nodeOnline={n.online} />}
              </div>
            )
          })}
        </section>
      ))}
    </div>
  )
}
