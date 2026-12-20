package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	App       AppConfig       `toml:"app"`
	Server    ServerConfig    `toml:"server"`
	Database  DatabaseConfig  `toml:"database"`
	Schema    SchemaConfig    `toml:"schema"`
	JWT       JWTConfig       `toml:"jwt"`
	Recording RecordingConfig `toml:"recording"`
	Content   ContentConfig   `toml:"content"`
	Deal      DealConfig      `toml:"deal"`
	Followup  FollowupConfig  `toml:"followup"`
	External  ExternalConfig  `toml:"external"`
	DashScope DashScopeConfig `toml:"dashscope"`
	Aliyun    AliyunConfig    `toml:"aliyun"`
	WeCom     WeComConfig     `toml:"wecom"`
	Watch     WatchConfig     `toml:"watch"`
	Log       LogConfig       `toml:"log"`
}

// WatchConfig 是录音设备（手表）模块的配置：固件来源（GitHub Release）。
// 固件只有一个来源：仓库的 GitHub Release；服务端同步后保留所有版本，后台显式选版本。
type WatchConfig struct {
	// GitHubOwner / GitHubRepo 是固件仓库（如 freeasyman/lingce-recorder-watch）。
	GitHubOwner string `toml:"github_owner"`
	GitHubRepo  string `toml:"github_repo"`
	// GitHubToken 是只读仓库用的 token（私有仓库必需；公开仓库可空）。
	GitHubToken string `toml:"github_token"`
	// GitHubAPI 默认 https://api.github.com（测试时可指向 mock）。
	GitHubAPI string `toml:"github_api"`
}

type AppConfig struct {
	Name        string `toml:"name"`
	Env         string `toml:"env"`
	SecretsFile string `toml:"secrets_file"`
	// TestCaptchaCode 仅用于自动化测试：非空且 env=test 时，登录验证码接受这个固定值。
	// 默认空 = 不生效；生产配置绝不设置该字段。
	TestCaptchaCode string `toml:"test_captcha_code"`
}

type ServerConfig struct {
	Port string `toml:"port"`
	Host string `toml:"host"`
}

type DatabaseConfig struct {
	Host     string `toml:"host"`
	Port     int    `toml:"port"`
	Name     string `toml:"name"`
	User     string `toml:"user"`
	Password string `toml:"password"`
	SSLMode  string `toml:"sslmode"`
	MaxConns int32  `toml:"max_conns"`
	MinConns int32  `toml:"min_conns"`
}

type SchemaConfig struct {
	// Mode controls database convergence: history replays versioned development migrations,
	// baseline applies one audited target-state SQL file.
	Mode                string `toml:"mode"`
	MaxMigrationVersion string `toml:"max_migration_version"`
	BaselineVersion     string `toml:"baseline_version"`
	ConvergenceFile     string `toml:"convergence_file"`
}

type JWTConfig struct {
	Secret      string `toml:"secret"`
	ExpiryHours int    `toml:"expiry_hours"`
}

// ContentConfig 内容获客后台分析（录音→洞察→选题）配置。
type ContentConfig struct {
	AnalysisEnabled         *bool `toml:"analysis_enabled"`
	AnalysisIntervalSeconds int   `toml:"analysis_interval_seconds"`
	AnalysisBatch           int   `toml:"analysis_batch"`
}

// AnalysisOn 是否开启自动补齐（默认开启）。
func (c ContentConfig) AnalysisOn() bool {
	return c.AnalysisEnabled == nil || *c.AnalysisEnabled
}

// DealConfig 赢客专家后台分析配置。
// analysis_version 为空表示沿用默认 v200；dev 可显式切到 v210-rc11（v2.1 新流水线）。
// FollowupConfig 随访顾问配置：邮件提醒复用赢客专家同一套发信通道（[deal.email] + secrets），
// 只在这里单独控制开关、干跑与发件人。
type FollowupConfig struct {
	Email DealEmailConfig `toml:"email"`
}

type DealConfig struct {
	AnalysisVersion      string          `toml:"analysis_version"`
	InstantEnabled       bool            `toml:"instant_enabled"`
	ConsultantSMSEnabled bool            `toml:"consultant_sms_enabled"`
	Push                 DealPushConfig  `toml:"push"`
	Email                DealEmailConfig `toml:"email"`
}

// DealPushConfig 分析完成后的实时推送配置。
// 短信按 enabled/dry_run/白名单干跑或真实发送；Expo App 推送在事件生成后直接发送，
// 无需密钥，token 失效时只标记设备，不阻断分析。
type DealPushConfig struct {
	Enabled               bool     `toml:"enabled"`
	DryRun                *bool    `toml:"dry_run"`
	Whitelist             []string `toml:"whitelist"`
	H5BaseURL             string   `toml:"h5_base_url"`
	ShortLinkBase         string   `toml:"short_link_base"`
	SMSSignName           string   `toml:"sms_sign_name"`
	SMSTemplateConsultant string   `toml:"sms_template_consultant"`
	SMSTemplateManager    string   `toml:"sms_template_manager"`
	SMSTemplateFallback   string   `toml:"sms_template_fallback"`
	// ExpoAccessToken 是 Expo Push 的可选 access token；留空表示不使用鉴权头。
	// Expo Push API 本身不需要密钥，只有启用 Enhanced Push Security 时才需要。
	ExpoAccessToken string `toml:"expo_access_token"`
}

// IsDryRun 返回是否干跑：未显式配置时默认 true，保证绝不真实发送。
func (c DealPushConfig) IsDryRun() bool {
	return c.DryRun == nil || *c.DryRun
}

// DealEmailConfig 是赢客专家邮件提醒配置。
// 默认 enabled=false、dry_run=true，只记录投递结果不发信；开启真实发送后仍强制
// 收件人按员工邮箱发送；smtp_* 留空时回退 external.ticket_notify。
type DealEmailConfig struct {
	Enabled  bool   `toml:"enabled"`
	DryRun   *bool  `toml:"dry_run"`
	From     string `toml:"from"`
	LinkBase string `toml:"link_base"`
	SMTPHost string `toml:"smtp_host"`
	SMTPPort int    `toml:"smtp_port"`
	SMTPUser string `toml:"smtp_user"`
	SMTPPass string `toml:"smtp_pass"`
}

// IsDryRun 返回是否干跑：未显式配置时默认 true，保证不会误发邮件。
func (c DealEmailConfig) IsDryRun() bool {
	return c.DryRun == nil || *c.DryRun
}

// DealAnalysisVersion 返回配置的分析版本；未配置时保持 v200。
func (c DealConfig) DealAnalysisVersion() string {
	if version := strings.TrimSpace(c.AnalysisVersion); version != "" {
		return version
	}
	return "v200"
}

type RecordingConfig struct {
	PlayURLRequireOwnedMedia bool   `toml:"play_url_require_owned_media"`
	ResetCodeDictionaryPath  string `toml:"reset_code_dictionary_path"`
}

type ExternalConfig struct {
	LLMGatewayURL    string `toml:"llm_gateway_url"`
	LLMGatewayAPIKey string `toml:"llm_gateway_api_key"`
	// DeepSeekSearchAPIKey 用于 DeepSeek 原生搜索 API（/v1/tools/search），
	// 给"AI 答案可见性"提供真实信源（标题/URL/摘要/日期/权威度）。
	DeepSeekSearchAPIKey       string             `toml:"deepseek_search_api_key"`
	BadgeMiddlewareURL         string             `toml:"badge_middleware_url"`
	BadgeMiddlewareToken       string             `toml:"badge_middleware_token"`
	BadgeCallbackGatewayToken  string             `toml:"badge_callback_gateway_token"`
	RecordingWorkerURL         string             `toml:"recording_worker_url"`
	RecordingWorkerToken       string             `toml:"recording_worker_token"`
	LingceWorkerURL            string             `toml:"lingce_worker_url"`
	LingceWorkerToken          string             `toml:"lingce_worker_token"`
	InternalWorkerToken        string             `toml:"internal_worker_token"`
	ExternalDataTenantID       int64              `toml:"external_data_tenant_id"`
	ContentAnalysisTenantID    int64              `toml:"content_analysis_tenant_id"`
	ExternalDataInternalToken  string             `toml:"external_data_internal_token"`
	FollowupAPIURL             string             `toml:"followup_api_url"`
	EMRFollowupDeliveryEnabled bool               `toml:"emr_followup_delivery_enabled"`
	ComplianceAPIURL           string             `toml:"compliance_api_url"`
	EmployeeWebBaseURL         string             `toml:"employee_web_base_url"`
	TicketNotify               TicketNotifyConfig `toml:"ticket_notify"`
}

type TicketNotifyConfig struct {
	SMTPHost string `toml:"smtp_host"`
	SMTPPort int    `toml:"smtp_port"`
	SMTPUser string `toml:"smtp_user"`
	SMTPPass string `toml:"smtp_pass"`
	From     string `toml:"from"`
	To       string `toml:"to"`
}

type DashScopeConfig struct {
	APIKey  string `toml:"api_key"`
	Model   string `toml:"model"`
	BaseURL string `toml:"base_url"`
}

type AliyunConfig struct {
	AccessKeyID      string `toml:"access_key_id"`
	AccessKeySecret  string `toml:"access_key_secret"`
	SMSSignName      string `toml:"sms_sign_name"`
	SMSTemplateCode  string `toml:"sms_template_code"`
	OSSEndpoint      string `toml:"oss_endpoint"`
	OSSBucket        string `toml:"oss_bucket"`
	OSSPublicBaseURL string `toml:"oss_public_base_url"`
}

type WeComConfig struct {
	APIBaseURL   string              `toml:"api_base_url"`
	SmartBot     WeComSmartBotConfig `toml:"smart_bot"`
	DelegatedApp WeComModeConfig     `toml:"delegated_app"`
	Provider     WeComProviderConfig `toml:"provider"`
}

// WeComSmartBotConfig configures the API-mode smart-bot gateway. Credentials
// are tenant-scoped and must not be placed in the global config file.
type WeComSmartBotConfig struct {
	Enabled  bool   `toml:"enabled"`
	Endpoint string `toml:"endpoint"`
}

type WeComModeConfig struct {
	SuiteID            string              `toml:"suite_id"`
	SuiteSecret        string              `toml:"suite_secret"`
	Token              string              `toml:"token"`
	EncodingAESKey     string              `toml:"encoding_aes_key"`
	CallbackBaseURL    string              `toml:"callback_base_url"`
	InstallRedirectURL string              `toml:"install_redirect_url"`
	InstallAuthType    int                 `toml:"install_auth_type"`
	EnterpriseCallback WeComCallbackConfig `toml:"enterprise_callback"`
}

type WeComCallbackConfig struct {
	Token          string `toml:"token"`
	EncodingAESKey string `toml:"encoding_aes_key"`
}

type WeComProviderConfig struct {
	CorpID string `toml:"corp_id"`
	Secret string `toml:"secret"`
}

type LogConfig struct {
	Level string `toml:"level"`
}

type secretsConfig struct {
	Database  DatabaseSecrets  `toml:"database"`
	JWT       JWTSecrets       `toml:"jwt"`
	External  ExternalSecrets  `toml:"external"`
	DashScope DashScopeSecrets `toml:"dashscope"`
	Aliyun    AliyunSecrets    `toml:"aliyun"`
	WeCom     WeComSecrets     `toml:"wecom"`
	Deal      DealSecrets      `toml:"deal"`
	Watch     WatchSecrets     `toml:"watch"`
}

// WatchSecrets 是录音设备模块的密钥（GitHub 只读 token 放这里，不写进主配置）。
type WatchSecrets struct {
	GitHubToken string `toml:"github_token"`
}

type DealSecrets struct {
	Email DealEmailSecrets `toml:"email"`
}

type DealEmailSecrets struct {
	SMTPHost string `toml:"smtp_host"`
	SMTPPort int    `toml:"smtp_port"`
	SMTPUser string `toml:"smtp_user"`
	SMTPPass string `toml:"smtp_pass"`
	From     string `toml:"from"`
}

type DatabaseSecrets struct {
	Password string `toml:"password"`
}

type JWTSecrets struct {
	Secret string `toml:"secret"`
}

type ExternalSecrets struct {
	LLMGatewayAPIKey          string             `toml:"llm_gateway_api_key"`
	DeepSeekSearchAPIKey      string             `toml:"deepseek_search_api_key"`
	BadgeMiddlewareToken      string             `toml:"badge_middleware_token"`
	BadgeCallbackGatewayToken string             `toml:"badge_callback_gateway_token"`
	RecordingWorkerToken      string             `toml:"recording_worker_token"`
	LingceWorkerToken         string             `toml:"lingce_worker_token"`
	InternalWorkerToken       string             `toml:"internal_worker_token"`
	ExternalDataInternalToken string             `toml:"external_data_internal_token"`
	EmployeeWebBaseURL        string             `toml:"employee_web_base_url"`
	TicketNotify              TicketNotifyConfig `toml:"ticket_notify"`
}

type DashScopeSecrets struct {
	APIKey  string `toml:"api_key"`
	Model   string `toml:"model"`
	BaseURL string `toml:"base_url"`
}

type AliyunSecrets struct {
	AccessKeyID     string `toml:"access_key_id"`
	AccessKeySecret string `toml:"access_key_secret"`
}

type WeComSecrets struct {
	DelegatedApp WeComModeSecrets     `toml:"delegated_app"`
	Provider     WeComProviderSecrets `toml:"provider"`
}

type WeComModeSecrets struct {
	SuiteID            string               `toml:"suite_id"`
	SuiteSecret        string               `toml:"suite_secret"`
	Token              string               `toml:"token"`
	EncodingAESKey     string               `toml:"encoding_aes_key"`
	CallbackBaseURL    string               `toml:"callback_base_url"`
	InstallRedirectURL string               `toml:"install_redirect_url"`
	InstallAuthType    int                  `toml:"install_auth_type"`
	EnterpriseCallback WeComCallbackSecrets `toml:"enterprise_callback"`
}

type WeComCallbackSecrets struct {
	Token          string `toml:"token"`
	EncodingAESKey string `toml:"encoding_aes_key"`
}

type WeComProviderSecrets struct {
	CorpID string `toml:"corp_id"`
	Secret string `toml:"secret"`
}

func Load(configPath string) (*Config, error) {
	if configPath == "" {
		return nil, fmt.Errorf("--config is required")
	}

	configPath, err := filepath.Abs(configPath)
	if err != nil {
		return nil, fmt.Errorf("resolve config path: %w", err)
	}

	cfg := &Config{}
	if err := decodeTOML(configPath, cfg); err != nil {
		return nil, fmt.Errorf("load main config: %w", err)
	}

	applyDefaults(cfg)

	if cfg.App.SecretsFile == "" {
		return nil, fmt.Errorf("app.secrets_file is required")
	}

	secretsPath := resolvePath(filepath.Dir(configPath), cfg.App.SecretsFile)
	secrets := &secretsConfig{}
	if err := decodeTOML(secretsPath, secrets); err != nil {
		return nil, fmt.Errorf("load secrets config: %w", err)
	}

	cfg.App.SecretsFile = secretsPath
	cfg.Recording.ResetCodeDictionaryPath = resolvePath(filepath.Dir(configPath), cfg.Recording.ResetCodeDictionaryPath)
	mergeSecrets(cfg, secrets)

	recordingWorkerToken, recordingWorkerTokenSource := resolveWorkerToken(
		cfg.External.InternalWorkerToken,
		cfg.External.RecordingWorkerToken,
		cfg.External.LingceWorkerToken,
	)
	lingceWorkerToken, lingceWorkerTokenSource := resolveWorkerToken(
		cfg.External.InternalWorkerToken,
		cfg.External.LingceWorkerToken,
		cfg.External.RecordingWorkerToken,
	)
	cfg.External.RecordingWorkerToken = recordingWorkerToken
	cfg.External.LingceWorkerToken = lingceWorkerToken

	logWorkerTokenResolution(
		cfg.External.InternalWorkerToken,
		cfg.External.RecordingWorkerToken,
		cfg.External.LingceWorkerToken,
		recordingWorkerTokenSource,
		lingceWorkerTokenSource,
	)

	if err := validate(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

func applyDefaults(cfg *Config) {
	if cfg.App.Name == "" {
		cfg.App.Name = "lingce-api"
	}
	if cfg.App.Env == "" {
		cfg.App.Env = "dev"
	}
	if cfg.Server.Port == "" {
		cfg.Server.Port = "18080"
	}
	if cfg.Server.Host == "" {
		cfg.Server.Host = "0.0.0.0"
	}
	if cfg.Database.Port == 0 {
		cfg.Database.Port = 5432
	}
	if cfg.Database.SSLMode == "" {
		cfg.Database.SSLMode = "disable"
	}
	if cfg.Database.MaxConns == 0 {
		cfg.Database.MaxConns = 2
	}
	if cfg.Database.MinConns == 0 {
		cfg.Database.MinConns = 1
	}
	if cfg.JWT.ExpiryHours == 0 {
		cfg.JWT.ExpiryHours = 24
	}
	if cfg.Recording.ResetCodeDictionaryPath == "" {
		cfg.Recording.ResetCodeDictionaryPath = "./configs/reset_code_dictionary.json"
	}
	if cfg.External.LLMGatewayURL == "" {
		cfg.External.LLMGatewayURL = "http://localhost:8080"
	}
	if cfg.External.BadgeMiddlewareURL == "" {
		cfg.External.BadgeMiddlewareURL = "http://localhost:18082"
	}
	if cfg.External.RecordingWorkerURL == "" {
		cfg.External.RecordingWorkerURL = "http://localhost:18090"
	}
	if cfg.WeCom.APIBaseURL == "" {
		cfg.WeCom.APIBaseURL = "https://qyapi.weixin.qq.com"
	}
	applyWeComModeDefaults(&cfg.WeCom.DelegatedApp)
	if cfg.External.EmployeeWebBaseURL == "" {
		if strings.EqualFold(cfg.App.Env, "development") || strings.EqualFold(cfg.App.Env, "dev") {
			cfg.External.EmployeeWebBaseURL = "http://localhost:3000"
		} else {
			cfg.External.EmployeeWebBaseURL = "https://employee.khgl.xyz"
		}
	}
	if cfg.External.TicketNotify.SMTPPort == 0 {
		cfg.External.TicketNotify.SMTPPort = 25
	}
	if cfg.Deal.Email.From == "" {
		cfg.Deal.Email.From = "tianjinlingce@163.com"
	}
	if cfg.Deal.Email.LinkBase == "" {
		cfg.Deal.Email.LinkBase = "https://khgl.xyz/s"
	}
	if cfg.DashScope.Model == "" {
		cfg.DashScope.Model = "qwen3.8-max"
	}
	if cfg.DashScope.BaseURL == "" {
		cfg.DashScope.BaseURL = "https://dashscope.aliyuncs.com/compatible-mode/v1"
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
}

func mergeSecrets(cfg *Config, secrets *secretsConfig) {
	if secrets.Watch.GitHubToken != "" {
		cfg.Watch.GitHubToken = secrets.Watch.GitHubToken
	}
	if secrets.Deal.Email.SMTPPass != "" {
		cfg.Deal.Email.SMTPPass = secrets.Deal.Email.SMTPPass
	}
	if secrets.Deal.Email.SMTPHost != "" {
		cfg.Deal.Email.SMTPHost = secrets.Deal.Email.SMTPHost
	}
	if secrets.Deal.Email.SMTPPort > 0 {
		cfg.Deal.Email.SMTPPort = secrets.Deal.Email.SMTPPort
	}
	if secrets.Deal.Email.SMTPUser != "" {
		cfg.Deal.Email.SMTPUser = secrets.Deal.Email.SMTPUser
	}
	if secrets.Deal.Email.From != "" {
		cfg.Deal.Email.From = secrets.Deal.Email.From
	}
	if secrets.Database.Password != "" {
		cfg.Database.Password = secrets.Database.Password
	}
	if secrets.JWT.Secret != "" {
		cfg.JWT.Secret = secrets.JWT.Secret
	}
	if secrets.External.DeepSeekSearchAPIKey != "" {
		cfg.External.DeepSeekSearchAPIKey = secrets.External.DeepSeekSearchAPIKey
	}
	if secrets.External.LLMGatewayAPIKey != "" {
		cfg.External.LLMGatewayAPIKey = secrets.External.LLMGatewayAPIKey
	}
	if secrets.External.BadgeMiddlewareToken != "" {
		cfg.External.BadgeMiddlewareToken = secrets.External.BadgeMiddlewareToken
	}
	if secrets.External.BadgeCallbackGatewayToken != "" {
		cfg.External.BadgeCallbackGatewayToken = secrets.External.BadgeCallbackGatewayToken
	}
	if secrets.External.RecordingWorkerToken != "" {
		cfg.External.RecordingWorkerToken = secrets.External.RecordingWorkerToken
	}
	if secrets.External.LingceWorkerToken != "" {
		cfg.External.LingceWorkerToken = secrets.External.LingceWorkerToken
	}
	if secrets.External.InternalWorkerToken != "" {
		cfg.External.InternalWorkerToken = secrets.External.InternalWorkerToken
	}
	if secrets.External.ExternalDataInternalToken != "" {
		cfg.External.ExternalDataInternalToken = secrets.External.ExternalDataInternalToken
	}
	if secrets.External.TicketNotify.SMTPHost != "" {
		cfg.External.TicketNotify.SMTPHost = secrets.External.TicketNotify.SMTPHost
	}
	if secrets.External.TicketNotify.SMTPPort != 0 {
		cfg.External.TicketNotify.SMTPPort = secrets.External.TicketNotify.SMTPPort
	}
	if secrets.External.TicketNotify.SMTPUser != "" {
		cfg.External.TicketNotify.SMTPUser = secrets.External.TicketNotify.SMTPUser
	}
	if secrets.External.TicketNotify.SMTPPass != "" {
		cfg.External.TicketNotify.SMTPPass = secrets.External.TicketNotify.SMTPPass
	}
	if secrets.External.TicketNotify.From != "" {
		cfg.External.TicketNotify.From = secrets.External.TicketNotify.From
	}
	if secrets.External.TicketNotify.To != "" {
		cfg.External.TicketNotify.To = secrets.External.TicketNotify.To
	}
	if secrets.DashScope.APIKey != "" {
		cfg.DashScope.APIKey = secrets.DashScope.APIKey
	}
	if secrets.DashScope.Model != "" {
		cfg.DashScope.Model = secrets.DashScope.Model
	}
	if secrets.DashScope.BaseURL != "" {
		cfg.DashScope.BaseURL = secrets.DashScope.BaseURL
	}
	if secrets.Aliyun.AccessKeyID != "" {
		cfg.Aliyun.AccessKeyID = secrets.Aliyun.AccessKeyID
	}
	if secrets.Aliyun.AccessKeySecret != "" {
		cfg.Aliyun.AccessKeySecret = secrets.Aliyun.AccessKeySecret
	}
	mergeWeComModeSecrets(&cfg.WeCom.DelegatedApp, secrets.WeCom.DelegatedApp)
	mergeWeComProviderSecrets(&cfg.WeCom.Provider, secrets.WeCom.Provider)
}

func validate(cfg *Config) error {
	if cfg.Database.Host == "" {
		return fmt.Errorf("database.host is required")
	}
	if cfg.Database.Name == "" {
		return fmt.Errorf("database.name is required")
	}
	if cfg.Database.User == "" {
		return fmt.Errorf("database.user is required")
	}
	if cfg.Database.Password == "" {
		return fmt.Errorf("database.password is required in secrets file")
	}
	if cfg.JWT.Secret == "" {
		return fmt.Errorf("jwt.secret is required in secrets file")
	}
	if strings.TrimSpace(cfg.External.LLMGatewayURL) == "" {
		return fmt.Errorf("external.llm_gateway_url is required")
	}
	if strings.TrimSpace(cfg.External.BadgeMiddlewareURL) == "" {
		return fmt.Errorf("external.badge_middleware_url is required")
	}
	if strings.TrimSpace(cfg.External.BadgeMiddlewareToken) == "" {
		return fmt.Errorf("external.badge_middleware_token is required in secrets file")
	}
	return nil
}

func applyWeComModeDefaults(cfg *WeComModeConfig) {
	if cfg.InstallAuthType == 0 {
		cfg.InstallAuthType = 1
	}
}

func mergeWeComModeSecrets(cfg *WeComModeConfig, secrets WeComModeSecrets) {
	if secrets.SuiteID != "" {
		cfg.SuiteID = secrets.SuiteID
	}
	if secrets.SuiteSecret != "" {
		cfg.SuiteSecret = secrets.SuiteSecret
	}
	if secrets.Token != "" {
		cfg.Token = secrets.Token
	}
	if secrets.EncodingAESKey != "" {
		cfg.EncodingAESKey = secrets.EncodingAESKey
	}
	if secrets.CallbackBaseURL != "" {
		cfg.CallbackBaseURL = secrets.CallbackBaseURL
	}
	if secrets.InstallRedirectURL != "" {
		cfg.InstallRedirectURL = secrets.InstallRedirectURL
	}
	if secrets.InstallAuthType != 0 {
		cfg.InstallAuthType = secrets.InstallAuthType
	}
	if secrets.EnterpriseCallback.Token != "" {
		cfg.EnterpriseCallback.Token = secrets.EnterpriseCallback.Token
	}
	if secrets.EnterpriseCallback.EncodingAESKey != "" {
		cfg.EnterpriseCallback.EncodingAESKey = secrets.EnterpriseCallback.EncodingAESKey
	}
}

func mergeWeComProviderSecrets(cfg *WeComProviderConfig, secrets WeComProviderSecrets) {
	if secrets.CorpID != "" {
		cfg.CorpID = secrets.CorpID
	}
	if secrets.Secret != "" {
		cfg.Secret = secrets.Secret
	}
}

func resolveWorkerToken(values ...string) (string, string) {
	for idx, value := range values {
		if value != "" {
			switch idx {
			case 0:
				return value, "internal_worker_token"
			case 1:
				return value, "service_specific_primary"
			case 2:
				return value, "service_specific_fallback"
			}
		}
	}
	return "", ""
}

func logWorkerTokenResolution(internal, recording, lingce, recordingSource, lingceSource string) {
	if internal != "" {
		if recording != "" && recording != internal {
			slog.Warn("worker token mismatch detected: recording worker token differs from internal worker token")
		}
		if lingce != "" && lingce != internal {
			slog.Warn("worker token mismatch detected: lingce worker token differs from internal worker token")
		}
	}
	if recording != "" && lingce != "" && recording != lingce {
		slog.Warn("worker token mismatch detected: recording worker token differs from lingce worker token")
	}

	slog.Info("worker token sources resolved",
		"recording_worker_token_source", recordingSource,
		"lingce_worker_token_source", lingceSource,
	)
}

func resolvePath(baseDir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Clean(filepath.Join(baseDir, path))
}

func decodeTOML(path string, target interface{}) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := toml.Unmarshal(data, target); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

func (c DatabaseConfig) DSN() string {
	return fmt.Sprintf(
		"postgresql://%s:%s@%s:%d/%s?sslmode=%s",
		c.User,
		c.Password,
		c.Host,
		c.Port,
		c.Name,
		c.SSLMode,
	)
}
