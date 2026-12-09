import { useEffect, useRef, useState } from 'react'
import { Link, useLocation, useNavigationType, useSearchParams } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronRight } from 'lucide-react'
import Loading from '../components/Loading'
import DeviceTable from '../components/DeviceTable'
import ProblemList from '../components/ProblemList'
import GroupCards from '../components/GroupCards'
import StatusCounts from '../components/StatusCounts'
import DataAge from '../components/DataAge'
import { useFleet, KINDS, type Kind } from '../hooks/useFleet'
import { useHypervisorEnabled } from '../hooks/useHypervisor'
import { useClock } from '../hooks/useClock'
import { setMaintenance } from '../api/alert'
import { getMe } from '../api/auth'
import { cn } from '../utils/cn'
import { ago } from '../utils/time'

// 상황판과 같은 판정(useFleet)만 쓴다 — 화면마다 따로 세면 같은 장애가 다르게 보임
export default function OverviewPage() {
  // 종류 필터를 주소에 둠 — 상황판의 종류 카드(예: /?kind=서버)가 바로 그 종류 표로 열리게
  const [params, setParams] = useSearchParams()
  // 예전 주소(?group=)로 저장된 북마크도 열리게 읽고 ?kind=로 바꿔 둠
  const legacy = params.get('group')
  const withKind = (k: string | null) => {
    const next = new URLSearchParams(params)
    next.delete('group')
    next.delete('p')
    if (k) next.set('kind', k)
    else next.delete('kind')
    return next
  }
  useEffect(() => {
    if (legacy !== null) setParams(withKind(legacy), { replace: true })
  }, [legacy]) // eslint-disable-line react-hooks/exhaustive-deps
  const kind = params.get('kind') ?? legacy
  const filter = KINDS.find(g => g.name === kind)?.name ?? null
  // 화면 안에서 카드를 눌러 거른 이동은 스크롤하지 않음 — 메뉴·링크로 온 이동만 장비 표로 내림
  const self = useRef(false)
  const setFilter = (g: Kind | null) => { self.current = true; setParams(withKind(g), { replace: true }) }
  const qc = useQueryClient()
  // 수집 지연 표시가 재조회 주기(15초) 사이에도 흐르게
  const now = useClock(15_000)
  const fleet = useFleet()
  const hvEnabled = useHypervisorEnabled()
  const { data: me } = useQuery({ queryKey: ['me'], queryFn: getMe, staleTime: 5 * 60_000 })
  const stale = fleet.stale(now)

  // 메뉴·링크로 종류를 골라 들어오면(같은 메뉴를 다시 눌러도) 장비 표까지 내려 줌.
  // 이동마다 바뀌는 location.key로 판단, 표가 그려진 뒤(서버 목록 로딩 끝)에야 실행
  const { key, hash } = useLocation()
  // 주소만 바꾸는 이동(장비 표 검색어·페이지 입력)은 replace — 그때마다 내리면 입력 중에 화면이 튐
  const navType = useNavigationType()
  // 바깥에서 온 이동(뒤로 가기·장비 찾기 '모두 보기')이면 장비 표를 다시 마운트해 주소의 검색어를 다시 읽게 — 표 안 입력(replace)으로는 다시 마운트하지 않음
  const [navKey, setNavKey] = useState(key)
  if (navType !== 'REPLACE' && navKey !== key) setNavKey(key)
  const ready = !fleet.loading && fleet.tiles.length > 0
  useEffect(() => {
    if (self.current) { self.current = false; return }
    if ((!kind && hash !== '#hosts') || !ready || navType === 'REPLACE') return
    // 본문이 부드러운 스크롤이라 이어지는 렌더에 묻혀 멈춤 — 바로 이동. 위쪽 처리할 문제가 늦게 채워지면 표가 밀려 한 번 더
    const go = () => document.getElementById('hosts')?.scrollIntoView({ block: 'start', behavior: 'instant' })
    go()
    const t = setTimeout(go, 600)
    return () => clearTimeout(t)
  }, [key, ready]) // eslint-disable-line react-hooks/exhaustive-deps

  const onToggleMaintenance = async (host: string, enabled: boolean) => {
    try {
      await setMaintenance(host, enabled)
    } finally {
      qc.invalidateQueries({ queryKey: ['maintenanceHosts'] })
      qc.invalidateQueries({ queryKey: ['alertStatus'] })
    }
  }

  if (fleet.loading) {
    return <Loading label="장비 정보를 불러오는 중…" rows={6} />
  }

  return (
    // 넓은 화면에선 상태 숫자와 종류 필터를 왼쪽에 고정 — 장비 표로 내려가도 전체 상황이 보이고 종류를 바로 바꿈
    <div className="lg:grid lg:grid-cols-[16rem_minmax(0,1fr)] lg:gap-4 lg:items-start">
      <aside aria-label="지금 상태 요약" className="mb-6 space-y-3 lg:mb-0 lg:sticky lg:top-4 lg:max-h-[calc(100dvh-7rem)] lg:overflow-y-auto">
        <div className="space-y-2 rounded-xl border border-base-800 bg-base-900/50 px-4 py-3">
          <div className="text-xs font-semibold text-base-400">지금 상태</div>
          <StatusCounts crit={fleet.crit} warn={fleet.warn} handling={fleet.handling} loading={fleet.pending} unknown={stale} className="flex-wrap" />
          <DataAge tiles={fleet.tiles} />
        </div>
        <button type="button" onClick={() => setFilter(null)} aria-pressed={!filter}
          className={cn('flex w-full items-center justify-between rounded-xl border bg-base-900/50 px-4 py-2 text-sm font-semibold text-base-300 hover:border-base-700',
            !filter ? 'border-brand-500/70 ring-1 ring-brand-500/40' : 'border-base-800')}>
          전체 <span className="tabular-nums text-base-500">{fleet.tiles.length}</span>
        </button>
        <GroupCards tiles={fleet.tiles} kindFailed={fleet.kindFailed} kindPending={fleet.kindPending} selected={filter} onSelect={setFilter}
          now={now.getTime()} className="lg:grid-cols-1"
          below={hvEnabled ? { 서버: (
            <Link to="/virtual" className="inline-flex items-center gap-1 px-1 text-xs text-brand-300 hover:underline">
              가상화 보기 <ChevronRight size={12} />
            </Link>
          ) } : undefined} />
      </aside>
    <div className="space-y-6 min-w-0">

      {stale && (
        <p role="status" className="text-sm text-base-300">
          <span className="mr-2 inline-block h-2 w-2 rounded-full bg-amber-400 align-middle" />
          {fleet.failed.length > 0 ? `데이터 갱신 중단 — ${fleet.failed.join('·')} 조회 실패` : '데이터 갱신 지연'}
          {fleet.oldestUpdate > 0 && <span className="text-base-500"> (마지막 갱신 {ago(new Date(fleet.oldestUpdate).toISOString(), now)})</span>}
        </p>
      )}

      {/* 장애가 몰리면 처리할 문제가 화면의 대부분을 쓰고 장비 표는 아래로 밀림 — 원인 장비가 작은 창 밖에 숨지 않게 */}
      <ProblemList
        open={fleet.open}
        impactOf={fleet.impactOf} rowAckKeys={fleet.rowAckKeys} failed={fleet.failed} stale={stale} pending={fleet.pending} now={now}
        canAck={!!me && me.role !== 'viewer'} id="problems" className="min-w-0 max-h-[60vh]"
      />

      <section className="space-y-3" aria-label="전체 장비">
        {/* 종류별 화면은 메뉴에 없음 — 등록·포트 상세 같은 그 종류만의 화면은 여기서 들어감 (장비가 0대여도) */}
        {filter && filter !== '서버' && (
          <Link to={KINDS.find(g => g.name === filter)!.to} className="inline-flex items-center gap-1 text-sm text-brand-300 hover:underline">
            {filter} 화면 열기 (등록·상세) <ChevronRight size={14} />
          </Link>
        )}
        <DeviceTable
          key={navKey}
          tiles={fleet.tiles} filter={filter} kindFailed={fleet.kindFailed} kindPending={fleet.kindPending}
          canMaint={me?.role === 'admin'} onToggleMaintenance={onToggleMaintenance}
        />
      </section>
    </div>
    </div>
  )
}
