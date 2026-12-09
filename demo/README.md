# owlmon-demo — 시연용 가짜 서버 데이터

시연 환경(oserver) 전용. 운영 설치(install.sh, release.sh 번들)에는 들어가지 않는다 — 별도 Go 모듈·별도 이미지이고,
`docker-compose.demo.yml` 의 profile `demo` 로만 컨테이너가 생긴다.

## 무엇을 넣나

| 화면 | 데이터 | 넣는 길 |
|---|---|---|
| 지금 상태 장비 표·서버 상세 그래프 | CPU·메모리·디스크·네트워크·관리 IP (에이전트와 같은 이름·단위·라벨) | OTLP gRPC → Collector 직접 (nginx 안 거침) → Prometheus |
| 서버 상세 스펙 | CPU·메모리·디스크·NIC·OS | `POST /api/agent/specs` (서버별 키) |
| 로그 · AI 로그 분석 | 역할별 로그 (ERROR/WARN 포함) | `POST /api/logs/ingest` (서버별 키). AI 분석은 서버의 loginsight가 이 로그를 그대로 읽음 |
| 알림 기록 | 지난 장애(위험→복구) | `alert_history` SQL 직접 (스토어는 시각을 NOW()로만 넣음). 지금 장애는 서버 checker가 직접 남김 |
| 네트워크 장비 | 장비 10대 상태·포트 트래픽 (`snmp_*`, 에이전트 SNMP 프록시와 같은 이름·라벨) + 과거분 블록 | `snmp_devices` SQL + OTLP → Collector. IP는 문서용 대역 198.51.100.0/24 |
| 웹사이트 | 감시 8개 (정상·느림 3.6초·다운 503, 같은 2.5초 응답에 느림 기준만 다른 2곳 `demo-깐깐한사이트`(2000ms→느림)·`demo-느긋한사이트`(5000ms→정상)) + 지난 24시간 점검 기록 | `synthetic_monitors`·`synthetic_results` SQL. 상태는 서버가 이 도구의 가짜 사이트(:18080)를 실제로 점검 |
| SSL 인증서 | 도메인 8개 (정상·60일·30일·7일 이내·만료) | `ssl_domains` SQL. 서버가 이 도구의 TLS(:18443)에 접속해 만료일을 읽음 |
| 데이터베이스 | 3개 — 정상 2 (OWLmon 자기 DB에 실제 접속, 읽기만) + 연결 오류 1 | `dpm_instances` SQL (비밀번호는 서버 DPM 키로 암호화) |
| 랙 실장도 | 랙 2개에 서버·장비 18대 | `racks`·`assets` SQL. 이름이 서버·장비와 같아 상태 색이 붙음 |
| 월간 보고서·그래프 과거분 | 위 메트릭의 과거 며칠치 (15초 간격) | OpenMetrics 파일 → `promtool tsdb create-blocks-from openmetrics` → Prometheus 데이터 폴더 (1분 안에 읽힘) |

서버 14대(`demo-*`): web×3, was×4, db×2, batch×2, file, mail, backup.
`demo-db-02` 는 CPU 위험(90% 넘음), `demo-batch-02` 는 `/data` 디스크 경고(85~90%).

서버별 키: 로그·스펙 API는 키에 묶인 장비 이름으로 host를 덮어쓰므로 가짜 서버마다 키가 필요하다.
시작할 때마다 `AgentStore` 의 등록 경로(일회용 토큰 → Enroll)로 14대 키를 새로 받고 메모리에만 둔다.
그래서 [서버 추가] 화면 목록에도 `demo-*` 가 등록된 서버로 보인다.

### 웹사이트·SSL이 바깥으로 안 나가는 이유

서버의 웹사이트·SSL·DB 점검은 결과를 메모리에만 두므로 DB에 결과를 넣을 수 없다. 대신 이 도구가 가짜 사이트를 띄우고
서버가 실제로 점검하게 한다. 도메인은 `demo-*.localhost` (RFC 6761, 루프백 전용 이름):
- 개발 맥(네이티브 서버): macOS 리졸버가 127.0.0.1·::1 로 풀어 줌 → 도구 컨테이너가 18080/18443 을 127.0.0.1 에 연다 (`-p 127.0.0.1:18080:18080 -p 127.0.0.1:18443:18443`)
- compose: 서버 컨테이너의 Go 리졸버는 `.localhost` 도 DNS에 물으므로 owlmon-demo 의 네트워크 별칭(docker-compose.demo.yml)으로 Docker 내부 DNS가 답함
- 웹사이트 감시는 인증서를 검증하므로 http(:18080), SSL 점검은 검증하지 않으므로 https(:18443, 시연용 CA 서명)
- 네트워크 장비: 서버도 30초마다 198.51.100.x 로 SNMP를 직접 보낸다 (문서용 대역이라 받을 장비 없음). 응답받은 적 없는 장비의 서버 폴링 실패는 판정에 안 쓰여 화면은 에이전트 값(이 도구)을 따름

## 명령

```sh
DC="docker compose -f docker-compose.yml -f docker-compose.demo.yml"
$DC --profile demo up -d --build owlmon-demo     # 켜기 (과거 OWLMON_DEMO_DAYS일치 + 실시간)
$DC --profile demo stop owlmon-demo              # 끄기 (화면에선 몇 분 뒤 '연결 끊김')
$DC --profile demo run --rm owlmon-demo clean    # 지우기 → 그 뒤 $DC restart owlmon-server
```

다시 켜도 과거값은 두 번 들어가지 않는다 (이미 값이 있는 서버는 메트릭·로그 과거분을 건너뛰고, 알림 기록은 같은 시각·제목이면 넣지 않음).

## 개발 PC에서 직접

```sh
cd demo && go build -o owlmon-demo . 
OWLMON_DEMO_DSN=postgres://... ./owlmon-demo run -days 2   # 기본: 127.0.0.1:14317 / :8080 / :9090
```

`OWLMON_DEMO_PROM_DATA` 를 비우면 과거 메트릭은 건너뛴다. 개발 Prometheus는 관리 API가 꺼져 있어 clean 으로 시계열을 못 지우니
개발 스택에는 메트릭을 보내지 말 것 (OWLMON_DEMO_OTLP 를 다른 Collector로).

과거값을 remote write(OOO 허용)로 넣지 않는 이유: 그렇게 넣은 값은 `delete_series` 로 지워지지 않는다 (v2.51·v2.55·v3.5 확인).

## 알림 기준 시나리오 (CPU 지속 시간 · 사이트별 느림 기준)

- `demo-was-04`: 10분마다 2분 30초만 CPU 93%대로 넘었다 내려옴 → 5분 지속 기준이라 **위험 알림이 없어야 함** (서버 상태도 정상)
- `demo-db-02`: CPU 94%가 계속 이어짐 → **위험 알림**
- `demo-깐깐한사이트`/`demo-느긋한사이트`: 같은 응답 2.5초인데 한쪽만 '느림' (웹사이트·지금 상태·상황판)
- 지우기(`clean`)는 이름이 `demo-` 로 시작하므로 위 서버·사이트도 함께 지움
