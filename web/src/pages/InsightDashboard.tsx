import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { getLLMStatus } from '../api/llm'
import { Sparkles, RefreshCw, AlertTriangle, Filter, ChevronDown, ChevronRight, FileText, Tag } from 'lucide-react'
import { Link } from 'react-router-dom'
import {
  listInsights,
  getInsightStatus,
  type Severity,
  type Category,
  type Insight,
} from '../api/insights'
import { cn } from '../utils/cn'
import { getLogById, type LogRecord } from '../api/logs'
import AnnotateModal from '../components/AnnotateModal'
import PageToolbar from '../components/PageToolbar'
import { TONES } from '../utils/severity'

// 앱 공통 3톤(rose/amber/slate)에 맞춤 — high는 별도 색 대신 rose + 라벨로 구분
const tone = (t: keyof typeof TONES, label: string) => ({ bg: `${TONES[t].bg} ${TONES[t].border}`, text: TONES[t].text, label })
const SEVERITY_STYLE: Record<Severity, { bg: string; text: string; label: string }> = {
  // 챗봇(chat_facts.go chatSeverityLabel)과 같은 표기 — AI 분석은 4단계라 알림(위험/주의)보다 한 단계 많음
  critical: tone('rose', '긴급'),
  high:     tone('rose', '위험'),
  medium:   tone('amber', '주의'),
  low:      tone('slate', '정보'),
}

const CATEGORY_LABEL: Record<Category, string> = {
  auth: '인증',
  network: '네트워크',
  disk: '디스크',
  db: 'DB',
  app: '앱',
  security: '보안',
  other: '기타',
}

function formatTime(iso: string): string {
  const d = new Date(iso)
  return d.toLocaleString('ko-KR', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })
}

interface InsightGroup {
  latest: Insight
  hosts: string[]
  count: number
  firstAt: string
}

// 같은 원인(incident_key) 또는 같은 호스트·패턴의 반복 분석은 최신 카드 1장으로 — 매일 재분석돼도 목록이 쌓이지 않게
function groupInsights(items: Insight[]): InsightGroup[] {
  const groups = new Map<string, InsightGroup>()
  for (const ins of items) {
    const key = ins.incident_key || `${ins.host_name ?? ''}|${ins.template_hash}`
    const g = groups.get(key)
    if (!g) {
      groups.set(key, { latest: ins, hosts: ins.host_name ? [ins.host_name] : [], count: 1, firstAt: ins.created_at })
      continue
    }
    g.count++
    g.firstAt = ins.created_at // API가 최신순이라 뒤에 올수록 과거
    if (ins.host_name && !g.hosts.includes(ins.host_name)) g.hosts.push(ins.host_name)
  }
  return [...groups.values()]
}

export default function InsightDashboard() {
  const [severity, setSeverity] = useState<Severity | ''>('')
  const [hostFilter, setHostFilter] = useState('')
  const [expanded, setExpanded] = useState<Set<number>>(new Set())
  // 운영자가 남긴 원인·조치는 같은 패턴의 다음 분석에 사례로 들어간다
  const [annotLog, setAnnotLog] = useState<LogRecord | null>(null)
  const [annotErr, setAnnotErr] = useState<{ id: number; msg: string } | null>(null)
  const openAnnotate = async (ins: Insight) => {
    setAnnotErr(null)
    try {
      setAnnotLog(await getLogById(ins.sample_log_ids[0]))
    } catch {
      setAnnotErr({ id: ins.id, msg: '근거 로그가 보존 기간(30일)이 지나 삭제되어 기록을 남길 수 없습니다.' })
    }
  }

  const { data: llmStatus } = useQuery({ queryKey: ['llmStatus'], queryFn: getLLMStatus, staleTime: 60_000 })
  const model = llmStatus?.provider?.replace(/^ollama:/, '')

  const { data: status } = useQuery({
    queryKey: ['insightStatus'],
    queryFn: getInsightStatus,
    refetchInterval: 60_000,
  })

  const { data: listResult, isLoading, isError, refetch, isFetching } = useQuery({
    queryKey: ['insightList', severity, hostFilter],
    queryFn: () =>
      listInsights({
        severity: severity || undefined,
        host: hostFilter || undefined,
        limit: 100,
      }),
    refetchInterval: 60_000,
    enabled: status?.enabled !== false,
  })

  const toggleExpand = (id: number) => {
    setExpanded(prev => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  const groups = groupInsights(listResult?.items ?? [])

  return (
    <div className="space-y-6">
      <PageToolbar icon={Sparkles} title="AI 분석 결과" description="5분마다 오류·경고 로그를 AI가 읽고 원인과 조치를 정리합니다">
        {model && (
          <span title="모델은 OWL AI 창 위쪽에서 바꿉니다 (챗봇과 함께 적용)" className="text-xs text-base-400 self-center">
            분석 모델: {model}
          </span>
        )}
        <Link to="/logs" className="flex items-center gap-2 px-4 py-2 rounded-lg border border-base-700 text-sm font-semibold text-base-300 hover:bg-base-800">
          <FileText size={16} /> 로그 검색
        </Link>
        <button
          onClick={() => refetch()}
          disabled={isFetching}
          className="flex items-center gap-2 px-4 py-2 rounded-lg bg-base-800 hover:bg-base-700 text-base-300 text-sm font-semibold transition-colors disabled:opacity-50"
        >
          <RefreshCw size={16} className={isFetching ? 'animate-spin' : ''} />
          새로고침
        </button>
      </PageToolbar>

      {/* Status banner — 비활성 시만 표시 */}
      {status && !status.enabled && (
        <div className="rounded-xl bg-amber-500/10 border border-amber-500/30 p-4 flex items-start gap-3">
          <AlertTriangle size={20} className="text-amber-400 mt-0.5 shrink-0" />
          <div>
            <p className="text-sm font-semibold text-amber-300">AI 분석 기능이 비활성화되어 있습니다</p>
            <p className="text-xs text-amber-200/80 mt-1 leading-relaxed">
              관리자(설치 업체)에게 AI 분석 기능 활성화를 요청하세요.
            </p>
          </div>
        </div>
      )}

      {/* 장애 배너 — LLM 호출이 실패 중이면 옛 결과만 보이는 상태임을 알림 */}
      {status?.failing && (
        <div role="alert" className="rounded-xl bg-rose-500/10 border border-rose-500/30 p-4 flex items-start gap-3">
          <AlertTriangle size={20} className="text-rose-400 mt-0.5 shrink-0" />
          <div>
            <p className="text-sm font-semibold text-rose-300">AI 분석 서버에 연결하지 못하고 있습니다</p>
            <p className="text-xs text-rose-200/80 mt-1 leading-relaxed">
              새 로그가 분석되지 않고 있으며, 아래 목록은 이전 결과입니다.
              {' '}마지막 성공: {status.last_success_at ? formatTime(status.last_success_at) : '서버 재시작 이후 없음'}
              {' '}· 관리자에게 AI 분석 서버 상태 확인을 요청하세요.
            </p>
          </div>
        </div>
      )}

      {/* Filters */}
      <div className="flex flex-wrap items-center gap-3 p-4 rounded-xl bg-base-900 border border-base-800">
        <Filter size={16} className="text-base-500" />
        <select
          value={severity}
          onChange={e => setSeverity(e.target.value as Severity | '')}
          className="px-3 py-2 rounded-lg bg-base-800 border border-base-700 text-base-200 text-sm focus:outline-none focus:ring-2 focus:ring-brand-500"
        >
          <option value="">전체 심각도</option>
          <option value="critical">긴급</option>
          <option value="high">위험</option>
          <option value="medium">주의</option>
          <option value="low">정보</option>
        </select>
        <input
          type="text"
          placeholder="호스트명 필터"
          value={hostFilter}
          onChange={e => setHostFilter(e.target.value)}
          className="px-3 py-2 rounded-lg bg-base-800 border border-base-700 text-base-200 text-sm placeholder-base-500 focus:outline-none focus:ring-2 focus:ring-brand-500 flex-1 min-w-[200px]"
        />
        <span className="text-xs text-base-500 font-medium">총 {groups.length}건</span>
      </div>

      {/* List */}
      {isLoading ? (
        <div className="text-center py-12 text-base-500">로딩 중...</div>
      ) : isError ? (
        <div role="alert" className="text-center py-12 rounded-xl bg-base-900 border border-rose-500/30 text-rose-300 text-sm">
          인사이트 목록을 불러오지 못했습니다. 잠시 후 새로고침하세요.
        </div>
      ) : groups.length === 0 ? (
        <div className="text-center py-16 rounded-xl bg-base-900 border border-base-800">
          <Sparkles size={32} className="mx-auto text-base-700 mb-3" />
          <p className="text-base-400">분석된 인사이트가 없습니다</p>
          <p className="text-xs text-base-500 mt-1">
            워커가 5분마다 동작합니다. 새 이상 로그가 발생하면 여기 표시됩니다.
          </p>
        </div>
      ) : (
        <div className="space-y-3">
          {groups.map(({ latest: ins, hosts, count, firstAt }) => {
            const style = SEVERITY_STYLE[ins.severity]
            const isOpen = expanded.has(ins.id)
            return (
              <div
                key={ins.id}
                className={cn(
                  'rounded-xl border transition-colors',
                  style.bg
                )}
              >
                <button
                  onClick={() => toggleExpand(ins.id)}
                  className="w-full p-4 text-left flex items-start justify-between gap-4 hover:bg-base-900/30 transition-colors rounded-xl"
                >
                  <div className="flex-1 min-w-0">
                    <div className="flex flex-wrap items-center gap-2 mb-2">
                      <span
                        className={cn(
                          'px-2 py-0.5 rounded text-xs font-bold border',
                          style.text,
                          style.bg
                        )}
                      >
                        {style.label}
                      </span>
                      <span className="px-2 py-0.5 rounded text-xs font-medium bg-base-800 text-base-400">
                        {CATEGORY_LABEL[ins.category] ?? ins.category}
                      </span>
                      {hosts.length > 0 && (
                        <span className="text-xs text-base-400 font-semibold">
                          {hosts.length > 1 ? `서버 ${hosts.length}대 · ${hosts.join(', ')}` : hosts[0]}
                        </span>
                      )}
                      {count > 1 && (
                        <span className="text-xs text-base-500">
                          {count}회 분석 · 처음 {formatTime(firstAt)}
                        </span>
                      )}
                      {ins.needs_human && (
                        <span className="px-2 py-0.5 rounded text-xs font-bold bg-rose-500/20 text-rose-300">
                          확인 필요
                        </span>
                      )}
                    </div>
                    <p className="text-sm font-semibold text-base-100">{ins.summary_ko}</p>
                  </div>
                  <div className="flex items-center gap-2 shrink-0">
                    <span className="text-xs text-base-500 font-medium">
                      {formatTime(ins.created_at)}
                    </span>
                    {isOpen ? (
                      <ChevronDown size={16} className="text-base-500" />
                    ) : (
                      <ChevronRight size={16} className="text-base-500" />
                    )}
                  </div>
                </button>

                {isOpen && (
                  <div className="px-4 pb-4 pt-1 border-t border-base-700/40 space-y-3 text-sm">
                    {ins.root_cause_ko && (
                      <div>
                        <p className="text-xs font-semibold text-base-500 mb-1 mt-3">추정 원인</p>
                        <p className="text-base-200 leading-relaxed">{ins.root_cause_ko}</p>
                      </div>
                    )}
                    {ins.action_ko && (
                      <div>
                        <p className="text-xs font-semibold text-base-500 mb-1">권장 조치</p>
                        <p className="text-base-200 leading-relaxed whitespace-pre-wrap">
                          {ins.action_ko}
                        </p>
                      </div>
                    )}
                    {/* 모델·지연·템플릿은 운영자에겐 노이즈 — 마우스를 올리면 보이게 */}
                    <div
                      className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-base-500 pt-2 border-t border-base-700/30"
                      title={`모델: ${ins.model_name}${ins.latency_ms ? ` · 지연: ${ins.latency_ms}ms` : ''} · 템플릿: ${ins.template_hash.slice(0, 8)}`}
                    >
                      {ins.sample_log_ids?.length > 0 && (
                        <span>근거 로그 {ins.sample_log_ids.length}건</span>
                      )}
                    </div>
                    {ins.sample_log_ids?.length > 0 && (
                      <div className="flex flex-wrap items-center gap-3">
                        <button
                          type="button"
                          onClick={() => openAnnotate(ins)}
                          className="inline-flex items-center gap-1.5 px-3 py-1.5 rounded-lg border border-base-700 text-xs font-semibold text-base-300 hover:bg-base-800"
                        >
                          <Tag size={12} aria-hidden="true" />
                          실제 원인·조치 남기기
                        </button>
                        <span className="text-xs text-base-500">남긴 내용은 같은 문제가 다시 생길 때 AI 분석에 반영됩니다</span>
                        {annotErr?.id === ins.id && (
                          <span role="alert" className="text-xs text-amber-300">{annotErr.msg}</span>
                        )}
                      </div>
                    )}
                  </div>
                )}
              </div>
            )
          })}
        </div>
      )}
      {annotLog && <AnnotateModal log={annotLog} onClose={() => setAnnotLog(null)} />}
    </div>
  )
}
