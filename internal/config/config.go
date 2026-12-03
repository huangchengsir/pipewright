// Package config loads platform runtime configuration from flags and the environment.
//
// 单管理员实例的最小配置:监听地址、SQLite 数据库文件路径,以及凭据保险库的
// master key 来源。master key 缺失时保险库进入「未配置」态,平台仍正常启动。
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// MasterKeyLen 是凭据保险库 master key 的字节长度(NaCl secretbox 需 32B)。
const MasterKeyLen = 32

// 启动配置默认值:env 与命令行 flag 共用,避免默认值漂移。
const (
	DefaultAddr          = ":8080"
	DefaultDataDir       = ".pipewright"
	DefaultDBDriver      = "sqlite"
	DefaultDBPath        = "pipewright.db"
	DefaultAdminUsername = "admin"
)

// Config 是平台运行期配置。
type Config struct {
	// Addr 是 HTTP 监听地址,如 ":8080"。
	Addr string
	// DataDir stores local controller identity and durable process journals.
	DataDir string
	// DBDriver selects sqlite (default), mysql, postgres or dm.
	DBDriver string
	// DBDSN is required for external databases; its contents must never be logged.
	// sqlite 可选,留空则回退到 DBPath。
	DBDSN string
	// DBPath 是 SQLite 数据库文件路径(向后兼容,driver=sqlite 时使用)。
	DBPath string
	// AdminUsername 是管理员用户名(首次启动引导用);默认 "admin"。
	AdminUsername string
	// AdminPassword 是管理员初始口令(首次启动引导用);已存在管理员时忽略。
	// 注:此字段仅用于首次引导,不持久化,不入日志。
	AdminPassword string
}

// Load 从环境变量读取配置,缺失项回退到合理默认值。
func Load() Config {
	return Config{
		Addr:          getenv("PIPEWRIGHT_ADDR", DefaultAddr),
		DataDir:       getenv("PIPEWRIGHT_DATA_DIR", DefaultDataDir),
		DBDriver:      getenv("PIPEWRIGHT_DB_DRIVER", DefaultDBDriver),
		DBDSN:         os.Getenv("PIPEWRIGHT_DB_DSN"),
		DBPath:        getenv("PIPEWRIGHT_DB", DefaultDBPath),
		AdminUsername: getenv("PIPEWRIGHT_ADMIN_USERNAME", DefaultAdminUsername),
		AdminPassword: os.Getenv("PIPEWRIGHT_ADMIN_PASSWORD"), // 无默认值,空串表示未设置
	}
}

// ValidDBDriver 报告 driver 是否为受支持后端("" 与 "sqlite" 等价,大小写敏感)。
func ValidDBDriver(driver string) bool {
	switch driver {
	case "", "sqlite", "mysql", "postgres", "sqlserver", "dm":
		return true
	default:
		return false
	}
}

// StoreConfig 由 Config 推导出 store.OpenWithConfig 所需的 (driver, dsn)。
// mysql:必须显式提供 DBDSN,否则返回错误(配置缺失应被察觉)。
// sqlite:优先 DBDSN,否则用 DBPath(向后兼容)。
func (c Config) StoreConfig() (driver, dsn string, err error) {
	if !ValidDBDriver(c.DBDriver) {
		return "", "", fmt.Errorf("config: unknown PIPEWRIGHT_DB_DRIVER %q (want sqlite|mysql|postgres|sqlserver|dm)", c.DBDriver)
	}
	switch c.DBDriver {
	case "mysql", "postgres", "sqlserver", "dm":
		if strings.TrimSpace(c.DBDSN) == "" {
			return "", "", fmt.Errorf("config: PIPEWRIGHT_DB_DRIVER=%s requires PIPEWRIGHT_DB_DSN", c.DBDriver)
		}
		return c.DBDriver, c.DBDSN, nil
	default: // "", "sqlite"
		if strings.TrimSpace(c.DBDSN) != "" {
			return "sqlite", c.DBDSN, nil
		}
		return "sqlite", c.DBPath, nil
	}
}

// ErrNoMasterKey 表示既未设置 PIPEWRIGHT_MASTER_KEY 也未设置 _FILE。
// 调用方据此让保险库进入「未配置」态,而非视为致命错误。
var ErrNoMasterKey = errors.New("config: no master key configured")

// LoadMasterKey 读取凭据保险库 master key(env 层)。
//
// 优先级:PIPEWRIGHT_MASTER_KEY(base64 编码的 32 字节)> PIPEWRIGHT_MASTER_KEY_FILE
// (文件内容为 base64,允许尾随空白/换行)。两者皆未设置时返回 (nil, ErrNoMasterKey),
// 由调用方决定进入未配置态(不 panic)。
//
// 解码失败或长度不为 32B 时返回非 nil error(配置错误,应被察觉)。
// 错误信息绝不含 key 内容。
func LoadMasterKey() (*[MasterKeyLen]byte, error) {
	raw := os.Getenv("PIPEWRIGHT_MASTER_KEY")
	if raw == "" {
		if path := os.Getenv("PIPEWRIGHT_MASTER_KEY_FILE"); path != "" {
			return loadMasterKeyFile(path)
		}
	}
	return decodeMasterKey(raw)
}

// loadMasterKeyFile 读取并解码 master key 文件(内容为 base64)。
func loadMasterKeyFile(path string) (*[MasterKeyLen]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read master key file: %w", err)
	}
	return decodeMasterKey(string(b))
}

// decodeMasterKey 把 base64 文本解码为 32 字节密钥;trim 后为空视为未配置。
func decodeMasterKey(raw string) (*[MasterKeyLen]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, ErrNoMasterKey
	}

	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		// 不回显原始值。
		return nil, errors.New("config: master key is not valid base64")
	}
	if len(decoded) != MasterKeyLen {
		return nil, fmt.Errorf("config: master key must decode to %d bytes, got %d", MasterKeyLen, len(decoded))
	}
	var key [MasterKeyLen]byte
	copy(key[:], decoded)
	// 明文 key 副本用后清零(防 GC 前残留被 core dump/swap 捕获),与他处 zero() 纪律一致。
	for i := range decoded {
		decoded[i] = 0
	}
	return &key, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
