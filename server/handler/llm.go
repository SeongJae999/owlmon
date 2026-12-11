package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/seongJae/owlmon/server/auth"
	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/llm"
	"github.com/seongJae/owlmon/server/masking"
)

// LLMHandler — 로그 설명/알림 요약 등 LLM 기반 API.
type LLMHandler struct {
	provider     llm.Provider
	router       llm.Provider // nil이면 자유 입력을 분류하지 않는다 (외부 provider에 질문을 보내 분류하지 않기 위함)
	chat         *ChatDeps
	tools        ToolChatter // nil이면 표 답만 낸다. 로컬 Ollama + OWLMON_CHAT_TOOLS=true일 때만 켠다
	cache        *llm.Cache
	historyStore *db.AlertHistoryStore
	Settings     *db.SettingStore // nil이면 모델을 바꿔도 재시작하면 환경변수 값으로 돌아간다
	Specs        *db.SpecsStore   // 로그 설명에 그 서버의 OS·환경을 넘긴다 (nil이면 로그만)
}

func NewLLMHandler(provider llm.Provider, historyStore *db.AlertHistoryStore, chat *ChatDeps) *LLMHandler {
	h := &LLMHandler{
		provider:     provider,
		chat:         chat,
		cache:        llm.NewCache(500, 24*time.Hour),
		historyStore: historyStore,
	}
	if op, ok := provider.(*llm.OllamaProvider); ok {
		r := *op
		r.JSON = true
		h.router = &r
		// GPU 없는 서버는 도구 루프가 너무 느려 기본은 끈다
		if os.Getenv("OWLMON_CHAT_TOOLS") == "true" {
			h.tools = op
		}
	}
	return h
}

// Enabled — LLM 기능 활성 여부 (provider 존재 여부).
func (h *LLMHandler) Enabled() bool {
	return h.provider != nil
}

// Status GET /api/llm/status — LLM 활성/비활성 + provider 이름
func (h *LLMHandler) Status(w http.ResponseWriter, r *http.Request) {
	resp := map[string]interface{}{
		"enabled": h.Enabled(),
	}
	if h.provider != nil {
		resp["provider"] = h.provider.Name()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// Models GET /api/llm/models — 설치된 Ollama 모델 목록 + 현재 모델.
func (h *LLMHandler) Models(w http.ResponseWriter, r *http.Request) {
	op, ok := h.provider.(*llm.OllamaProvider)
	if !ok {
		http.Error(w, "모델 선택은 Ollama를 쓸 때만 지원합니다", http.StatusNotImplemented)
		return
	}
	names, err := op.ListModels(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSONLLM(w, map[string]any{
		"current": strings.TrimPrefix(op.Name(), "ollama:"),
		"default": op.Model,
		"models":  names,
	})
}

// SetModel PUT /api/llm/model — 챗봇과 자동 로그 분석이 함께 쓸 모델을 바꾼다 (admin, 감사 로그는 미들웨어가 기록).
// Body: {"model":"qwen4:35b-a3b"}
func (h *LLMHandler) SetModel(w http.ResponseWriter, r *http.Request) {
	op, ok := h.provider.(*llm.OllamaProvider)
	if !ok {
		http.Error(w, "모델 선택은 Ollama를 쓸 때만 지원합니다", http.StatusNotImplemented)
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model == "" {
		http.Error(w, "잘못된 요청", http.StatusBadRequest)
		return
	}
	names, err := op.ListModels(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	installed := false
	for _, n := range names {
		installed = installed || n.Name == req.Model
	}
	if !installed {
		http.Error(w, "이 서버의 Ollama에 설치되지 않은 모델입니다", http.StatusBadRequest)
		return
	}
	if h.Settings != nil {
		if err := h.Settings.Set(r.Context(), llm.SettingKey, req.Model); err != nil {
			http.Error(w, "모델 저장 실패", http.StatusInternalServerError)
			return
		}
	}
	llm.SetModel(req.Model)
	h.cache.Clear() // 이전 모델이 만든 설명·요약을 다시 쓰지 않게
	writeJSONLLM(w, map[string]any{"current": req.Model})
}

// ExplainLog POST /api/llm/explain — 로그 한 줄을 한국어로 설명.
// Body: {"line":"..."}
// Response: {"explanation":"...","cached":bool,"masked":bool}
func (h *LLMHandler) ExplainLog(w http.ResponseWriter, r *http.Request) {
	if h.provider == nil {
		http.Error(w, "LLM 기능이 비활성화되어 있습니다 (OWLMON_LLM_PROVIDER 미설정)", http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Line string `json:"line"`
		Host string `json:"host"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "잘못된 요청", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Line) == "" {
		http.Error(w, "line은 비어있을 수 없습니다", http.StatusBadRequest)
		return
	}
	if len(req.Line) > 2000 {
		req.Line = req.Line[:2000] + "...(생략)"
	}

	// 외부 LLM 호출 전 PII 마스킹 (이메일/IP/계정명 등)
	masked := masking.Mask(req.Line, masking.DefaultOptions())
	wasMasked := masked != req.Line

	// 호스트 이름은 넘기지 않는다 — 외부 provider로 나갈 수 있어 OS·환경만 붙인다
	prompt := "[로그]\n" + masked
	if h.Specs != nil && req.Host != "" {
		if sp, err := h.Specs.Get(r.Context(), req.Host); err == nil && sp != nil && explainServerInfo(sp) != "" {
			prompt = explainServerInfo(sp) + "\n\n" + prompt
		}
	}
	cacheKey := hash("explain:" + h.provider.Name() + ":" + prompt)
	if v, ok := h.cache.Get(cacheKey); ok {
		writeJSONLLM(w, map[string]interface{}{
			"explanation": v,
			"cached":      true,
			"masked":      wasMasked,
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	text, err := h.provider.Complete(ctx, llm.SystemPromptLogExplain, prompt)
	if err != nil {
		respondError(w, http.StatusBadGateway, "LLM 호출 실패", err)
		return
	}
	h.cache.Set(cacheKey, text)

	writeJSONLLM(w, map[string]interface{}{
		"explanation": text,
		"cached":      false,
		"masked":      wasMasked,
	})
}

// SummarizeAlerts POST /api/llm/summary — 지난 24시간(또는 지정 기간) 알림 요약.
// Body: {"hours": 24} (옵션, 기본 24)
// Response: {"summary":"...","total":N,"cached":bool}
func (h *LLMHandler) SummarizeAlerts(w http.ResponseWriter, r *http.Request) {
	if h.provider == nil {
		http.Error(w, "LLM 기능이 비활성화되어 있습니다", http.StatusServiceUnavailable)
		return
	}
	if h.historyStore == nil {
		http.Error(w, "알림 히스토리 저장소가 비활성화되어 있습니다", http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Hours int `json:"hours"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Hours <= 0 || req.Hours > 168 {
		req.Hours = 24
	}

	now := time.Now()
	from := now.Add(-time.Duration(req.Hours) * time.Hour)
	records, err := h.historyStore.Search(r.Context(), db.AlertHistoryFilter{
		From:  from,
		To:    now,
		Limit: 500,
	})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "알림 히스토리 조회 실패", err)
		return
	}

	if len(records) == 0 {
		writeJSONLLM(w, map[string]interface{}{
			"summary": "지난 " + fmt.Sprintf("%d", req.Hours) + "시간 동안 발송된 알림이 없습니다. 시스템 안정 상태입니다.",
			"total":   0,
			"cached":  false,
		})
		return
	}

	// LLM 입력용 텍스트 변환 — host/severity/category 등 압축
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("기간: 최근 %d시간\n총 %d건\n\n", req.Hours, len(records)))

	// 패턴 분석을 돕기 위해 간단한 통계 함께 전달
	bySeverity := map[string]int{}
	byHost := map[string]int{}
	byCategory := map[string]int{}
	for _, rec := range records {
		bySeverity[rec.Severity]++
		byHost[rec.Host]++
		byCategory[rec.Category]++
	}
	// AI가 요약문에 등급을 영문 그대로 옮기지 않도록 입력부터 화면과 같은 표기로
	sb.WriteString("등급별: ")
	for k, v := range bySeverity {
		sb.WriteString(fmt.Sprintf("%s=%d ", severityKo(k), v))
	}
	sb.WriteString("\n호스트별: ")
	for k, v := range byHost {
		sb.WriteString(fmt.Sprintf("%s=%d ", k, v))
	}
	sb.WriteString("\n카테고리별: ")
	for k, v := range byCategory {
		sb.WriteString(fmt.Sprintf("%s=%d ", k, v))
	}
	sb.WriteString("\n\n---최근 알림 50개 (시간/등급/호스트/제목)---\n")
	limit := len(records)
	if limit > 50 {
		limit = 50
	}
	for i := 0; i < limit; i++ {
		rec := records[i]
		sb.WriteString(fmt.Sprintf("%s | %s | %s | %s\n",
			rec.SentAt.Format("15:04"), severityKo(rec.Severity), rec.Host, rec.Subject))
	}

	userPrompt := sb.String()
	cacheKey := hash("summary:" + h.provider.Name() + ":" + userPrompt)
	if v, ok := h.cache.Get(cacheKey); ok {
		writeJSONLLM(w, map[string]interface{}{
			"summary": v,
			"total":   len(records),
			"cached":  true,
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	text, err := h.provider.Complete(ctx, llm.SystemPromptAlertSummary, userPrompt)
	if err != nil {
		respondError(w, http.StatusBadGateway, "LLM 호출 실패", err)
		return
	}
	h.cache.Set(cacheKey, text)

	writeJSONLLM(w, map[string]interface{}{
		"summary": text,
		"total":   len(records),
		"cached":  false,
	})
}

// chatMessage — 챗봇 대화 한 턴.
type chatMessage struct {
	Role    string `json:"role"`    // "user" | "assistant"
	Content string `json:"content"`
}

func (h *LLMHandler) Chat(w http.ResponseWriter, r *http.Request) {
	if h.provider == nil {
		http.Error(w, "AI 도우미가 비활성화되어 있습니다 (OWLMON_LLM_PROVIDER 미설정)", http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Messages []chatMessage `json:"messages"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 대용량 body로 메모리 소모 방지 (클라이언트가 전체 히스토리를 보내므로 여유 있게)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "잘못된 요청", http.StatusBadRequest)
		return
	}
	if len(req.Messages) == 0 {
		http.Error(w, "messages는 비어있을 수 없습니다", http.StatusBadRequest)
		return
	}
	for _, m := range req.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			http.Error(w, "role은 user 또는 assistant여야 합니다", http.StatusBadRequest)
			return
		}
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != "user" || strings.TrimSpace(last.Content) == "" {
		http.Error(w, "마지막 메시지는 비어있지 않은 user 여야 합니다", http.StatusBadRequest)
		return
	}

	// 스트리밍(Accept: application/x-ndjson)은 줄마다 보내 nginx 60초 제한이 줄 사이에만 걸린다
	var out *ndjsonWriter
	if strings.Contains(r.Header.Get("Accept"), "application/x-ndjson") {
		out = &ndjsonWriter{w: w, rc: http.NewResponseController(w)}
	}
	// 한꺼번에 받을 때는 nginx 60초에 앞서 끝내야 준비된 답변이 504로 버려지지 않는다
	limit := 55 * time.Second
	if out != nil {
		limit = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	start := time.Now()
	reply := func(text, model string) {
		if out != nil {
			out.send(map[string]any{"delta": text})
			out.send(map[string]any{"done": true, "model": model})
			return
		}
		writeJSONLLM(w, map[string]interface{}{"reply": text, "model": model})
	}

	q := strings.TrimSpace(last.Content)
	prev := ""
	for i := len(req.Messages) - 2; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			prev = req.Messages[i].Content
			break
		}
	}

	route, isChip := chipRoutes[q]
	if !isChip {
		route = routeNone
		if h.router != nil {
			got, err := classifyRoute(ctx, h.router, prev, q)
			if err != nil {
				log.Printf("[chat] user=%s 분류 실패: %v", auth.UsernameFromContext(r.Context()), err)
				reply(chatRouterFailReply, "")
				return
			}
			route = got
		}
	}
	if h.chat == nil && route != routeAction && route != routeSmall {
		route = routeNone
	}

	defer func() {
		log.Printf("[chat] user=%s route=%s stream=%t ms=%d", auth.UsernameFromContext(r.Context()), route, out != nil, time.Since(start).Milliseconds())
	}()
	switch route {
	case routeAction:
		reply(chatActionReply, "")
	case routeNone, routeSmall:
		// 일반 설명은 실제 상태를 본 답으로 오해하지 않게 표시한다. 인사에는 설명이 없으니 붙이지 않는다
		tail := "\n\n" + chatGeneralNote
		if route == routeSmall {
			tail = ""
		}
		if st, ok := h.provider.(llm.Streamer); ok && out != nil {
			err := st.Stream(ctx, llm.SystemPromptChat, h.generalPrompt(req.Messages),
				func() { out.send(map[string]any{"wait": true}) },
				func(d string) { out.send(map[string]any{"delta": d}) })
			if err != nil {
				log.Printf("[chat] 스트리밍 실패: %v", err)
				out.send(map[string]any{"error": "AI 응답이 중간에 끊겼습니다. 잠시 후 다시 시도하세요."})
				return
			}
			reply(tail, h.provider.Name())
			return
		}
		text, err := h.provider.Complete(ctx, llm.SystemPromptChat, h.generalPrompt(req.Messages))
		if err != nil {
			if out != nil {
				out.send(map[string]any{"error": "AI 응답을 받지 못했습니다. 잠시 후 다시 시도하세요."})
				return
			}
			respondError(w, http.StatusBadGateway, "AI 호출 실패", err)
			return
		}
		reply(strings.TrimSpace(text)+tail, h.provider.Name())
	default:
		facts := h.chat.answer(ctx, route, q, prev, time.Now())
		// 버튼은 AI가 멈춰도 바로 나가야 하고, 조회 실패는 모델에 넘겨 봐야 쓸 사실이 없다
		// 디스크 내역은 수집하지 않는 데이터라 도구로 더 찾을 게 없고, 모델이 쓰기 속도 등으로 대신 답하게 된다
		if h.tools == nil || isChip || route == routeDiskInfo || strings.Contains(facts, chatFetchFailed) {
			reply(facts, "")
			return
		}
		// 스트리밍 3분 안에 표 답으로 되돌릴 여유를 남긴다
		toolCtx, cancelTools := context.WithTimeout(ctx, limit-20*time.Second)
		defer cancelTools()
		var progress func(string)
		if out != nil {
			progress = func(s string) { out.send(map[string]any{"progress": s}) }
		}
		prevAnswer := ""
		for i := len(req.Messages) - 2; i >= 0; i-- {
			if req.Messages[i].Role == "assistant" {
				prevAnswer = req.Messages[i].Content
				break
			}
		}
		text, calls, err := h.chat.toolAnswer(toolCtx, h.tools, q, prev, prevAnswer, facts, time.Now(), progress)
		if err != nil {
			log.Printf("[chat] 도구 답변 실패, 표 답으로 되돌림 (도구 %v): %v", calls, err)
			reply(facts, "")
			return
		}
		log.Printf("[chat] 도구 답변 (도구 %v)", calls)
		model := ""
		if text != facts {
			model = h.tools.Name()
		}
		reply(text, model)
	}
}

// ndjsonWriter — 챗봇 스트리밍 응답. 한 줄에 JSON 하나: {"wait":true} | {"delta":"..."} | {"done":true,"model":"..."} | {"error":"..."}
type ndjsonWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
}

func (n *ndjsonWriter) send(v map[string]any) {
	if !n.started {
		h := n.w.Header()
		h.Set("Content-Type", "application/x-ndjson; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no") // nginx가 모아 두지 않고 바로 넘기게
		n.started = true
	}
	b, _ := json.Marshal(v)
	n.w.Write(append(b, '\n'))
	n.rc.Flush()
}

// 지난 데이터 답변을 일반 대화에 다시 넣으면 묻지 않은 서버 얘기가 섞이고, 외부 provider로 수치가 나간다
func (h *LLMHandler) generalPrompt(messages []chatMessage) string {
	if h.router == nil {
		opts := masking.DefaultOptions()
		opts.MaskExternalIP = true
		return "[사용자] " + masking.Mask(cleanTurn(messages[len(messages)-1].Content, 2000), opts) + "\n[도우미] "
	}

	kept := make([]chatMessage, 0, len(messages))
	for _, m := range messages {
		if m.Role == "assistant" && reChatDataAnswer.MatchString(m.Content) {
			if n := len(kept); n > 0 && kept[n-1].Role == "user" {
				kept = kept[:n-1]
			}
			continue
		}
		kept = append(kept, m)
	}

	const maxTurns = 10
	if len(kept) > maxTurns {
		kept = kept[len(kept)-maxTurns:]
	}
	var sb strings.Builder
	for _, m := range kept {
		if m.Role == "assistant" {
			sb.WriteString("[도우미] ")
		} else {
			sb.WriteString("[사용자] ")
		}
		sb.WriteString(cleanTurn(m.Content, 2000))
		sb.WriteString("\n")
	}
	sb.WriteString("[도우미] ")
	return sb.String()
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

func writeJSONLLM(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func explainServerInfo(sp *db.AgentSpecs) string {
	var parts []string
	for _, kv := range [][2]string{{"OS", sp.OSPrettyName}, {"커널", sp.KernelVersion}, {"가상화", sp.Virtualization}, {"아키텍처", sp.Arch}} {
		if v := strings.TrimSpace(kv[1]); v != "" {
			parts = append(parts, kv[0]+": "+chatCut(v, 80))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "[서버 정보]\n" + strings.Join(parts, "\n")
}
