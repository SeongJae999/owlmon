import { dataAge, type Tile } from '../hooks/useFleet'
import { cn } from '../utils/cn'
import { useClock } from '../hooks/useClock'

// 초로 먼저 반올림해야 '1분 60초' 같은 표시가 안 나옴
const fmt = (ms: number) => { const s = Math.round(ms / 1000); return s < 60 ? `${s}초` : `${Math.floor(s / 60)}분 ${s % 60}초` }

// 화면을 받아 온 시각이 아니라 장비에서 실제로 수집된 시각 기준 — 수집이 밀려도 '방금 갱신'으로 보이지 않게.
// 늦은 장비 수는 종류 카드에만 — 여기에도 두면 같은 숫자가 두 군데 보임
// 시계는 이 작은 표시만 매초 다시 그림 — 화면 전체 시계(15초)를 당기면 집계 전체를 매초 다시 계산함
export default function DataAge({ tiles, className }: { tiles: Tile[]; className?: string }) {
  const now = useClock(1000).getTime()
  const { oldestMs } = dataAge(tiles, now)
  if (oldestMs == null) return null
  return (
    <span className={cn('inline-flex items-center gap-2 text-xs tabular-nums text-base-400', className)}
      title="서버 중 가장 늦게 들어온 값이 몇 초 전에 들어왔는지. 네트워크 장비·웹사이트·DB는 주기가 길어 빼고, 늦으면 종류별 카드에 표시됩니다">
      수집 최대 {fmt(oldestMs)} 전
    </span>
  )
}
