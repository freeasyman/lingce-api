package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/freeasyman/lingce-api/internal/audit"
	"github.com/freeasyman/lingce-api/internal/auth"
	"github.com/freeasyman/lingce-api/internal/badge"
	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/complianceguard"
	"github.com/freeasyman/lingce-api/internal/compliancepermission"
	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/freeasyman/lingce-api/internal/content"
	"github.com/freeasyman/lingce-api/internal/customer"
	"github.com/freeasyman/lingce-api/internal/dashboard"
	"github.com/freeasyman/lingce-api/internal/dealexpert"
	"github.com/freeasyman/lingce-api/internal/dealexpertpermission"
	"github.com/freeasyman/lingce-api/internal/dealexpush"
	"github.com/freeasyman/lingce-api/internal/dealintervention"
	"github.com/freeasyman/lingce-api/internal/department"
	"github.com/freeasyman/lingce-api/internal/employee"
	"github.com/freeasyman/lingce-api/internal/emrpermission"
	"github.com/freeasyman/lingce-api/internal/emrprocess"
	"github.com/freeasyman/lingce-api/internal/emrquality"
	"github.com/freeasyman/lingce-api/internal/emrrealtime"
	"github.com/freeasyman/lingce-api/internal/emrrecord"
	"github.com/freeasyman/lingce-api/internal/emrscore"
	"github.com/freeasyman/lingce-api/internal/emrtemplate"
	"github.com/freeasyman/lingce-api/internal/externaldata"
	"github.com/freeasyman/lingce-api/internal/followup"
	"github.com/freeasyman/lingce-api/internal/followuppermission"
	"github.com/freeasyman/lingce-api/internal/his"
	"github.com/freeasyman/lingce-api/internal/institutionreport"
	"github.com/freeasyman/lingce-api/internal/knowledge"
	"github.com/freeasyman/lingce-api/internal/manual"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/mobile"
	"github.com/freeasyman/lingce-api/internal/opportunityalert"
	"github.com/freeasyman/lingce-api/internal/opsdashboard"
	"github.com/freeasyman/lingce-api/internal/organization"
	"github.com/freeasyman/lingce-api/internal/patientops"
	"github.com/freeasyman/lingce-api/internal/product"
	"github.com/freeasyman/lingce-api/internal/rbac"
	"github.com/freeasyman/lingce-api/internal/readmark"
	"github.com/freeasyman/lingce-api/internal/recording"
	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/internal/sandbox"
	"github.com/freeasyman/lingce-api/internal/splitdemo"
	"github.com/freeasyman/lingce-api/internal/store"
	"github.com/freeasyman/lingce-api/internal/support"
	"github.com/freeasyman/lingce-api/internal/sysconfig"
	"github.com/freeasyman/lingce-api/internal/tenant"
	"github.com/freeasyman/lingce-api/internal/testcleanup"
	"github.com/freeasyman/lingce-api/internal/watch"
	wecomdelegated "github.com/freeasyman/lingce-api/internal/wecomv2/delegated"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/freeasyman/lingce-api/pkg/oss"
	"github.com/freeasyman/lingce-api/pkg/sms"
)

var (
	version     = "1.3.1"
	gitSHA      = "unknown"
	buildTime   = "unknown"
	releaseNote = "API单体治理重大更新：统一租户访问模型，收口路由鉴权、租户隔离与服务层边界校验"
)

func main() {
	setupLogger("info")

	configPath := flag.String("config", "./configs/dev.toml", "path to TOML config file")
	migrateOnly := flag.Bool("migrate-only", false, "apply historical database migrations and exit")
	migrationVersions := flag.String("migration-versions", "", "comma-separated exact migration versions to apply (release allowlist)")
	convergeOnly := flag.Bool("converge-only", false, "apply the audited target-state convergence script and exit")
	verifyConvergence := flag.Bool("verify-convergence", false, "verify the audited target-state convergence and exit")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("failed to load configuration", "error", err)
		os.Exit(1)
	}

	setupLogger(cfg.Log.Level)
	slog.Info("starting lingce-api",
		"version", version,
		"release_note", releaseNote,
		"env", cfg.App.Env,
		"config", *configPath,
		"db_host", cfg.Database.Host,
		"db_name", cfg.Database.Name,
		"db_user", cfg.Database.User,
	)

	ctx := context.Background()
	pool, err := store.NewPostgresPool(ctx, cfg.Database.DSN(), cfg.Database.MaxConns, cfg.Database.MinConns)
	if err != nil {
		slog.Error("failed to create database pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	middleware.SetAuthValidationPool(pool)
	// 门户入口的产品 API 同时校验员工级产品权限（员工产品矩阵）。
	contractToEmployeeProduct := map[string]string{
		"tingxie": "emr",
		"suifang": "followup",
		"huoke":   "content",
		"yingke":  "deal-expert",
		"kehu":    "patient-operations",
		"hegui":   "compliance",
	}
	middleware.SetEmployeeProductAccessChecker(func(ctx context.Context, tenantID, employeeID int64, contractCode string) (bool, error) {
		productCode, ok := contractToEmployeeProduct[contractCode]
		if !ok {
			return true, nil
		}
		_, items, err := rbac.EffectiveEmployeeProducts(ctx, pool, tenantID, employeeID)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if item.ProductCode == productCode {
				return item.Enabled, nil
			}
		}
		return false, nil
	})
	router.SetOpsMenuCodeResolver(func(ctx context.Context, adminID int64) ([]string, error) {
		var codes []string
		err := pool.QueryRow(ctx, `SELECT COALESCE(menu_codes, '{}') FROM operations_admins WHERE id = $1 AND deleted_at IS NULL`, adminID).Scan(&codes)
		if err != nil {
			return nil, err
		}
		return codes, nil
	})

	if *convergeOnly || *verifyConvergence {
		if strings.EqualFold(cfg.Schema.Mode, "history") {
			slog.Error("convergence mode requires schema.mode=baseline")
			os.Exit(1)
		}
		if strings.TrimSpace(cfg.Schema.BaselineVersion) == "" || strings.TrimSpace(cfg.Schema.ConvergenceFile) == "" {
			slog.Error("baseline version and convergence file are required")
			os.Exit(1)
		}
		if *convergeOnly {
			slog.Info("applying audited schema convergence", "version", cfg.Schema.BaselineVersion, "file", cfg.Schema.ConvergenceFile)
			if err := store.ApplyConvergence(ctx, pool, cfg.Schema.BaselineVersion, cfg.Schema.ConvergenceFile); err != nil {
				slog.Error("failed to apply schema convergence", "error", err)
				os.Exit(1)
			}
		} else {
			slog.Info("verifying audited schema convergence", "version", cfg.Schema.BaselineVersion, "file", cfg.Schema.ConvergenceFile)
			if err := store.CheckConvergence(ctx, pool, cfg.Schema.BaselineVersion, cfg.Schema.ConvergenceFile); err != nil {
				slog.Error("failed to verify schema convergence", "error", err)
				os.Exit(1)
			}
		}
		slog.Info("schema convergence complete")
		return
	}

	if *migrateOnly {
		slog.Info("applying schema migrations")
		if strings.TrimSpace(*migrationVersions) != "" {
			if err := store.ApplySchemaMigrationsForVersions(ctx, pool, *migrationVersions, cfg.Schema.MaxMigrationVersion); err != nil {
				slog.Error("failed to apply schema migration allowlist", "error", err)
				os.Exit(1)
			}
		} else if strings.EqualFold(cfg.Schema.Mode, "baseline") {
			if err := store.ApplySchemaMigrationsAfter(ctx, pool, cfg.Schema.BaselineVersion, cfg.Schema.MaxMigrationVersion); err != nil {
				slog.Error("failed to apply schema migrations after baseline", "error", err)
				os.Exit(1)
			}
		} else if err := store.ApplySchemaMigrations(ctx, pool, cfg.Schema.MaxMigrationVersion); err != nil {
			slog.Error("failed to apply schema migrations", "error", err)
			os.Exit(1)
		}
		slog.Info("applying compatibility migrations")
		if err := store.ApplyCompatMigrations(ctx, pool); err != nil {
			slog.Error("failed to apply compatibility migrations", "error", err)
			os.Exit(1)
		}
		slog.Info("database migrations complete")
		return
	}

	if strings.EqualFold(cfg.Schema.Mode, "baseline") {
		slog.Info("checking schema convergence", "version", cfg.Schema.BaselineVersion)
		if err := store.CheckConvergence(ctx, pool, cfg.Schema.BaselineVersion, cfg.Schema.ConvergenceFile); err != nil {
			slog.Error("failed to verify schema convergence", "error", err)
			os.Exit(1)
		}
	} else {
		slog.Info("checking schema migrations")
		if err := store.CheckSchemaMigrations(ctx, pool, cfg.Schema.MaxMigrationVersion); err != nil {
			slog.Error("failed to verify schema migrations", "error", err)
			os.Exit(1)
		}
	}
	slog.Info("checking compatibility migrations")
	if err := store.CheckCompatMigrations(ctx, pool); err != nil {
		slog.Error("failed to verify compatibility migrations", "error", err)
		os.Exit(1)
	}
	slog.Info("database migrations ready")

	// Setup HTTP router
	mux := http.NewServeMux()
	testcleanup.NewHandler(pool).RegisterRoutes(mux)

	// Health check endpoint
	healthHandler := func(w http.ResponseWriter, r *http.Request) {
		httputil.WriteSuccess(w, map[string]string{
			"status":  "ok",
			"version": version,
		})
	}
	mux.HandleFunc("GET /healthz", healthHandler)
	mux.HandleFunc("GET /api/v1/healthz", healthHandler)

	// Version endpoint
	versionHandler := func(w http.ResponseWriter, r *http.Request) {
		httputil.WriteSuccess(w, map[string]string{
			"service":      "lingce-api",
			"version":      version,
			"release_note": releaseNote,
			"git_sha":      gitSHA,
			"build_time":   buildTime,
		})
	}
	mux.HandleFunc("GET /version", versionHandler)
	mux.HandleFunc("GET /api/v1/version", versionHandler)

	// Register module routes
	authStore := auth.NewStore(pool)
	smsClient := sms.NewAliyunClient(
		cfg.Aliyun.AccessKeyID,
		cfg.Aliyun.AccessKeySecret,
		cfg.Aliyun.SMSSignName,
		cfg.Aliyun.SMSTemplateCode,
	)
	authService := auth.NewService(authStore, smsClient, cfg.JWT.Secret, cfg.JWT.ExpiryHours)
	authService.SetTestCaptchaBypass(cfg.App.Env, cfg.App.TestCaptchaCode)
	authHandler := auth.NewHandler(authService)
	authHandler.RegisterRoutes(mux, cfg.JWT.Secret, pool)

	// Private onboarding manual: served from API data, never from web public assets.
	manualDataDir := strings.TrimSpace(os.Getenv("LINGCE_MANUAL_DATA_DIR"))
	if manualDataDir == "" {
		manualDataDir = "./data/manual"
	}
	manual.NewHandler(manualDataDir).RegisterRoutes(mux, cfg.JWT.Secret)

	// Register tenant/sysconfig modules
	tenantStore := tenant.NewStore(pool)
	sysconfigStore := sysconfig.NewStore(pool)
	sysconfigService := sysconfig.NewService(sysconfigStore)
	if fixedCount, err := tenantStore.RealignTrialTenantValidity(ctx); err != nil {
		slog.Error("failed to realign trial tenant validity", "error", err)
		os.Exit(1)
	} else if fixedCount > 0 {
		slog.Info("realigned trial tenant validity", "tenants", fixedCount)
	}

	tenantService := tenant.NewService(tenantStore, sysconfigService)
	tenantHandler := tenant.NewHandler(tenantService)
	tenantHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register organization module
	orgStore := organization.NewStore(pool, tenantStore)
	orgService := organization.NewService(orgStore, tenantStore)
	orgHandler := organization.NewHandler(orgService)
	orgHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register department module
	deptStore := department.NewStore(pool)
	deptService := department.NewService(deptStore)
	deptHandler := department.NewHandler(deptService)
	deptHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register knowledge module
	kbStore := knowledge.NewStore(pool)
	kbService := knowledge.NewService(kbStore)
	kbHandler := knowledge.NewHandler(kbService)
	kbHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	readmark.NewHandler(pool).RegisterRoutes(mux, cfg.JWT.Secret)

	productStore := product.NewStore(pool)
	productService := product.NewService(productStore)
	productHandler := product.NewHandler(productService)
	productHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register employee module
	empStore := employee.NewStore(pool)
	empService := employee.NewService(empStore)
	empHandler := employee.NewHandler(empService)
	empHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	emrPermissionStore := emrpermission.NewStore(pool)
	emrPermissionService := emrpermission.NewService(emrPermissionStore)
	followupPermissionService := followuppermission.NewService(pool)
	followupPermissionHandler := followuppermission.NewHandler(followupPermissionService)
	followupPermissionHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	emrTemplateStore := emrtemplate.NewStore(pool)
	emrTemplateService := emrtemplate.NewService(emrTemplateStore)
	if err := emrTemplateService.EnsureBuiltin(ctx); err != nil {
		slog.Error("failed to ensure builtin EMR template", "error", err)
		os.Exit(1)
	}
	emrTemplateHandler := emrtemplate.NewHandler(emrTemplateService, emrPermissionService)
	emrTemplateHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	emrProcessStore := emrprocess.NewStore(pool)
	emrProcessService := emrprocess.NewService(emrProcessStore)
	emrProcessHandler := emrprocess.NewHandler(emrProcessService, emrPermissionService)
	emrProcessHandler.RegisterRoutes(mux, cfg.JWT.Secret)
	emrQualityStore := emrquality.NewStore(pool)
	llmClient := llmgateway.NewClient(cfg.External.LLMGatewayURL, cfg.External.LLMGatewayAPIKey)
	emrQualityService := emrquality.NewService(emrQualityStore, llmClient)
	emrQualityQueryHandler := emrquality.NewQueryHandler(emrQualityStore, emrPermissionService)
	emrQualityQueryHandler.RegisterRoutes(mux, cfg.JWT.Secret)
	emrScoreStore := emrscore.NewStore(pool)
	emrScoreService := emrscore.NewService(emrScoreStore)
	emrScoreHandler := emrscore.NewHandler(emrScoreService, emrPermissionService)
	emrScoreHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	emrRecordStore := emrrecord.NewStore(pool)
	emrRecordService := emrrecord.NewService(emrRecordStore, emrProcessService, emrQualityService)
	emrInternalHandler := emrrecord.NewInternalHandler(pool, llmClient, emrProcessService)
	emrInternalHandler.RegisterRoutes(mux, cfg.External.InternalWorkerToken)
	emrRecordHandler := emrrecord.NewHandler(emrRecordService, emrPermissionService, emrInternalHandler)
	emrRecordHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// 经营体检报告（运营控制台：生成 / 审核 / 渲染 PDF）
	institutionReportService := institutionreport.NewService(pool, llmClient, os.Getenv("CHROME_BIN"))
	institutionreport.NewHandler(institutionReportService).RegisterRoutes(mux, cfg.JWT.Secret)
	// 到期自动扫描：仅 dev 与 prod 的正式实例启用，每天 00:00 触发一次
	if cfg.App.Env == "dev" || cfg.App.Env == "prod" {
		institutionReportService.StartScheduler(ctx)
	}

	complianceGuardModule := complianceguard.NewModule(pool, llmClient)
	compliancePermissionModule := compliancepermission.NewModule(pool)
	compliancePermissionModule.RegisterRoutes(mux, cfg.JWT.Secret)
	complianceGuardModule.SetPermissionService(compliancePermissionModule.Service())
	// 调试分析接口只校验 JWT、不校验租户与权限：生产环境不注册（404）。
	complianceGuardModule.SetAppEnv(cfg.App.Env)
	complianceGuardModule.RegisterRoutes(mux, cfg.JWT.Secret, cfg.External.InternalWorkerToken)
	var ossClient *oss.Client
	if cfg.Aliyun.OSSEndpoint != "" && cfg.Aliyun.OSSBucket != "" {
		var err error
		ossClient, err = oss.NewClient(
			cfg.Aliyun.OSSEndpoint,
			cfg.Aliyun.AccessKeyID,
			cfg.Aliyun.AccessKeySecret,
			cfg.Aliyun.OSSBucket,
			cfg.Aliyun.OSSPublicBaseURL,
		)
		if err != nil {
			slog.Warn("failed to create OSS client", "error", err)
		}
	}

	opportunityAlertStore := opportunityalert.NewStore(pool)
	delegatedWeComModule := wecomdelegated.NewModule(pool, cfg.WeCom, cfg.JWT.Secret, cfg.JWT.ExpiryHours)
	opportunityAlertService := opportunityalert.NewService(opportunityAlertStore, delegatedWeComModule.MessageSender(), cfg.External.EmployeeWebBaseURL)
	go opportunityAlertService.StartEscalationLoop(ctx, 30*time.Second)
	opportunityAlertHandler := opportunityalert.NewHandler(opportunityAlertService)
	opportunityAlertHandler.RegisterConfigRoutes(mux, cfg.JWT.Secret)
	opportunityAlertHandler.RegisterMobileRoutes(mux, cfg.JWT.Secret)
	opportunityAlertHandler.RegisterInternalRoutes(mux, cfg.External.InternalWorkerToken)

	dealExpertStore := dealexpert.NewStore(pool)
	dealExpertHandler := dealexpert.NewHandler(dealexpert.NewService(dealExpertStore), pool)
	dealExpertGenerator := dealexpert.NewConsultationAnalysisGenerator(pool, llmClient, slog.Default())
	// 赢客专家实时提醒（短信干跑 + 邮件提醒）：短链解析、推送事件与邮件路由共用同一 Service。
	dealPushService := dealexpush.NewServiceWithEmail(pool, cfg.Deal.Push, cfg.Deal.Email, cfg.External.TicketNotify, slog.Default())
	dealPushService.SetSender(dealexpush.NewAliyunTemplateSender(smsClient))
	dealExpertGenerator.SetPushNotifier(dealPushService)
	dealExpertHandler.SetConsultationAnalysisGenerator(dealExpertGenerator)
	dealExpertHandler.SetShareLinkBase(cfg.Deal.Push.ShortLinkBase)
	dealExpertHandler.RegisterInternalRoutes(mux, cfg.External.InternalWorkerToken)
	dealExpertHandler.RegisterUserRoutes(mux, cfg.JWT.Secret)

	// 赢客专家访问权限：角色/能力配置与菜单守卫数据源。
	dealExpertPermissionModule := dealexpertpermission.NewModule(pool)
	dealExpertPermissionModule.RegisterRoutes(mux, cfg.JWT.Secret)

	// 推送/邮件事件与短链解析；短信保持 enabled=false/dry_run=true，邮件默认关闭。
	dealPushModule := dealexpush.NewModuleWithService(dealPushService)
	dealPushModule.RegisterRoutes(mux, cfg.JWT.Secret)
	go dealexpush.StartEmailRetentionWorker(context.Background(), pool, 24*time.Hour)

	// 介入信号：Web 工作台「待我处理」与 H5「待介入」共用数据源。
	dealInterventionModule := dealintervention.NewModule(pool)
	dealInterventionModule.RegisterRoutes(mux, cfg.JWT.Secret)

	// HIS：灵策门诊系统（P1 标准诊疗闭环）。设计基线：lingce-web/docs/his。
	hisModule := his.NewModule(pool, emrRecordService)
	hisModule.RegisterRoutes(mux, cfg.JWT.Secret, cfg.External.InternalWorkerToken)

	externalDataHandler := externaldata.NewHandler(pool, cfg.External.ExternalDataTenantID, emrRecordService)
	externalDataToken := cfg.External.ExternalDataInternalToken
	if strings.TrimSpace(externalDataToken) == "" {
		externalDataToken = cfg.External.InternalWorkerToken
	}
	externalDataHandler.RegisterRoutes(mux, externalDataToken)

	// Register medical recording module
	recStore := recording.NewStore(pool)
	recService := recording.NewService(
		recStore,
		empStore,
		cfg.External.RecordingWorkerURL,
		cfg.External.RecordingWorkerToken,
		cfg.External.LingceWorkerURL,
		cfg.External.LingceWorkerToken,
		cfg.Recording.ResetCodeDictionaryPath,
		llmClient,
		opportunityAlertService,
	)
	// 赢客专家新分析成功落库后，立即把 golden_quotes 写成 benchmark_clips 候选（pending，人工收录）。
	dealExpertGenerator.SetGoldenQuoteCandidateHook(recService.GenerateGoldenQuoteCandidatesForRecording)
	// 随访邮件提醒：复用赢客专家的 SMTP 通道与 send 能力；[followup.email] 只管开关、干跑与发件人。
	recService.SetFollowupEmailConfig(cfg.Followup.Email, cfg.Deal.Email, cfg.External.TicketNotify)
	followupAPIURL := strings.TrimRight(strings.TrimSpace(cfg.External.FollowupAPIURL), "/")
	if followupAPIURL == "" {
		followupAPIURL = "http://127.0.0.1:" + cfg.Server.Port
	}
	emrRealtimeService := emrrealtime.NewService(pool, emrRecordService, recService, emrPermissionService, cfg.External.LLMGatewayURL, cfg.External.LLMGatewayAPIKey, llmClient, ossClient, emrInternalHandler)
	// Enable only after followup accepts realtime encounters and deduplicates recordings.
	if cfg.External.EMRFollowupDeliveryEnabled {
		emrRealtimeService.ConfigureFollowupDelivery(followupAPIURL, cfg.External.InternalWorkerToken)
	}
	complianceAPIURL := strings.TrimRight(strings.TrimSpace(cfg.External.ComplianceAPIURL), "/")
	if complianceAPIURL == "" {
		complianceAPIURL = "http://127.0.0.1:" + cfg.Server.Port
	}
	// Realtime microphone recordings skip Worker, so EMR submits their final
	// transcript to the internal compliance endpoint after persistence.
	emrRealtimeService.ConfigureComplianceDelivery(complianceAPIURL, cfg.External.InternalWorkerToken)
	// 实时接诊失联/超时清理：首次同步执行，之后每分钟扫描；历史 ended_at IS NULL
	// 的残留也会被收敛并写审计。
	emrRealtimeService.StartRealtimeSessionSweeper(context.Background())
	emrInternalHandler.SetResultBinder(emrRealtimeService)
	emrRealtimeHandler := emrrealtime.NewHandler(emrRealtimeService, emrPermissionService)
	emrRealtimeHandler.RegisterRoutes(mux, cfg.JWT.Secret)
	recHandler := recording.NewHandler(recService, cfg.Recording.PlayURLRequireOwnedMedia, recording.RecordingOSSConfig{
		Endpoint:        cfg.Aliyun.OSSEndpoint,
		Bucket:          cfg.Aliyun.OSSBucket,
		AccessKeyID:     cfg.Aliyun.AccessKeyID,
		AccessKeySecret: cfg.Aliyun.AccessKeySecret,
		PublicBaseURL:   cfg.Aliyun.OSSPublicBaseURL,
	})
	recHandler.SetFollowupPermissionService(followupPermissionService)
	recHandler.SetPool(pool)
	recHandler.SetWatchUploadHook(func(ctx context.Context, deviceID int64) {
		watch.EvaluatePendingCheck(ctx, pool, deviceID)
	})
	recHandler.RegisterRoutes(mux, cfg.JWT.Secret)
	mobileService := mobile.NewService(pool, recService)
	mobileHandler := mobile.NewHandler(mobileService)
	mobileHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register sysconfig module
	sysconfigHandler := sysconfig.NewHandler(sysconfigService)
	sysconfigHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register rbac module
	rbacStore := rbac.NewStore(pool)
	rbacService := rbac.NewService(rbacStore)
	rbacHandler := rbac.NewHandler(rbacService)
	rbacHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register support module
	supportStore := support.NewStore(pool)
	supportService := support.NewService(supportStore, llmClient)
	emrPermissionHandler := emrpermission.NewHandler(emrPermissionService, supportService)
	emrPermissionHandler.RegisterRoutes(mux, cfg.JWT.Secret)
	supportHandler := support.NewHandler(supportService)
	supportHandler.RegisterRoutes(mux, cfg.JWT.Secret)
	supportHandler.RegisterInternalRoutes(mux, cfg.External.InternalWorkerToken)

	opsDashboardHandler := opsdashboard.NewHandler(pool)
	opsDashboardHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	splitDemoRunStore := splitdemo.NewRunStore("")
	splitDemoAnnotationStore := splitdemo.NewAnnotationStore("")
	splitDemoSyntheticStore := splitdemo.NewSyntheticStore("")
	splitDemoStore := splitdemo.NewStore(pool, splitDemoRunStore, splitDemoAnnotationStore, splitDemoSyntheticStore)
	splitDemoClient := splitdemo.NewClient(cfg.DashScope.BaseURL, cfg.DashScope.APIKey)
	splitDemoService := splitdemo.NewService(splitDemoStore, splitDemoClient)
	splitDemoHandler := splitdemo.NewHandler(splitDemoService)
	splitDemoHandler.RegisterRoutes(mux)

	// Register customer module
	customerStore := customer.NewStore(pool)
	customerService := customer.NewService(customerStore)
	customerHandler := customer.NewHandler(customerService)
	customerHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register badge module
	badgeStore := badge.NewStore(pool, badge.OSSConfig{
		Endpoint:        cfg.Aliyun.OSSEndpoint,
		Bucket:          cfg.Aliyun.OSSBucket,
		AccessKeyID:     cfg.Aliyun.AccessKeyID,
		AccessKeySecret: cfg.Aliyun.AccessKeySecret,
		PublicBaseURL:   cfg.Aliyun.OSSPublicBaseURL,
	})
	ticketNotifier := badge.NewTicketEmailNotifier(
		cfg.External.TicketNotify.SMTPHost,
		cfg.External.TicketNotify.SMTPPort,
		cfg.External.TicketNotify.SMTPUser,
		cfg.External.TicketNotify.SMTPPass,
		cfg.External.TicketNotify.From,
		cfg.External.TicketNotify.To,
	)
	if ticketNotifier == nil {
		slog.Warn("badge ticket email notifier disabled", "missing", badge.MissingTicketEmailNotifierFields(
			cfg.External.TicketNotify.SMTPHost,
			cfg.External.TicketNotify.SMTPPort,
			cfg.External.TicketNotify.SMTPUser,
			cfg.External.TicketNotify.SMTPPass,
			cfg.External.TicketNotify.From,
			cfg.External.TicketNotify.To,
		))
	} else {
		slog.Info("badge ticket email notifier enabled",
			"smtp_host", cfg.External.TicketNotify.SMTPHost,
			"smtp_port", cfg.External.TicketNotify.SMTPPort,
			"from", cfg.External.TicketNotify.From,
			"to", cfg.External.TicketNotify.To)
	}
	badgeService := badge.NewServiceWithMiddleware(
		badgeStore,
		empStore,
		cfg.External.BadgeMiddlewareURL,
		cfg.External.BadgeMiddlewareToken,
		cfg.External.LingceWorkerURL,
		cfg.External.LingceWorkerToken,
		ticketNotifier,
	)
	badgeService.SetBadgeSessionBinder(emrRealtimeService)
	if cfg.External.LingceWorkerURL == "" {
		slog.Warn("badge callback worker target is not configured; audio callback enqueue will be disabled", "expected_env", "LINGCE_WORKER_URL")
	} else {
		slog.Info("badge callback worker target configured",
			"worker_url", cfg.External.LingceWorkerURL,
			"token_configured", strings.TrimSpace(cfg.External.LingceWorkerToken) != "")
	}
	badgeHandler := badge.NewHandler(badgeService)
	badgeHandler.SetCallbackGatewayToken(cfg.External.BadgeCallbackGatewayToken)
	badgeHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register watch device module (watch is a device_type in the badge ledger)
	watchHandler := watch.NewHandler(pool)
	watchHandler.SetUnbindFunc(func(ctx context.Context, deviceID, operatorID int64) error {
		return badgeService.RebuildReclaimBadgeDevice(ctx, deviceID, "unbind", operatorID, "")
	})
	ghToken := cfg.Watch.GitHubToken
	if ghToken == "" {
		ghToken = os.Getenv("GITHUB_TOKEN") // 部署时可用环境变量提供只读 token
	}
	watchHandler.SetGitHubSync(watch.GitHubConfig{
		Owner: cfg.Watch.GitHubOwner,
		Repo:  cfg.Watch.GitHubRepo,
		Token: ghToken,
		API:   cfg.Watch.GitHubAPI,
	})
	watchHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	// Register content module
	contentStore := content.NewStore(pool)
	contentService := content.NewService(contentStore, llmClient, ossClient)
	contentService.SetSearchAPIKey(cfg.External.DeepSeekSearchAPIKey)
	// 出图样式开关：CONTENT_STYLE_ENABLED_TENANTS="4,5" 白名单；"*"/空=全开；"none"=全关。
	// 默认全开；白名单/黑名单都是可选的运维手段。
	contentService.SetStyleEnabledTenants(os.Getenv("CONTENT_STYLE_ENABLED_TENANTS"))
	contentService.SetStyleDisabledTenants(os.Getenv("CONTENT_STYLE_DISABLED_TENANTS"))
	contentHandler := content.NewHandler(contentService)
	contentHandler.RegisterRoutes(mux, cfg.JWT.Secret)
	// 残留生成状态清理：只清"超过 5 分钟没有任何更新"的记录，
	// 避免多实例/临时进程启动时误伤正在生成的任务（2026-12-14 事故）。
	// 启动时清一次，之后每分钟清一次。
	go func() {
		if n, err := contentService.RecoverStaleGeneration(context.Background()); err != nil {
			slog.Warn("recover stale generation failed", "error", err)
		} else if n > 0 {
			slog.Info("recovered stale generation status", "rows", n)
		}
	}()
	contentService.StartGenerationReaper(context.Background())

	// Content-center external analysis contract. The Worker (or another
	// external producer) pushes analysis here; this module never reads or
	// mutates Worker, follow-up, EMR or deal-expert tables.
	// 兜底租户缺失不再致命（信号自带 tenant_id 时链路仍可工作），但必须在启动日志里
	// 显性暴露：生产曾因漏配该项导致洞察静默断流 5 周。
	if cfg.External.ContentAnalysisTenantID <= 0 {
		slog.Warn("content_analysis_tenant_id is not configured; content insight signals without tenant_id (or unknown recording) will be rejected",
			"env", cfg.App.Env)
	}
	contentExternalHandler := content.NewExternalHandler(pool, cfg.External.ContentAnalysisTenantID, contentService)
	contentExternalHandler.RegisterInternalRoutes(mux, cfg.External.InternalWorkerToken)

	// Register sandbox transfer module
	sandboxService := sandbox.NewService(pool, ossClient, cfg.External.LingceWorkerURL, cfg.External.LingceWorkerToken)
	sandboxHandler := sandbox.NewHandler(sandboxService)
	sandboxHandler.RegisterRoutes(mux, cfg.JWT.Secret)

	delegatedWeComModule.RegisterRoutes(mux, cfg.JWT.Secret, pool, cfg.External.InternalWorkerToken)

	// Register followup worker module
	followupModule := followup.NewModule(llmClient, pool)
	followupModule.RegisterRoutes(mux, cfg.External.InternalWorkerToken)

	// Register patient operations screenshot analysis. The module calls only the
	// private LLM gateway; it never accesses DashScope directly.
	patientOpsModule := patientops.NewModule(pool, llmClient)
	patientOpsModule.RegisterRoutes(mux, cfg.JWT.Secret, cfg.External.InternalWorkerToken)

	// Register billing module (计费缴费 MVP：价目表 / 租户额度 / 额度流水查询)
	billingModule := billing.NewModule(pool)
	billingModule.RegisterRoutes(mux, cfg.JWT.Secret, cfg.External.InternalWorkerToken)
	// 计费到期处理（E3）：无统一调度器，goroutine + 24h ticker，启动先跑一次。
	go billingModule.StartExpiryWorker(context.Background(), 24*time.Hour)
	// 听写病历接入计费：草稿生成扣 record+hour，提交新跑完整质控扣 round。
	emrRecordService.UseBilling(billingModule.Service())
	emrInternalHandler.UseBilling(billingModule.Service())
	// 医生我与患者分析/沟通复盘（SEGUE）产品侧后台任务：EMR 草稿生成后入队，
	// 独立重试；不重启 Worker 旧基础分析链路。
	emrInternalHandler.StartDoctorPatientAnalysisJobs(context.Background())
	// 客户总监接入计费：录音分析扣 hour，截图解读扣 shot，建议动作扣 record，方案内容扣 person。
	patientOpsModule.UseBilling(billingModule.Service())
	// 合规卫士接入计费：沟通合规检查完成扣 hour（入口预检）。
	complianceGuardModule.UseBilling(billingModule.Service())
	// 获客先锋接入计费：需求洞察扣 hour，AI 诊断扣 prompt，文稿 record，图片 shot。
	contentService.UseBilling(billingModule.Service())
	// 赢客专家接入计费：成交分析落库后扣 hour（调模型前额度软闸门）。
	dealExpertGenerator.UseBilling(billingModule.Service())
	// 随访顾问接入计费：随访任务落库后扣 hour（调模型前额度软闸门）。
	followupModule.UseBilling(billingModule.Service())

	// Register dashboard module
	dashboardStore := dashboard.NewStore(pool)
	dashboardService := dashboard.NewService(dashboardStore, recService)
	dashboardHandler := dashboard.NewHandler(dashboardService)
	dashboardHandler.RegisterRoutes(mux, cfg.JWT.Secret, pool)

	// Apply middleware chain（innermost 先包运营跨租户读审计，再包通用中间件）
	handler := middleware.RequestID(
		middleware.Logger(
			middleware.Recovery(
				middleware.CORS(
					audit.NewOpsReadLogger(pool).Middleware(mux),
				),
			),
		),
	)

	// Create HTTP server
	addr := fmt.Sprintf("%s:%s", cfg.Server.Host, cfg.Server.Port)
	server := &http.Server{
		Addr:         addr,
		Handler:      handler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  120 * time.Second,
	}

	// Start server in goroutine
	go func() {
		slog.Info("server listening", "addr", addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	slog.Info("shutting down server...")

	// Graceful shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		slog.Error("server forced to shutdown", "error", err)
	}

	slog.Info("server stopped")
}

func hostFromURLOrDefault(rawURL, fallback string) string {
	value := strings.TrimSpace(rawURL)
	if value == "" {
		return fallback
	}
	if !strings.Contains(value, "://") {
		value = "https://" + value
	}
	parsed, err := url.Parse(value)
	if err != nil || strings.TrimSpace(parsed.Hostname()) == "" {
		return fallback
	}
	return parsed.Hostname()
}

func setupLogger(level string) {
	logLevel := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn", "warning":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	}
	opts := &slog.HandlerOptions{
		Level: logLevel,
	}
	handler := slog.NewJSONHandler(os.Stdout, opts)
	slog.SetDefault(slog.New(handler))
}
