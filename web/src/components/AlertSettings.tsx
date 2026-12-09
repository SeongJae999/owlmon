import React, { useState, useEffect } from 'react'
import { getAlertConfig, normalizeChannels, setAlertConfig, type AlertConfig } from '../api/alert'
import NotifyChannels from './NotifyChannels'
import { errorText } from '../api/users'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { Mail, Bell, AlertTriangle, Plus, X, Save, CheckCircle2, RefreshCcw } from 'lucide-react'
import { Link } from 'react-router-dom'
import { getMe } from '../api/auth'
import { cn } from '../utils/cn'
import Loading from './Loading'
import EmailStatusBanner from './EmailStatusBanner'

interface Props {
  onSave?: () => void
}

export default function AlertSettings({ onSave }: Props) {
  const { data: me } = useQuery({ queryKey: ['me'], queryFn: getMe, staleTime: 5 * 60_000 })
  const queryClient = useQueryClient()
  const [recipientInput, setRecipientInput] = useState('')
  const [localCfg, setLocalCfg] = useState<AlertConfig | null>(null)

  const { data: cfg, isLoading, error: loadError } = useQuery({
    queryKey: ['alertConfig'],
    queryFn: getAlertConfig,
  })

  // Sync local config when data is loaded
  React.useEffect(() => {
    if (cfg) setLocalCfg({ ...cfg, channels: normalizeChannels(cfg.channels) })
  }, [cfg])

  const mutation = useMutation({
    mutationFn: setAlertConfig,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['alertConfig'] })
      queryClient.invalidateQueries({ queryKey: ['email-status'] })
      if (onSave) onSave()
    }
  })

  // 저장 성공 메시지 3초 후 자동 사라짐
  const [showSuccess, setShowSuccess] = useState(false)
  useEffect(() => {
    if (mutation.isSuccess) {
      setShowSuccess(true)
      const t = setTimeout(() => setShowSuccess(false), 3000)
      return () => clearTimeout(t)
    }
  }, [mutation.isSuccess])

  if (isLoading && !localCfg) return (
    <Loading label="알림 설정을 불러오는 중..." />
  )

  if (loadError) return (
    <div className="bg-rose-500/10 border border-rose-500/20 rounded-xl p-6 text-center text-rose-300">
      <AlertTriangle size={32} className="mx-auto mb-3 opacity-50" />
      <p className="font-bold">설정을 불러오지 못했습니다.</p>
    </div>
  )

  if (!localCfg) return null

  const addRecipient = () => {
    const email = recipientInput.trim()
    if (!email) return
    if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) return
    if (!localCfg.recipients.includes(email)) {
      setLocalCfg({ ...localCfg, recipients: [...localCfg.recipients, email] })
    }
    setRecipientInput('')
  }

  const removeRecipient = (email: string) => {
    setLocalCfg({ ...localCfg, recipients: localCfg.recipients.filter(r => r !== email) })
  }

  const handleSave = () => {
    mutation.mutate(localCfg)
  }

  return (
    <div className="max-w-3xl space-y-6">
      {/* 관제 화면 맨 위를 차지하던 안내 — 알림 경로를 고칠 수 있는 이 화면에만 */}
      {me?.role === 'admin' && <EmailStatusBanner />}
      {/* 관리 화면은 메뉴에 없음 — 설정 첫 줄에서 모두 들어감. 조회 계정도 알림 기록 화면 링크로 여기 올 수 있으니 관리자에게만 */}
      {me?.role === 'admin' && <nav aria-label="관리 화면" className="flex flex-wrap gap-2">
        {[
          { to: '/agents', label: '서버 추가' },
          { to: '/assets', label: '장비 목록' },
          { to: '/topology', label: '구성도 편집 · 엑셀로 장비 한 번에 등록' },
          { to: '/rules', label: '로그 감지 규칙' },
          ...(me?.multi_user ? [{ to: '/users', label: '사용자 관리' }] : []),
          { to: '/audit', label: '사용 기록' },
        ].map(l => (
          <Link key={l.to} to={l.to} className="px-3 py-1.5 rounded-lg border border-base-700 bg-base-900 text-sm font-semibold text-base-200 hover:bg-base-800">
            {l.label}
          </Link>
        ))}
      </nav>}
      <div className="bg-base-900 rounded-xl border border-base-800 shadow-sm overflow-hidden">
        {/* Header */}
        <div className="p-6 border-b border-base-800 bg-base-800/30 flex items-center justify-between">
          <div className="flex items-center gap-3">
            <div className="p-2 bg-brand-600 text-white rounded-lg shadow-sm">
              <Bell size={20} />
            </div>
            <div>
              <h3 className="font-bold text-base-100">알림 정책 설정</h3>
              <p className="text-xs text-base-500 font-medium">장애 발생 시 알림 방식 및 임계값 관리</p>
            </div>
          </div>

          <label className="flex items-center gap-2 cursor-pointer group">
            <div className="relative inline-flex items-center cursor-pointer">
              <input
                type="checkbox"
                className="sr-only peer"
                checked={localCfg.enabled}
                onChange={e => setLocalCfg({ ...localCfg, enabled: e.target.checked })}
                aria-label="알림 발송 활성화"
              />
              <div className="w-11 h-6 bg-base-700 peer-focus:outline-none peer-focus:ring-2 peer-focus:ring-brand-500/30 rounded-full peer peer-checked:after:translate-x-full peer-checked:after:border-white after:content-[''] after:absolute after:top-[2px] after:left-[2px] after:bg-base-900 after:border-gray-300 after:border after:rounded-full after:h-5 after:w-5 after:transition peer-checked:bg-brand-600"></div>
            </div>
            <span className={cn(
              "text-xs font-bold ",
              localCfg.enabled ? "text-brand-400" : "text-base-400"
            )}>
              {localCfg.enabled ? '활성' : '비활성'}
            </span>
          </label>
        </div>

        <div className="p-6 space-y-8">
          {/* Email Recipients */}
          <div className="space-y-4">
            <div className="flex items-center gap-2 px-1">
              <Mail size={16} className="text-brand-400" />
              <label className="text-sm font-bold text-base-200">이메일 수신자</label>
            </div>

            <div className="flex flex-wrap gap-2 mb-2">
              {localCfg.recipients.map(r => (
                <div key={r} className="inline-flex items-center gap-1.5 px-2.5 py-1 bg-base-800 text-base-300 rounded-lg text-xs font-semibold border border-base-700 transition hover:border-base-600">
                  {r}
                  <button
                    className="p-0.5 hover:bg-base-700 rounded-md text-base-400 hover:text-rose-500 transition-colors"
                    onClick={() => removeRecipient(r)}
                    aria-label={`이메일 수신자 삭제: ${r}`}
                  >
                    <X size={14} />
                  </button>
                </div>
              ))}
              {localCfg.recipients.length === 0 && (
                <p className="text-xs text-base-500 italic py-1">등록된 수신자가 없습니다.</p>
              )}
            </div>

            <div className="flex gap-2">
              <input
                className="flex-1 bg-base-800 border border-base-700 rounded-xl px-4 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition"
                placeholder="예: admin@school.go.kr"
                value={recipientInput}
                onChange={e => setRecipientInput(e.target.value)}
                onKeyDown={e => e.key === 'Enter' && addRecipient()}
              />
              <button
                className="bg-base-900 border border-base-700 text-base-300 hover:bg-base-800 px-4 py-2.5 rounded-xl text-sm font-bold transition shadow-sm flex items-center gap-2"
                onClick={addRecipient}
              >
                <Plus size={18} />
                추가
              </button>
            </div>
          </div>

          {/* 메일 외 경로 — 조회 전용 계정에겐 서버가 비워 보내므로 관리자에게만 */}
          {me?.role === 'admin' && (
            <NotifyChannels value={localCfg.channels ?? normalizeChannels()} onChange={c => setLocalCfg({ ...localCfg, channels: c })} />
          )}

          {/* Thresholds */}
          <div className="space-y-4">
            <div className="flex items-center gap-2 px-1">
              <AlertTriangle size={16} className="text-amber-400" />
              <label className="text-sm font-bold text-base-200">임계값 설정</label>
              <span className="text-xs text-base-500 font-normal">(1–100 %) · CPU는 기준 이상이 지속 시간 동안 이어질 때만 위험(순간 급증은 알리지 않음)</span>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 p-4 bg-base-800/40 rounded-xl border border-base-700">
              <ThresholdField label="CPU 위험" value={localCfg.cpu_threshold}
                onChange={v => setLocalCfg({ ...localCfg, cpu_threshold: v })} />
              <ThresholdField label="CPU 위험 지속 시간" unit="분" max={60} value={localCfg.cpu_sustain_min ?? 5}
                onChange={v => setLocalCfg({ ...localCfg, cpu_sustain_min: v })} />
              <ThresholdField label="메모리 위험" value={localCfg.mem_threshold}
                onChange={v => setLocalCfg({ ...localCfg, mem_threshold: v })} />
              <ThresholdField label="디스크 주의" value={localCfg.disk_warn}
                onChange={v => setLocalCfg({ ...localCfg, disk_warn: v })} />
              <ThresholdField label="디스크 위험" value={localCfg.disk_crit}
                onChange={v => setLocalCfg({ ...localCfg, disk_crit: v })} />
            </div>
          </div>
        </div>

        {/* Footer Actions */}
        <div className="p-6 bg-base-800/50 border-t border-base-800 flex items-center justify-between">
          <div className="flex-1 mr-4">
            {mutation.isPending && (
              <p className="text-xs text-base-400 flex items-center gap-2">
                <RefreshCcw size={12} className="animate-spin" /> 저장 중...
              </p>
            )}
            {showSuccess && (
              <p className="text-xs text-emerald-400 font-bold flex items-center gap-2">
                <CheckCircle2 size={14} /> 설정이 저장되었습니다.
              </p>
            )}
            {mutation.isError && (
              <p className="text-xs text-rose-500 font-bold flex items-center gap-2">
                <AlertTriangle size={14} /> {errorText(mutation.error, '저장 실패: 다시 시도해 주세요.')}
              </p>
            )}
          </div>
          
          <button 
            className={cn(
              "flex items-center gap-2 px-8 py-3 rounded-xl text-sm font-bold transition shadow-lg",
              mutation.isPending ? "bg-base-700 text-base-400 cursor-not-allowed" : "bg-brand-600 text-white hover:bg-brand-700"
            )}
            onClick={handleSave}
            disabled={mutation.isPending}
          >
            <Save size={18} />
            설정 저장하기
          </button>
        </div>
      </div>
    </div>
  )
}

function ThresholdField({ label, value, onChange, unit = '%', max = 100 }: { label: string; value: number; onChange: (v: number) => void; unit?: string; max?: number }) {
  // 빈 칸 허용을 위해 로컬 string 상태로 관리 (Number('') = 0 버그 회피)
  const [raw, setRaw] = useState(String(value))
  useEffect(() => { setRaw(String(value)) }, [value])

  return (
    <div className="flex items-center justify-between p-3 bg-base-900 rounded-xl border border-base-700 shadow-sm">
      <span className="text-xs font-bold text-base-300">{label}</span>
      <div className="flex items-center gap-2">
        <input
          type="number" min={1} max={max} inputMode="numeric"
          value={raw}
          onChange={e => {
            const v = e.target.value
            setRaw(v)
            const n = Number(v)
            if (v !== '' && Number.isFinite(n) && n >= 1 && n <= max) onChange(n)
          }}
          onBlur={e => {
            if (!e.target.value.trim() || Number(e.target.value) <= 0) {
              setRaw(String(value)) // 잘못된 입력 시 이전 값 복구
            }
          }}
          className="w-16 bg-base-800 border border-base-700 rounded-lg px-2 py-1.5 text-sm font-bold text-base-200 text-right tabular-nums focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500"
        />
        <span className="text-xs font-bold text-base-400">{unit}</span>
      </div>
    </div>
  )
}
