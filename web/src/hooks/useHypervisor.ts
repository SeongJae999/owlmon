import { useQuery } from '@tanstack/react-query'
import { getHypervisor, getHypervisorSummary } from '../api/hypervisor'
import { REFRESH_MS } from './useMonitoring'

// 연동 원본이 하나라도 있을 때만 true — false면 가상화 메뉴·링크·섹션을 아예 그리지 않음 (조회 실패도 false)
export function useHypervisorEnabled() {
  const { data } = useQuery({ queryKey: ['hypervisorSummary'], queryFn: getHypervisorSummary, staleTime: 5 * 60_000 })
  return (data?.sources ?? 0) > 0
}

export function useHypervisor(enabled = true) {
  return useQuery({ queryKey: ['hypervisor'], queryFn: getHypervisor, enabled, refetchInterval: REFRESH_MS })
}
