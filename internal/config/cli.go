package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Startup 是完成优先级解析(flag > env > 默认值)后的启动配置。
type Startup struct {
	Config           Config
	Mode             MultiTenantMode
	MasterKey        *[MasterKeyLen]byte
	MasterKeyErr     error // ErrNoMasterKey 或解码错误;非致命,沿用 vault 降级契约
	LocalGiteaOrigin string
	LocalGiteaRepos  string
}

// ParseCommandLine 解析命令行参数(不含程序名),按 flag > env > 默认值合并配置。
//
// 返回 flag.ErrHelp 表示用法已写入 usage,调用方应以 0 退出;其余 error 表示
// 参数/配置结构错误,调用方应以 2 退出。本函数只读环境变量与 master key 文件,
// 无其它副作用。
//
// flag 默认值只使用静态常量而非 env 实际值,避免 --help 输出泄露敏感配置。
func ParseCommandLine(args []string, usage io.Writer) (Startup, error) {
	fs := flag.NewFlagSet("pipewright", flag.ContinueOnError)
	// 错误与用法由本函数自行输出,避免 flag 包重复打印。
	fs.SetOutput(io.Discard)

	addr := fs.String("addr", DefaultAddr, "HTTP listen address (env PIPEWRIGHT_ADDR)")
	dataDir := fs.String("data-dir", DefaultDataDir, "local data directory for controller identity and journals (env PIPEWRIGHT_DATA_DIR)")
	dbDriver := fs.String("db-driver", DefaultDBDriver, "database driver: sqlite|mysql|postgres|sqlserver|dm (env PIPEWRIGHT_DB_DRIVER)")
	dbDSN := fs.String("db-dsn", "", "database DSN; required for server databases, optional for sqlite (env PIPEWRIGHT_DB_DSN)")
	dbPath := fs.String("db", DefaultDBPath, "SQLite database file path (env PIPEWRIGHT_DB)")
	adminUsername := fs.String("admin-username", DefaultAdminUsername, "admin username used for first-boot bootstrap (env PIPEWRIGHT_ADMIN_USERNAME)")
	adminPassword := fs.String("admin-password", "", "admin initial password used for first-boot bootstrap (env PIPEWRIGHT_ADMIN_PASSWORD)")
	masterKey := fs.String("master-key", "", "base64-encoded 32-byte credential vault master key (env PIPEWRIGHT_MASTER_KEY)")
	masterKeyFile := fs.String("master-key-file", "", "file containing the base64 master key (env PIPEWRIGHT_MASTER_KEY_FILE)")
	giteaOrigin := fs.String("local-gitea-origin", "", "origin of a same-machine Gitea instance to register (env PIPEWRIGHT_LOCAL_GITEA_ORIGIN)")
	giteaRepos := fs.String("local-gitea-repos", "", "comma-separated repositories allowed on the local Gitea (env PIPEWRIGHT_LOCAL_GITEA_REPOS)")
	var multiTenant strictBool
	fs.Var(&multiTenant, "multi-tenant", "team isolation and role-based access: --multi-tenant=true|false (env PIPEWRIGHT_MULTI_TENANT); leave unset if never enabled")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeUsage(usage, fs)
			return Startup{}, flag.ErrHelp
		}
		return Startup{}, fmt.Errorf("pipewright: %w", err)
	}
	if fs.NArg() > 0 {
		return Startup{}, fmt.Errorf("pipewright: unexpected argument %q (flags use --name=value; boolean flags must use --multi-tenant=true; see --help)", fs.Arg(0))
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	// 显式空值会静默退化为默认监听端口/临时库,按错误处理;env 空值仍沿用"未设→默认"语义。
	for name, v := range map[string]string{"addr": *addr, "data-dir": *dataDir, "db": *dbPath} {
		if explicit[name] && strings.TrimSpace(v) == "" {
			return Startup{}, fmt.Errorf("pipewright: --%s must not be empty", name)
		}
	}
	// 仅校验显式 flag;env 提供的非法 driver 仍由后续 StoreConfig 统一报错(托管数据库可能覆盖)。
	if explicit["db-driver"] && !ValidDBDriver(*dbDriver) {
		return Startup{}, fmt.Errorf("pipewright: unknown --db-driver %q (want sqlite|mysql|postgres|sqlserver|dm)", *dbDriver)
	}

	startup := Startup{
		Config: Config{
			Addr:          choose(explicit, "addr", *addr, "PIPEWRIGHT_ADDR", DefaultAddr),
			DataDir:       choose(explicit, "data-dir", *dataDir, "PIPEWRIGHT_DATA_DIR", DefaultDataDir),
			DBDriver:      choose(explicit, "db-driver", *dbDriver, "PIPEWRIGHT_DB_DRIVER", DefaultDBDriver),
			DBDSN:         choose(explicit, "db-dsn", *dbDSN, "PIPEWRIGHT_DB_DSN", ""),
			DBPath:        choose(explicit, "db", *dbPath, "PIPEWRIGHT_DB", DefaultDBPath),
			AdminUsername: choose(explicit, "admin-username", *adminUsername, "PIPEWRIGHT_ADMIN_USERNAME", DefaultAdminUsername),
			AdminPassword: choose(explicit, "admin-password", *adminPassword, "PIPEWRIGHT_ADMIN_PASSWORD", ""),
		},
		LocalGiteaOrigin: choose(explicit, "local-gitea-origin", *giteaOrigin, "PIPEWRIGHT_LOCAL_GITEA_ORIGIN", ""),
		LocalGiteaRepos:  choose(explicit, "local-gitea-repos", *giteaRepos, "PIPEWRIGHT_LOCAL_GITEA_REPOS", ""),
	}

	// 多租户三态:flag 显式设置优先(包括显式 false);否则沿用 env 的 present 语义。
	if multiTenant.set {
		startup.Mode = MultiTenantMode{Enabled: multiTenant.value, Explicit: true}
	} else {
		mode, err := LoadMultiTenantMode()
		if err != nil {
			return Startup{}, err
		}
		startup.Mode = mode
	}

	// master key 两段式链:显式非空 flag > env 链(MASTER_KEY > MASTER_KEY_FILE)。
	// 显式空值视为未设并继续回落,避免误清空导致 vault 静默禁用;
	// 解码/读文件错误保留在 MasterKeyErr,维持"Warn 后继续启动"的既有语义。
	switch {
	case explicit["master-key"] && strings.TrimSpace(*masterKey) != "":
		startup.MasterKey, startup.MasterKeyErr = decodeMasterKey(*masterKey)
	case explicit["master-key-file"] && strings.TrimSpace(*masterKeyFile) != "":
		startup.MasterKey, startup.MasterKeyErr = loadMasterKeyFile(*masterKeyFile)
	default:
		startup.MasterKey, startup.MasterKeyErr = LoadMasterKey()
	}

	return startup, nil
}

// choose 按 显式 flag(含空串) > 非空 env > 默认值 合并单个配置项。
func choose(explicit map[string]bool, name, flagValue, envName, def string) string {
	if explicit[name] {
		return flagValue
	}
	if v := os.Getenv(envName); v != "" {
		return v
	}
	return def
}

// strictBool 只接受字面量 "true"/"false",与 ParseMultiTenantMode 的严格性一致。
type strictBool struct {
	value bool
	set   bool
}

func (b *strictBool) String() string { return strconv.FormatBool(b.value) }

func (b *strictBool) Set(s string) error {
	switch s {
	case "true":
		b.value = true
	case "false":
		b.value = false
	default:
		return errors.New("must be true or false")
	}
	b.set = true
	return nil
}

func (b *strictBool) IsBoolFlag() bool { return true }

func writeUsage(w io.Writer, fs *flag.FlagSet) {
	fmt.Fprintln(w, "Usage: pipewright [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Startup configuration precedence: flags > environment variables > defaults.")
	fmt.Fprintln(w, "Settings not listed here remain environment-only; see README.")
	fmt.Fprintln(w)
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  -h, --help       Show this help and exit.")
	fmt.Fprintln(w, "  --version, -v    Print version and exit (handled before flag parsing).")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Boolean flags must use the --name=true form; unknown or positional arguments")
	fmt.Fprintln(w, "are rejected with exit code 2.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Security note: --admin-password, --master-key and --db-dsn are visible in")
	fmt.Fprintln(w, "process listings (ps, /proc/<pid>/cmdline). Prefer environment variables or")
	fmt.Fprintln(w, "--master-key-file on shared hosts.")
}
