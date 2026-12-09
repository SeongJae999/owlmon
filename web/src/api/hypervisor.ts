import axios from 'axios'

// 하이퍼바이저(Proxmox) 노드 에이전트가 보고한 노드·VM — 연동한 곳만 데이터가 있음
export interface HVNode {
  source: string // 클러스터 이름 (단독 노드면 노드 이름)
  node: string
  host_name: string // 이 노드에 깔린 에이전트 서버 이름 (없으면 빈 값)
  online: boolean
  last_seen: string
}

export interface HVVMStats {
  running: boolean
  cpu: number // 0~1
  mem_used: number
  mem_max: number
  disk_used?: number // 컨테이너만
  disk_max?: number
  uptime_sec: number
}

export interface HVVM {
  source: string
  vmid: string
  name: string
  kind: 'qemu' | 'lxc'
  node: string
  status: string // running / stopped / ...
  onboot: boolean
  matched_host?: string // MAC으로 묶인 에이전트 서버
  stats?: HVVMStats
}

export interface HVStorage {
  source: string
  node: string
  storage: string
  used: number
  total: number
}

export interface HVList {
  nodes: HVNode[]
  vms: HVVM[]
  storages: HVStorage[]
  source_up: Record<string, boolean>
  stats_error?: string
}

export async function getHypervisorSummary(): Promise<{ sources: number }> {
  return (await axios.get('/api/hypervisor/summary')).data
}

export async function getHypervisor(): Promise<HVList> {
  return (await axios.get('/api/hypervisor')).data
}
