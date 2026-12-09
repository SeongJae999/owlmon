import { useEffect, useRef, useState } from 'react'
import axios from 'axios'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { Check, ChevronDown, Cpu, Loader2 } from 'lucide-react'
import { getLLMModels, setLLMModel, type LLMModel } from '../api/llm'
import { getMe } from '../api/auth'
import { cn } from '../utils/cn'

const gb = (b: number) => (b > 0 ? `${(b / 1e9).toFixed(1)}GB` : '')

/** 챗봇과 자동 로그 분석이 함께 쓰는 모델. 관리자만 바꾸고, 나머지는 현재 모델만 본다 */
export default function ModelPicker() {
  const qc = useQueryClient()
  const { data: me } = useQuery({ queryKey: ['me'], queryFn: getMe, staleTime: 5 * 60_000 })
  const { data, isError } = useQuery({ queryKey: ['llmModels'], queryFn: getLLMModels, staleTime: 60_000, retry: false })
  const [open, setOpen] = useState(false)
  const [notice, setNotice] = useState<{ ok: boolean; text: string } | null>(null)
  const button = useRef<HTMLButtonElement>(null)
  const panel = useRef<HTMLDivElement>(null)

  const change = useMutation({
    mutationFn: setLLMModel,
    onSuccess: (_, m) => {
      setNotice({ ok: true, text: `이제 챗봇과 자동 로그 분석 모두 ${m}을(를) 씁니다. 첫 응답은 모델을 올리느라 조금 늦을 수 있습니다.` })
      qc.invalidateQueries({ queryKey: ['llmModels'] })
      qc.invalidateQueries({ queryKey: ['llmStatus'] })
    },
    onError: (e: unknown) => setNotice({
      ok: false,
      text: axios.isAxiosError(e) && typeof e.response?.data === 'string' ? e.response.data : '모델을 바꾸지 못했습니다.',
    }),
  })

  useEffect(() => {
    if (!notice?.ok) return
    const t = setTimeout(() => setNotice(null), 5000)
    return () => clearTimeout(t)
  }, [notice])

  useEffect(() => {
    if (!open) return
    panel.current?.querySelector<HTMLElement>('[aria-selected="true"], button')?.focus()
    const onDown = (e: MouseEvent) => {
      if (!panel.current?.contains(e.target as Node) && !button.current?.contains(e.target as Node)) setOpen(false)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return
      e.preventDefault() // 채팅 창까지 닫히지 않게
      setOpen(false)
      button.current?.focus()
    }
    window.addEventListener('mousedown', onDown)
    document.addEventListener('keydown', onKey)
    return () => { window.removeEventListener('mousedown', onDown); document.removeEventListener('keydown', onKey) }
  }, [open])

  if (isError || !data) return null // Ollama가 아니거나 연결 안 됨

  const admin = me?.role === 'admin'
  const pick = (m: LLMModel) => {
    setOpen(false)
    if (m.name === data.current) return
    change.mutate(m.name)
  }

  return (
    <div className="relative min-w-0">
      <button
        ref={button}
        type="button"
        onClick={() => { if (!admin) return; setNotice(null); setOpen(o => !o) }}
        disabled={change.isPending}
        aria-haspopup={admin ? 'listbox' : undefined}
        aria-expanded={admin ? open : undefined}
        title={admin ? '챗봇과 자동 로그 분석에 함께 적용됩니다' : '관리자만 바꿀 수 있습니다'}
        className={cn(
          'flex items-center gap-1.5 max-w-full h-7 px-2 rounded-md text-xs text-base-300 border border-transparent',
          admin && 'hover:bg-base-800 hover:border-base-700',
          !admin && 'cursor-default',
        )}
      >
        {change.isPending
          ? <Loader2 size={13} className="animate-spin shrink-0" />
          : <Cpu size={13} className="shrink-0 text-base-500" />}
        <span className="truncate">{change.isPending ? '바꾸는 중…' : data.current}</span>
        {admin && <ChevronDown size={13} className={cn('shrink-0 text-base-500 transition-transform', open && 'rotate-180')} />}
      </button>

      {open && (
        <div ref={panel} role="listbox" aria-label="AI 모델"
          className="absolute left-0 top-full mt-1 z-10 w-64 rounded-lg border border-base-700 bg-base-900 shadow-xl py-1">
          <p className="px-3 pt-1.5 pb-2 text-[11px] text-base-500 border-b border-base-800">
            챗봇과 자동 로그 분석에 함께 적용됩니다
          </p>
          {data.models.map(m => {
            const cur = m.name === data.current
            return (
              <button key={m.name} type="button" role="option" aria-selected={cur}
                onClick={() => pick(m)}
                className={cn(
                  'w-full flex items-center gap-2 px-3 py-2 text-left border-l-2 focus-visible:outline-none',
                  cur
                    ? 'border-brand-400 bg-brand-500/15'
                    : 'border-transparent hover:bg-base-800 focus-visible:bg-base-800',
                )}
              >
                <span className="flex-1 min-w-0">
                  <span className={cn('block text-sm truncate', cur ? 'font-semibold text-base-50' : 'text-base-200')}>{m.name}</span>
                  <span className="block text-[11px] text-base-500">{[m.params, gb(m.size)].filter(Boolean).join(' · ')}</span>
                </span>
                {cur && (
                  <span className="shrink-0 flex items-center gap-1 text-[11px] font-semibold text-brand-300">
                    <Check size={13} /> 사용 중
                  </span>
                )}
              </button>
            )
          })}
        </div>
      )}

      {notice && !open && (
        <p role={notice.ok ? 'status' : 'alert'}
          className={cn('absolute left-0 top-full mt-1 z-10 w-64 px-3 py-2 rounded-lg text-xs border shadow-lg',
            notice.ok ? 'bg-base-900 border-base-700 text-base-300' : 'bg-rose-950 border-rose-500/40 text-rose-300')}
          onClick={() => setNotice(null)}
        >
          {notice.text}
        </p>
      )}

    </div>
  )
}
