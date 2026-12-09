import { getToken, removeToken } from './auth'

export interface ChatMessage {
  role: 'user' | 'assistant'
  content: string
}

/** 화면에 그대로 보여 줄 수 있는 오류 문구 */
export class ChatError extends Error {}

/**
 * POST /api/chat — OWL AI 챗봇. 대화 히스토리 전체를 보내 맥락 유지(stateless).
 * 답을 만들어지는 대로 받는다 (한 줄에 JSON 하나). 끝나면 쓴 모델 이름을 돌려준다.
 * axios는 응답을 끝까지 모아서 넘기므로 fetch로 읽는다.
 */
export async function streamChat(
  messages: ChatMessage[],
  on: { wait: () => void; delta: (text: string) => void; progress?: (text: string) => void },
): Promise<string> {
  const token = getToken()
  let res: Response
  try {
    res = await fetch('/api/chat', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/x-ndjson',
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
      },
      body: JSON.stringify({ messages }),
      signal: AbortSignal.timeout(200_000), // 서버 제한(3분)보다 약간 길게
    })
  } catch (e) {
    throw new ChatError(e instanceof DOMException && e.name === 'TimeoutError'
      ? 'AI 응답이 너무 오래 걸립니다. 잠시 후 다시 시도하세요.'
      : 'AI 응답을 받지 못했습니다. 잠시 후 다시 시도하세요.')
  }
  if (res.status === 401) { // axios 응답 가로채기와 같은 처리 — 세션이 끝나면 로그인 화면으로
    const reason = (await res.text()).trim()
    if (reason) sessionStorage.setItem('owlmon-logout-reason', reason)
    removeToken()
    window.location.href = '/'
    throw new ChatError('다시 로그인해 주세요.')
  }
  if (!res.ok || !res.body) throw new ChatError((await res.text()).trim() || 'AI 응답을 받지 못했습니다.')

  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader()
  let buf = ''
  for (;;) {
    let chunk: ReadableStreamReadResult<string>
    try {
      chunk = await reader.read()
    } catch {
      throw new ChatError('AI 응답이 중간에 끊겼습니다. 잠시 후 다시 시도하세요.')
    }
    if (chunk.done) break
    buf += chunk.value
    let i
    while ((i = buf.indexOf('\n')) >= 0) {
      const line = buf.slice(0, i).trim()
      buf = buf.slice(i + 1)
      if (!line) continue
      const ev = JSON.parse(line) as { wait?: boolean; delta?: string; progress?: string; done?: boolean; model?: string; error?: string }
      if (ev.error) throw new ChatError(ev.error)
      if (ev.wait) on.wait()
      if (ev.progress) on.progress?.(ev.progress) // 도구 조회 중 — 예: "nserver 디스크 예측 확인 중…"
      if (ev.delta) on.delta(ev.delta)
      if (ev.done) return ev.model ?? ''
    }
  }
  throw new ChatError('AI 응답이 중간에 끊겼습니다. 잠시 후 다시 시도하세요.')
}
