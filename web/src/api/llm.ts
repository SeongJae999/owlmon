import axios from 'axios'

export interface LLMStatus {
  enabled: boolean
  provider?: string
}

export interface ExplainResult {
  explanation: string
  cached: boolean
  masked: boolean
}

export interface SummaryResult {
  summary: string
  total: number
  cached: boolean
}

export async function getLLMStatus(): Promise<LLMStatus> {
  const res = await axios.get('/api/llm/status')
  return res.data
}

export async function explainLog(line: string, host?: string): Promise<ExplainResult> {
  const res = await axios.post('/api/llm/explain', { line, host })
  return res.data
}

export async function summarizeAlerts(hours = 24): Promise<SummaryResult> {
  const res = await axios.post('/api/llm/summary', { hours })
  return res.data
}

export interface LLMModel {
  name: string
  size: number // 바이트
  params: string // 예: "9.7B"
}

export interface LLMModels {
  current: string
  default: string
  models: LLMModel[]
}

// 챗봇과 자동 로그 분석이 함께 쓰는 모델 (Ollama일 때만)
export async function getLLMModels(): Promise<LLMModels> {
  const res = await axios.get('/api/llm/models')
  return res.data
}

export async function setLLMModel(model: string): Promise<void> {
  await axios.put('/api/llm/model', { model })
}
