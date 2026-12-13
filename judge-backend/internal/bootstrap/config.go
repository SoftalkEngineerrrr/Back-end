package bootstrap

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultTrustedEnvDigest 与 deploy/.env.example 及 cmd/seed 保持一致的默认受信任评测环境摘要。
const DefaultTrustedEnvDigest = "gcc-12.2-cpp17-c11-py3-java17"

// APIConfig 定义主应用运行配置（通过环境变量/secret 注入，不提交仓库，对应 §9.1）。
type APIConfig struct {
	PublicAddr         string
	InternalAddr       string
	MySQLDSN           string
	RabbitMQURL        string
	RabbitMQQueue      string
	ArtifactDir        string
	CSRFSecret         string
	WorkerServiceToken string
	TrustedEnvDigest   string
	TrustedProxies     []string
	CookieSecure       bool
	SessionTTL         time.Duration
}

// Validate 校验主应用必填运行配置，避免空凭据静默启动（ISSUE-034）。
func (c APIConfig) Validate() error {
	if strings.TrimSpace(c.MySQLDSN) == "" {
		return fmt.Errorf("MYSQL_DSN is required")
	}
	if strings.TrimSpace(c.CSRFSecret) == "" {
		return fmt.Errorf("CSRF_SECRET is required")
	}
	if strings.TrimSpace(c.WorkerServiceToken) == "" {
		return fmt.Errorf("WORKER_SERVICE_TOKEN is required")
	}
	return nil
}

// WorkerConfig 定义独立评测执行器运行配置（对应 §9.1）。
type WorkerConfig struct {
	WorkerID         string
	InternalBaseURL  string
	ServiceToken     string
	RabbitMQURL      string
	RabbitMQQueue    string
	SlotCount        int
	SandboxMode      string
	IsolateBoxIDBase int
	AppEnv           string
	InternalTimeout  time.Duration
}

// LoadAPIConfig 从环境变量加载主应用配置（敏感凭据均由运行环境注入）。
func LoadAPIConfig() APIConfig {
	return APIConfig{
		PublicAddr:         getEnv("API_PUBLIC_ADDR", ":8080"),
		InternalAddr:       getEnv("API_INTERNAL_ADDR", ":8081"),
		MySQLDSN:           os.Getenv("MYSQL_DSN"),
		RabbitMQURL:        os.Getenv("RABBITMQ_URL"),
		RabbitMQQueue:      getEnv("RABBITMQ_QUEUE", "judge.submissions"),
		ArtifactDir:        getEnv("ARTIFACT_DIR", "./var/artifacts"),
		CSRFSecret:         os.Getenv("CSRF_SECRET"),
		WorkerServiceToken: os.Getenv("WORKER_SERVICE_TOKEN"),
		TrustedEnvDigest:   getEnv("TRUSTED_ENV_DIGEST", DefaultTrustedEnvDigest),
		TrustedProxies:     parseCSVEnv("TRUSTED_PROXIES"),
		CookieSecure:       getEnv("COOKIE_SECURE", "false") == "true",
		SessionTTL:         8 * time.Hour,
	}
}

// LoadWorkerConfig 从环境变量加载 Worker 配置（敏感凭据均由运行环境注入）。
func LoadWorkerConfig() WorkerConfig {
	slots, err := strconv.Atoi(getEnv("WORKER_SLOTS", "2"))
	if err != nil || slots <= 0 {
		slots = 2
	}
	boxBase, err := strconv.Atoi(getEnv("ISOLATE_BOX_ID_BASE", "0"))
	if err != nil || boxBase < 0 {
		boxBase = 0
	}
	sandboxMode := strings.ToLower(strings.TrimSpace(os.Getenv("SANDBOX_MODE")))
	appEnv := strings.ToLower(strings.TrimSpace(getEnv("APP_ENV", "production")))
	return WorkerConfig{
		WorkerID:         getEnv("WORKER_ID", "worker-1"),
		InternalBaseURL:  os.Getenv("INTERNAL_API_BASE_URL"),
		ServiceToken:     os.Getenv("WORKER_SERVICE_TOKEN"),
		RabbitMQURL:      os.Getenv("RABBITMQ_URL"),
		RabbitMQQueue:    getEnv("RABBITMQ_QUEUE", "judge.submissions"),
		SlotCount:        slots,
		SandboxMode:      sandboxMode,
		IsolateBoxIDBase: boxBase,
		AppEnv:           appEnv,
		InternalTimeout:  15 * time.Second,
	}
}

func parseCSVEnv(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
