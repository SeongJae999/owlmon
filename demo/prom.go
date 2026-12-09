package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type promClient struct{ base string }

func (p promClient) get(ctx context.Context, path string, q url.Values, out any) error {
	u := strings.TrimRight(p.base, "/") + path
	if q != nil {
		u += "?" + q.Encode()
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d %s", path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.Unmarshal(b, out)
}

// sampleCount — 그 서버의 CPU 샘플 수 (span 안). 이미 있으면 과거 블록을 다시 만들지 않는다
// (겹치는 블록이 쌓이고, 장애 연출 값은 '지금' 기준이라 같은 시각에 다른 값이 생김)
func (p promClient) sampleCount(ctx context.Context, host string, span time.Duration) (float64, error) {
	return p.count(ctx, fmt.Sprintf(`count_over_time(system_cpu_usage_percent{host_name=%q}[%ds])`, host, int(span.Seconds())))
}

// count — 한 시계열짜리 조회 결과 값 (결과 없으면 0)
func (p promClient) count(ctx context.Context, q string) (float64, error) {
	var r struct {
		Data struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := p.get(ctx, "/api/v1/query", url.Values{"query": {q}}, &r); err != nil {
		return 0, err
	}
	if len(r.Data.Result) == 0 {
		return 0, nil
	}
	s, _ := r.Data.Result[0].Value[1].(string)
	return strconv.ParseFloat(s, 64)
}
