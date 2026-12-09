package main

import (
	"context"
	"log"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/seongJae/owlmon/server/alert"
	"github.com/seongJae/owlmon/server/audit"
	"github.com/seongJae/owlmon/server/auth"
	"github.com/seongJae/owlmon/server/db"
	"github.com/seongJae/owlmon/server/handler"
	"github.com/seongJae/owlmon/server/llm"
	"github.com/seongJae/owlmon/server/report"
	snmppkg "github.com/seongJae/owlmon/server/snmp"
)

// InitRouter는 API 라우팅을 초기화합니다.
func InitRouter(appCtx *AppContext, checker *alert.Checker, jwtSecret, username, passwordHash, prometheusURL string) *chi.Mux {
	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	authHandler := handler.NewAuthHandler(username, passwordHash, jwtSecret, appCtx.AuditStore)

	// 다중 계정 — DB가 있으면 users 테이블로 로그인 (첫 실행 시 환경변수 관리자를 그대로 옮겨 기존 로그인 유지).
	// DB 없이 실행하면 예전처럼 환경변수 단일 관리자 계정.
	var userCheck auth.UserCheck
	var usersHandler *handler.UsersHandler
	if appCtx.DBPool != nil {
		users := db.NewUserStore(appCtx.DBPool)
		if err := users.EnsureTable(context.Background(), username, passwordHash); err != nil {
			log.Fatalf("users 테이블 준비 실패 — 종료: %v", err)
		}
		authHandler.WithUsers(users)
		userCheck = users.Current
		usersHandler = handler.NewUsersHandler(users)
		log.Println("다중 계정 모드 (users 테이블) — 이후 비밀번호 변경은 화면에서")
	} else {
		userCheck = auth.SingleAdmin(username)
	}
	proxyHandler, _ := handler.NewProxyHandler(prometheusURL)
	alertHandler := handler.NewAlertHandler(appCtx.ConfigStore, checker, appCtx.EmailConfig)
	statusHandler := handler.NewStatusHandler(prometheusURL, appCtx.ConfigStore, checker, appCtx.DBPool)
	if appCtx.AgentStore != nil {
		statusHandler.SetRegistered(appCtx.AgentStore.List)
	}
	anomalyHandler := handler.NewAnomalyHandler(checker.Detector, checker.Predictor)
	// 공용 키(OWLMON_AGENT_KEY)는 기존 설치를 옮기는 동안만 — 켜면 그 키로 온 데이터는 장비 이름 묶기가 안 된다
	legacyKey := ""
	if getEnv("OWLMON_LEGACY_SHARED_KEY", "") == "true" {
		legacyKey = getEnv("OWLMON_AGENT_KEY", "")
	}
	agentHandler := handler.NewAgentHandler(appCtx.AgentStore, appCtx.AuditStore, legacyKey != "",
		getEnv("OWLMON_TLS_CERT", "/app/certs/cert.pem"), getEnv("OWLMON_AGENT_SCRIPTS_DIR", "../scripts"))
	reportHandler := handler.NewReportHandler(report.NewReporter(prometheusURL, appCtx.EmailConfig, appCtx.ConfigStore))
	chatDeps := &handler.ChatDeps{
		Status: statusHandler, Checker: checker, History: appCtx.HistoryStore,
		Insights: appCtx.LogInsightStore, SNMP: appCtx.SNMPDeviceStore,
		Synthetic: appCtx.SyntheticStore, SyntheticChecker: appCtx.SyntheticChecker,
		DPM: appCtx.DPMStore, DPMPoller: appCtx.DPMPoller,
	}
	if appCtx.LogInsightWorker != nil {
		chatDeps.Health = appCtx.LogInsightWorker.Health
	}
	llmHandler := handler.NewLLMHandler(llm.NewProvider(), appCtx.HistoryStore, chatDeps)
	llmHandler.Settings = appCtx.SettingStore

	r.Post("/api/auth/login", authHandler.Login)
	r.Get("/api/health", statusHandler.HealthCheck)

	// ── 에이전트 전용 엔드포인트 — X-Agent-Key 인증 ──
	// (종전: specs ingest 무인증, self-update는 JWT 그룹에 있어 에이전트가 항상 401 받던 버그 수정)
	agentKeyAuth := handler.AgentKeyAuth(legacyKey, appCtx.AgentStore)
	agentUpdateHandler := handler.NewAgentUpdateHandler("/app/data/agents")
	var specsHandler *handler.SpecsHandler
	if appCtx.SpecsStore != nil {
		specsHandler = handler.NewSpecsHandler(appCtx.SpecsStore)
	}
	r.Group(func(r chi.Router) {
		r.Use(agentKeyAuth)
		if specsHandler != nil {
			r.Post("/api/agent/specs", specsHandler.Ingest)
		}
	})
	// 바이너리 확인/다운로드 — 에이전트 키(self-update) 또는 설치 중인 서버의 등록 토큰
	r.Group(func(r chi.Router) {
		r.Use(handler.AgentBinaryAuth(legacyKey, appCtx.AgentStore))
		r.Get("/api/agent/latest", agentUpdateHandler.GetLatest)
		r.Get("/api/agent/binary", agentUpdateHandler.GetBinary)
	})
	// 무인증 — 설치 스크립트(비밀 없음), 등록 토큰 교환(토큰이 인증), nginx의 메트릭 키 확인
	r.Get("/api/agent/install-agent.sh", agentHandler.InstallScript("install-agent-linux.sh"))
	r.Get("/api/agent/install-agent.ps1", agentHandler.InstallScript("install-agent-windows.ps1"))
	if appCtx.AgentStore != nil {
		r.Post("/api/agent/enroll", agentHandler.Enroll)
	}
	r.Get("/api/agent/auth", handler.AgentAuthCheck(legacyKey, appCtx.AgentStore))

	// 스펙 조회는 관리자(JWT) 그룹
	if specsHandler != nil {
		r.Group(func(r chi.Router) {
			r.Use(auth.JWTMiddleware(jwtSecret, userCheck))
			r.Get("/api/agent/specs", specsHandler.List)
			r.Get("/api/agent/specs/{host}", specsHandler.Get)
		})
	}

	r.Group(func(r chi.Router) {
		r.Use(auth.JWTMiddleware(jwtSecret, userCheck))
		r.Use(audit.Middleware(appCtx.AuditStore))
		r.Use(auth.ReadOnlyGuard)
		r.Handle("/api/v1/*", proxyHandler)

		// 계정
		r.Get("/api/auth/me", authHandler.Me)
		r.Post("/api/auth/password", authHandler.ChangePassword)
		r.Post("/api/auth/logout", authHandler.Logout)
		r.Post("/api/auth/heartbeat", authHandler.Heartbeat)
		if usersHandler != nil {
			r.With(auth.RequireAdmin).Get("/api/users", usersHandler.List)
			r.With(auth.RequireAdmin).Post("/api/users", usersHandler.Create)
			r.With(auth.RequireAdmin).Patch("/api/users/{id}", usersHandler.Update)
		}

		// Alert
		r.Get("/api/alert/config", alertHandler.GetConfig)
		r.Post("/api/alert/config", alertHandler.SetConfig)
		r.Get("/api/alert/email-status", alertHandler.GetEmailStatus)
		r.Post("/api/alert/ack", alertHandler.AckAlert)
		r.With(auth.RequireAdmin).Post("/api/alert/test", alertHandler.TestChannel)
		r.Get("/api/alert/acks", alertHandler.ListAcks)
		r.Get("/api/alert/status", statusHandler.GetStatus)
		r.Get("/api/uptime", statusHandler.GetUptime)
		r.Get("/api/hosts/freshness", statusHandler.GetFreshness)

		if appCtx.HistoryStore != nil {
			historyHandler := handler.NewHistoryHandler(appCtx.HistoryStore)
			r.Get("/api/alert/history", historyHandler.List)
			r.Get("/api/alert/history/export", historyHandler.Export)
		}

		// Maintenance
		r.Get("/api/maintenance", alertHandler.GetMaintenance)
		r.Post("/api/maintenance", alertHandler.SetMaintenance)

		// Anomaly
		r.Get("/api/anomaly", anomalyHandler.GetAnomalies)
		r.Get("/api/anomaly/disk", anomalyHandler.GetDiskPredictions)

		// Asset
		if appCtx.AssetStore != nil {
			if err := appCtx.AssetStore.EnsureColumns(context.Background()); err != nil {
				log.Printf("⚠️ 랙 실장도 테이블·컬럼 준비 실패: %v", err)
			}
			assetHandler := handler.NewAssetHandler(appCtx.AssetStore)
			r.Get("/api/assets", assetHandler.List)
			r.Put("/api/assets", assetHandler.Upsert)
			r.Delete("/api/assets/{id}", assetHandler.Delete)

			rackHandler := handler.NewRackHandler(db.NewRackStore(appCtx.DBPool))
			r.Get("/api/racks", rackHandler.List)
			r.With(auth.RequireAdmin).Put("/api/racks", rackHandler.Save)
			r.With(auth.RequireAdmin).Delete("/api/racks", rackHandler.Delete)
		}

		// 장비 그룹 트리 — 장비 종류와 상관없이 고객이 정한 기준(위치·업무)으로 묶음
		if appCtx.DBPool != nil {
			groupStore := db.NewGroupStore(appCtx.DBPool)
			if err := groupStore.EnsureTable(context.Background()); err != nil {
				log.Printf("⚠️ 장비 그룹 테이블 준비 실패: %v", err)
			} else {
				groupHandler := handler.NewGroupHandler(groupStore)
				r.Get("/api/groups", groupHandler.Tree)
				r.With(auth.RequireAdmin).Post("/api/groups", groupHandler.Create)
				r.With(auth.RequireAdmin).Put("/api/groups/members", groupHandler.Assign)
				r.With(auth.RequireAdmin).Put("/api/groups/{id}", groupHandler.Update)
				r.With(auth.RequireAdmin).Delete("/api/groups/{id}", groupHandler.Delete)
			}
		}

		// 상황판 구성도 (구역 순서 + 장비 연결)
		if appCtx.DBPool != nil {
			topologyStore := db.NewTopologyStore(appCtx.DBPool)
			if err := topologyStore.EnsureTable(context.Background()); err != nil {
				log.Printf("⚠️ topology_layout 테이블 준비 실패: %v", err)
			} else {
				topologyHandler := handler.NewTopologyHandler(topologyStore)
				r.Get("/api/topology", topologyHandler.Get)
				r.With(auth.RequireAdmin).Put("/api/topology", topologyHandler.Save)
			}
		}

		// SNMP — appCtx.SNMPPoller는 init.go의 백그라운드 폴러와 같은 인스턴스
		if appCtx.SNMPDeviceStore != nil {
			if appCtx.SNMPPoller == nil {
				appCtx.SNMPPoller = snmppkg.NewPoller()
			}
			snmpHandler := handler.NewSNMPHandler(appCtx.SNMPDeviceStore, appCtx.SNMPPoller, prometheusURL)
			r.Get("/api/snmp/devices", snmpHandler.ListDevices)
			r.Post("/api/snmp/devices", snmpHandler.AddDevice)
			r.Put("/api/snmp/devices/{id}", snmpHandler.UpdateDevice)
			r.Delete("/api/snmp/devices/{id}", snmpHandler.DeleteDevice)
			r.Get("/api/snmp/status", snmpHandler.GetStatus)
		}

		// SSL
		if appCtx.SSLDomainStore != nil {
			sslHandler := handler.NewSSLHandler(appCtx.SSLDomainStore, checker.SSLChecker)
			r.Get("/api/ssl/domains", sslHandler.ListDomains)
			r.Post("/api/ssl/domains", sslHandler.AddDomain)
			r.Patch("/api/ssl/domains/{id}", sslHandler.UpdateDomain)
			r.Delete("/api/ssl/domains/{id}", sslHandler.DeleteDomain)
			r.Get("/api/ssl/status", sslHandler.GetStatus)
			r.Post("/api/ssl/check", sslHandler.TriggerCheck)
		}

		// Log
		if appCtx.LogStore != nil {
			logHandler := handler.NewLogHandler(appCtx.LogStore, appCtx.LogAnnotationStore, appCtx.AgentStore, legacyKey, appCtx.RulesEngine, appCtx.LogRuleMatchStore, checker.SendAlert)
			r.Get("/api/logs", logHandler.Search)
			r.Get("/api/logs/histogram", logHandler.Histogram)
			r.Get("/api/logs/export", logHandler.Export)
			r.Get("/api/logs/sources", logHandler.Sources)
			r.Get("/api/logs/annotations", logHandler.ListAnnotations)
			r.Delete("/api/logs/annotations/{id}", logHandler.DeleteAnnotation)
			r.Get("/api/logs/{id}", logHandler.GetByID)
			r.Get("/api/logs/{id}/annotations", logHandler.ListAnnotationsByLog)
			r.Post("/api/logs/{id}/annotate", logHandler.Annotate)
		}

		// DPM
		if appCtx.DPMStore != nil && appCtx.DPMPoller != nil {
			dpmHandler := handler.NewDPMHandler(appCtx.DPMStore, appCtx.DPMPoller)
			r.Get("/api/dpm/instances", dpmHandler.ListInstances)
			r.Post("/api/dpm/instances", dpmHandler.AddInstance)
			r.Delete("/api/dpm/instances/{id}", dpmHandler.DeleteInstance)
			r.Get("/api/dpm/status", dpmHandler.GetStatus)
			r.Get("/api/dpm/instances/{id}/queries", dpmHandler.GetQueries)
			r.Get("/api/dpm/instances/{id}/metrics", dpmHandler.GetMetricsHistory)
			r.Post("/api/dpm/instances/{id}/check", dpmHandler.TriggerCheck)
		}

		// Synthetic
		if appCtx.SyntheticStore != nil && appCtx.SyntheticChecker != nil {
			synthHandler := handler.NewSyntheticHandler(appCtx.SyntheticStore, appCtx.SyntheticChecker)
			r.Get("/api/synthetic/monitors", synthHandler.ListMonitors)
			r.Post("/api/synthetic/monitors", synthHandler.AddMonitor)
			r.Put("/api/synthetic/monitors/{id}", synthHandler.UpdateMonitor)
			r.Delete("/api/synthetic/monitors/{id}", synthHandler.DeleteMonitor)
			r.Get("/api/synthetic/monitors/{id}/history", synthHandler.GetHistory)
			r.Post("/api/synthetic/monitors/{id}/check", synthHandler.TriggerCheck)
			r.Get("/api/synthetic/status", synthHandler.GetStatus)
		}

		// Agents (Admin)
		// 서버 추가 — 일회용 등록 토큰 발급 (키는 에이전트가 토큰으로 직접 받아 관리자도 원문을 보지 않음)
		r.With(auth.RequireAdmin).Post("/api/agent/enroll-tokens", agentHandler.IssueEnrollToken)
		r.With(auth.RequireAdmin).Get("/api/agents", agentHandler.List)
		r.With(auth.RequireAdmin).Post("/api/agents/{id}/status", agentHandler.UpdateStatus)
		r.With(auth.RequireAdmin).Delete("/api/agents/{id}", agentHandler.Delete)

		// 월간 보고서
		r.Get("/api/report/preview", reportHandler.Preview)
		r.Post("/api/report/send", reportHandler.Send)

		// LLM (로그 설명 + 알림 요약 + 챗봇)
		r.Get("/api/llm/status", llmHandler.Status)
		r.Get("/api/llm/models", llmHandler.Models)
		r.With(auth.RequireAdmin).Put("/api/llm/model", llmHandler.SetModel)
		r.Post("/api/llm/explain", llmHandler.ExplainLog)
		r.Post("/api/llm/summary", llmHandler.SummarizeAlerts)
		r.Post("/api/chat", llmHandler.Chat)

		// 로그 인사이트 (LLM 자동 분석 결과 조회)
		insightHandler := handler.NewInsightHandler(appCtx.LogInsightStore)
		if appCtx.LogInsightWorker != nil {
			insightHandler.Health = appCtx.LogInsightWorker.Health
		}
		r.Get("/api/insights/status", insightHandler.Status)
		r.Get("/api/insights/list", insightHandler.List)
		r.Get("/api/insights/by-template", insightHandler.ByTemplate)

		// 감사 로그 (ISMS-P 변경 추적)
		auditHandler := handler.NewAuditHandler(appCtx.AuditStore)
		r.With(auth.RequireAdmin).Get("/api/audit", auditHandler.List)
		r.With(auth.RequireAdmin).Get("/api/audit/export", auditHandler.Export)

		// Log Rules (Admin) — CRUD + 통계
		if appCtx.DBPool != nil && appCtx.RulesEngine != nil {
			rulesHandler := handler.NewRulesHandler(appCtx.DBPool, appCtx.RulesEngine)
			r.Get("/api/log-rules", rulesHandler.List)
			r.Post("/api/log-rules", rulesHandler.Create)
			r.Put("/api/log-rules/{id}", rulesHandler.Update)
			r.Post("/api/log-rules/{id}/toggle", rulesHandler.Toggle)
			r.Delete("/api/log-rules/{id}", rulesHandler.Delete)
			r.Get("/api/log-rules/stats", rulesHandler.MatchStats)
			r.Get("/api/log-rules/stats/detailed", rulesHandler.MatchStatsDetailed)
		}
	})

	// Log Ingest (Agent Key Auth)
	if appCtx.LogStore != nil {
		logIngestHandler := handler.NewLogHandler(appCtx.LogStore, appCtx.LogAnnotationStore, appCtx.AgentStore, legacyKey, appCtx.RulesEngine, appCtx.LogRuleMatchStore, checker.SendAlert)
		r.Post("/api/logs/ingest", logIngestHandler.Ingest)
	}

	return r
}
