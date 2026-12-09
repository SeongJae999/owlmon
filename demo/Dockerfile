# 시연용 가짜 데이터 도구 — docker-compose.demo.yml 의 owlmon-demo (profile: demo) 에서만 빌드·실행
# 서버 db 패키지를 같이 쓰므로 server/ 를 추가 컨텍스트(server)로 받는다
FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY --from=server go.mod go.sum /src/server/
COPY go.mod go.sum /src/demo/
WORKDIR /src/demo
RUN go mod download
COPY --from=server . /src/server/
COPY . /src/demo/
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /out/owlmon-demo .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
ENV TZ=Asia/Seoul
COPY --from=builder /out/owlmon-demo /app/owlmon-demo
# 과거 메트릭 블록 생성용 — 서버 Prometheus와 같은 버전 (docker-compose.yml)
COPY --from=prom/prometheus:v2.51.0 /bin/promtool /usr/local/bin/promtool
# Prometheus 데이터 폴더에 블록을 쓰므로 Prometheus 컨테이너와 같은 nobody(65534)
USER nobody
ENTRYPOINT ["/app/owlmon-demo"]
CMD ["run"]
