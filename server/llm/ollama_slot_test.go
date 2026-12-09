package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompleteStopsWaitingWhenContextEnds(t *testing.T) {
	ollamaSlot <- struct{}{}
	defer func() { <-ollamaSlot }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&OllamaProvider{URL: "http://127.0.0.1:1"}).Complete(ctx, "s", "u"); !errors.Is(err, context.Canceled) {
		t.Fatalf("대기 중 취소가 전달되지 않음: %v", err)
	}
}

func TestSetModelAndList(t *testing.T) {
	var gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			w.Write([]byte(`{"models":[{"name":"gemma4:12b"},{"name":"qwen3.5:9b"},{"name":"qwen4:35b-a3b","size":36000000000,"details":{"parameter_size":"35B"}}]}`))
			return
		}
		var req ollamaRequest
		json.NewDecoder(r.Body).Decode(&req)
		gotModel = req.Model
		w.Write([]byte(`{"message":{"role":"assistant","content":"ok"},"done":true}`))
	}))
	defer srv.Close()
	defer SetModel("")

	p := &OllamaProvider{URL: srv.URL, Model: "gemma4:12b"}
	names, err := p.ListModels(context.Background())
	if err != nil || len(names) != 2 || names[1].Name != "qwen4:35b-a3b" || names[1].Params != "35B" || names[1].Size == 0 {
		t.Fatalf("ListModels = %v, %v", names, err)
	}
	SetModel("qwen4:35b-a3b")
	if _, err := p.Complete(context.Background(), "s", "u"); err != nil || gotModel != "qwen4:35b-a3b" || p.Name() != "ollama:qwen4:35b-a3b" {
		t.Fatalf("override 미적용: sent=%q name=%q err=%v", gotModel, p.Name(), err)
	}
	SetModel("")
	if p.Name() != "ollama:gemma4:12b" {
		t.Fatalf("빈 값이면 환경변수 모델로 돌아가야 함: %q", p.Name())
	}
}

func TestStreamSendsDeltas(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ollamaRequest
		json.NewDecoder(r.Body).Decode(&req)
		if !req.Stream {
			t.Error("stream:true로 요청해야 함")
		}
		w.Write([]byte("{\"message\":{\"content\":\"안녕\"}}\n{\"message\":{\"content\":\"하세요\"}}\n{\"done\":true}\n"))
	}))
	defer srv.Close()
	var got string
	err := (&OllamaProvider{URL: srv.URL, Model: "m"}).Stream(context.Background(), "s", "u", func() {}, func(d string) { got += d })
	if err != nil || got != "안녕하세요" {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestStreamFailsWhenCutBeforeDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{\"message\":{\"content\":\"반쯤\"}}\n"))
	}))
	defer srv.Close()
	if err := (&OllamaProvider{URL: srv.URL}).Stream(context.Background(), "s", "u", func() {}, func(string) {}); err == nil {
		t.Fatal("done 없이 끊긴 응답을 성공으로 처리함")
	}
}
