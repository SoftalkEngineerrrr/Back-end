package bootstrap

import (
	"os"
	"strconv"
	"time"
)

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
	CookieSecure       bool
	SessionTTL         time.Duration
}

// WorkerConfig 定义独立评测执行器运行配置（对应 §9.1）。
type WorkerConfig struct {
	WorkerID        string
	InternalBaseURL string
	ServiceToken    string
	RabbitMQURL     string
	RabbitMQQueue   string
	SlotCount       int
	InternalTimeout time.Duration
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
		TrustedEnvDigest:   getEnv("TRUSTED_ENV_DIGEST", "gcc-12.2-cpp17-baseline"),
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
	return WorkerConfig{
		WorkerID:        getEnv("WORKER_ID", "worker-1"),
		InternalBaseURL: os.Getenv("INTERNAL_API_BASE_URL"),
		ServiceToken:    os.Getenv("WORKER_SERVICE_TOKEN"),
		RabbitMQURL:     os.Getenv("RABBITMQ_URL"),
		RabbitMQQueue:   getEnv("RABBITMQ_QUEUE", "judge.submissions"),
		SlotCount:       slots,
		InternalTimeout: 15 * time.Second,
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
