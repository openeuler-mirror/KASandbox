package cfg

import (
	"fmt"
	"slices"

	"github.com/caarlos0/env/v11"
)

const (
	DefaultKernelVersion = "vmlinux-6.1.158"

	// DefaultSandboxAccessTokenHashSeed 是未配置 SANDBOX_ACCESS_TOKEN_HASH_SEED
	// 时的 HMAC 种子。固定默认值对多实例一致（令牌可确定性派生），但持有源码
	// 即可伪造任意沙箱令牌——仅适用于开发/内网环境，生产仍应显式配置。
	DefaultSandboxAccessTokenHashSeed = "kasandbox-default-access-token-hash-seed-3f9a7c1e"

	// SandboxStorageBackendMemory will use memory backend as a primary storage for sandbox data.
	// It will also keep redis populated to allow for seamless migration to redis.
	SandboxStorageBackendMemory = "memory"
	SandboxStorageBackendRedis  = "redis"
)

type Config struct {
	AdminToken string `env:"ADMIN_TOKEN"`

	AnalyticsCollectorAPIToken string `env:"ANALYTICS_COLLECTOR_API_TOKEN"`
	AnalyticsCollectorHost     string `env:"ANALYTICS_COLLECTOR_HOST"`

	ClickhouseConnectionString string `env:"CLICKHOUSE_CONNECTION_STRING"`

	LokiPassword string `env:"LOKI_PASSWORD"`
	// LokiURL 是可选的：未配置时 build logs 查询接口不可用，其余功能不受影响。
	LokiURL  string `env:"LOKI_URL"`
	LokiUser string `env:"LOKI_USER"`

	NomadAddress string `env:"NOMAD_ADDRESS" envDefault:"http://localhost:4646"`
	NomadToken   string `env:"NOMAD_TOKEN"`

	PostgresConnectionString string `env:"POSTGRES_CONNECTION_STRING,required,notEmpty"`

	AuthDBConnectionString            string `env:"AUTH_DB_CONNECTION_STRING"`
	AuthDBReadReplicaConnectionString string `env:"AUTH_DB_READ_REPLICA_CONNECTION_STRING"`
	AuthDBMinIdleConnections          int32  `env:"AUTH_DB_MIN_IDLE_CONNECTIONS"           envDefault:"5"`
	AuthDBMaxOpenConnections          int32  `env:"AUTH_DB_MAX_OPEN_CONNECTIONS"           envDefault:"20"`

	PosthogAPIKey string `env:"POSTHOG_API_KEY"`

	RedisURL         string `env:"REDIS_URL"`
	RedisClusterURL  string `env:"REDIS_CLUSTER_URL"`
	RedisTLSCABase64 string `env:"REDIS_TLS_CA_BASE64"`

	APIGrpcPort uint16 `env:"API_GRPC_PORT" envDefault:"5009"`

	// SandboxAccessTokenHashSeed 用于派生 envd/traffic 沙箱令牌的 HMAC 种子；
	// 未配置时回落到 DefaultSandboxAccessTokenHashSeed。
	SandboxAccessTokenHashSeed string `env:"SANDBOX_ACCESS_TOKEN_HASH_SEED" envDefault:"kasandbox-default-access-token-hash-seed-3f9a7c1e"`

	// SupabaseJWTSecrets is a list of secrets used to verify the Supabase JWT.
	// More secrets are possible in the case of JWT secret rotation where we need to accept
	// tokens signed with the old secret for some time.
	SupabaseJWTSecrets []string `env:"SUPABASE_JWT_SECRETS"`

	DefaultKernelVersion string `env:"DEFAULT_KERNEL_VERSION"`

	DefaultPersistentVolumeType string `env:"DEFAULT_PERSISTENT_VOLUME_TYPE"`

	// SandboxStorageBackend selects the sandbox storage implementation.
	// "redis" uses Redis directly; "populate_redis" uses in-memory with Redis shadow writes.
	SandboxStorageBackend string `env:"SANDBOX_STORAGE_BACKEND" envDefault:"memory"`
}

func Parse() (Config, error) {
	var config Config
	err := env.Parse(&config)

	if config.DefaultKernelVersion == "" {
		config.DefaultKernelVersion = DefaultKernelVersion
	}

	if config.AuthDBConnectionString == "" {
		config.AuthDBConnectionString = config.PostgresConnectionString
	}

	if !slices.Contains([]string{SandboxStorageBackendMemory, SandboxStorageBackendRedis}, config.SandboxStorageBackend) {
		return config, fmt.Errorf("invalid sandbox storage backend: %s", config.SandboxStorageBackend)
	}

	return config, err
}
