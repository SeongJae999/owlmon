package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// OllamaProvider — Ollama 자체 호스팅 LLM (망분리 환경용).
//
// Ollama 설치 후 사용:
//
//	ollama pull gemma4:12b   # 한국어 우수, 7.6GB (thinking 모델 — think:false로 호출)
//	ollama pull qwen2.5:7b   # 경량 대안, 4-5GB
//	ollama serve             # 11434 포트
type OllamaProvider struct {
	URL   string // 예: http://localhost:11434
	Model string // 예: gemma4:12b
	// JSON — 분류용 인스턴스 전용: format=json + 낮은 temperature로 같은 로그에 같은 판단을 내게 한다.
	// 챗봇/설명은 공유 인스턴스(false)를 쓰므로 영향 없음.
	JSON bool
}

// 챗봇·로그 분석이 같은 Ollama를 쓴다. 대기를 HTTP 타임아웃 밖에 둬서 앞선 요청을 기다리다 실패하지 않게 한다
var ollamaSlot = make(chan struct{}, 1)

// 화면에서 고른 모델 — 챗봇과 자동 로그 분석 인스턴스가 함께 따른다. 비어 있으면 환경변수 값(p.Model).
var modelOverride atomic.Value // string

// SettingKey — 선택한 모델을 app_settings에 저장할 때 쓰는 키.
const SettingKey = "llm_model"

// SetModel은 모든 Ollama 인스턴스가 쓸 모델을 바꾼다. ""면 환경변수 값으로 되돌린다.
func SetModel(name string) { modelOverride.Store(name) }

func (p *OllamaProvider) model() string {
	if m, _ := modelOverride.Load().(string); m != "" {
		return m
	}
	return p.Model
}

func (p *OllamaProvider) Name() string { return "ollama:" + p.model() }

// 화면에서 고를 수 있는 모델 계열. 프롬프트·평가를 이 계열 기준으로 맞춘다.
// shortcut: 코드에 고정, 고객별로 바꿔야 하면 환경변수로 뺀다
var allowedFamilies = []string{"qwen4:", "gemma4:"}

// Allowed — 화면에서 고를 수 있는 모델인지.
func Allowed(name string) bool {
	for _, f := range allowedFamilies {
		if strings.HasPrefix(name, f) {
			return true
		}
	}
	return false
}

// ModelInfo — 화면 모델 목록에 보여 줄 정보.
type ModelInfo struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`   // 파일 크기(바이트) — 대략 필요한 메모리
	Params string `json:"params"` // 예: "9.7B"
}

// ListModels는 Ollama에 설치된 모델 중 고를 수 있는 계열만 돌려준다 (GET /api/tags).
func (p *OllamaProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(p.URL, "/")+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Ollama 모델 목록 조회 실패: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Ollama HTTP %d", resp.StatusCode)
	}
	var r struct {
		Models []struct {
			Name    string `json:"name"`
			Size    int64  `json:"size"`
			Details struct {
				ParameterSize string `json:"parameter_size"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("Ollama 모델 목록 파싱 실패: %w", err)
	}
	out := make([]ModelInfo, 0, len(r.Models))
	for _, m := range r.Models {
		if !Allowed(m.Name) {
			continue
		}
		out = append(out, ModelInfo{Name: m.Name, Size: m.Size, Params: m.Details.ParameterSize})
	}
	return out, nil
}

type ollamaMessage = ChatMsg

// ChatMsg — /api/chat 메시지. 도구 호출(tools API)에서는 ToolCalls·ToolName을 쓴다.
type ChatMsg struct {
	Role      string     `json:"role"`
	Content   string     `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	ToolName  string     `json:"tool_name,omitempty"` // role=tool일 때 어떤 도구의 결과인지
}

type ToolCall struct {
	Function struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"function"`
}

type ollamaRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Stream   bool            `json:"stream"`
	// Think — reasoning(thinking) 모델 제어. gemma4 등 추론 모델은 기본적으로
	// 영문 추론을 길게 생성해 구조화 출력(JSON)을 못 내고 토큰을 낭비한다.
	// false로 끄면 즉시 본문 생성. 비-thinking 모델(qwen 등)은 이 값을 무시한다.
	Think   *bool          `json:"think,omitempty"`
	Format  string         `json:"format,omitempty"`
	Options map[string]any `json:"options,omitempty"`
	Tools   []any          `json:"tools,omitempty"`
}

type ollamaResponse struct {
	Message ollamaMessage `json:"message"`
	Done    bool          `json:"done"`
	Error   string        `json:"error,omitempty"`
}

func (p *OllamaProvider) Complete(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	thinkOff := false // 로그 분석/요약은 추론 과정이 불필요 — 구조화 출력 우선
	body := ollamaRequest{
		Model: p.model(),
		Messages: []ollamaMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Stream: false,
		Think:  &thinkOff,
		Options: map[string]any{
			"temperature": 0.3,
			"num_predict": 800,
		},
	}
	if p.JSON {
		body.Format = "json"
		body.Options["temperature"] = 0.1
	}
	r, err := p.post(ctx, body)
	return r.Message.Content, err
}

// ChatTools는 도구 목록을 주고 한 번 묻는다. 답 메시지에 ToolCalls가 있으면 부른 쪽이 실행해 role=tool로 돌려준다.
// tools가 비면 도구 없이 답만 받는다.
func (p *OllamaProvider) ChatTools(ctx context.Context, msgs []ChatMsg, tools []any) (ChatMsg, error) {
	thinkOff := false
	r, err := p.post(ctx, ollamaRequest{
		Model: p.model(), Messages: msgs, Think: &thinkOff, Tools: tools,
		Options: map[string]any{"temperature": 0.2, "num_predict": 800},
	})
	return r.Message, err
}

func (p *OllamaProvider) post(ctx context.Context, body ollamaRequest) (ollamaResponse, error) {
	var r ollamaResponse
	b, _ := json.Marshal(body)

	select {
	case ollamaSlot <- struct{}{}:
		defer func() { <-ollamaSlot }()
	case <-ctx.Done():
		return r, ctx.Err()
	}

	httpCtx, cancel := context.WithTimeout(ctx, 60*time.Second) // 자체 호스팅은 느릴 수 있음
	defer cancel()
	url := strings.TrimRight(p.URL, "/") + "/api/chat"
	req, err := http.NewRequestWithContext(httpCtx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return r, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return r, fmt.Errorf("Ollama 호출 실패 (URL %s): %w", url, err)
	}
	defer resp.Body.Close()

	rawBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return r, fmt.Errorf("Ollama HTTP %d: %s", resp.StatusCode, string(rawBody))
	}

	if err := json.Unmarshal(rawBody, &r); err != nil {
		return r, fmt.Errorf("Ollama 응답 파싱 실패: %w", err)
	}
	if r.Error != "" {
		return r, fmt.Errorf("Ollama 오류: %s", r.Error)
	}
	return r, nil
}

// Stream은 답을 만들어지는 대로 onDelta에 넘긴다 (챗봇 일반 답변용).
// Ollama가 다른 요청을 처리 중이면 기다리는 동안 15초마다 onWait를 부른다 — 화면 안내와 프록시 연결 유지용.
// 글자가 idle 동안 하나도 안 오면 끊는다. 전체 길이는 ctx로 제한한다.
func (p *OllamaProvider) Stream(ctx context.Context, systemPrompt, userPrompt string, onWait func(), onDelta func(string)) error {
	thinkOff := false
	b, _ := json.Marshal(ollamaRequest{
		Model: p.model(),
		Messages: []ollamaMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Stream:  true,
		Think:   &thinkOff,
		Options: map[string]any{"temperature": 0.3, "num_predict": 800},
	})

	select {
	case ollamaSlot <- struct{}{}:
	default:
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		onWait()
	wait:
		for {
			select {
			case ollamaSlot <- struct{}{}:
				break wait
			case <-tick.C:
				onWait()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	defer func() { <-ollamaSlot }()

	const idle = 50 * time.Second // nginx proxy_read_timeout(60초) 안쪽 — 모델을 처음 올리는 시간 포함
	httpCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.AfterFunc(idle, cancel)
	defer timer.Stop()

	url := strings.TrimRight(p.URL, "/") + "/api/chat"
	req, err := http.NewRequestWithContext(httpCtx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("Ollama 호출 실패 (URL %s): %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("Ollama HTTP %d: %s", resp.StatusCode, string(raw))
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		timer.Reset(idle)
		var r ollamaResponse
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return fmt.Errorf("Ollama 응답 파싱 실패: %w", err)
		}
		if r.Error != "" {
			return fmt.Errorf("Ollama 오류: %s", r.Error)
		}
		if r.Message.Content != "" {
			onDelta(r.Message.Content)
		}
		if r.Done {
			return nil
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("Ollama 응답이 끝나기 전에 연결이 끊김")
}
