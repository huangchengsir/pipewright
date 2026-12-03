package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var startupEnvNames = []string{
	"PIPEWRIGHT_ADDR",
	"PIPEWRIGHT_DATA_DIR",
	"PIPEWRIGHT_DB_DRIVER",
	"PIPEWRIGHT_DB_DSN",
	"PIPEWRIGHT_DB",
	"PIPEWRIGHT_ADMIN_USERNAME",
	"PIPEWRIGHT_ADMIN_PASSWORD",
	"PIPEWRIGHT_MASTER_KEY",
	"PIPEWRIGHT_MASTER_KEY_FILE",
	"PIPEWRIGHT_MULTI_TENANT",
	"PIPEWRIGHT_LOCAL_GITEA_ORIGIN",
	"PIPEWRIGHT_LOCAL_GITEA_REPOS",
}

// clearStartupEnv 清除所有相关 env 并登记恢复,避免开发机残留值污染用例。
// 多租户三态要求变量"真缺失",不能用 t.Setenv(name, "") 代替。
func clearStartupEnv(t *testing.T) {
	t.Helper()
	for _, name := range startupEnvNames {
		old, ok := os.LookupEnv(name)
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
		t.Cleanup(func() {
			if ok {
				_ = os.Setenv(name, old)
				return
			}
			_ = os.Unsetenv(name)
		})
	}
}

func parseCommandLine(t *testing.T, args ...string) (Startup, error) {
	t.Helper()
	return ParseCommandLine(args, &bytes.Buffer{})
}

func validMasterKey(t *testing.T, seed byte) (raw string, decoded [MasterKeyLen]byte) {
	t.Helper()
	for i := range decoded {
		decoded[i] = seed + byte(i)
	}
	return base64.StdEncoding.EncodeToString(decoded[:]), decoded
}

func TestParseCommandLineDefaults(t *testing.T) {
	clearStartupEnv(t)

	startup, err := parseCommandLine(t)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	want := Config{
		Addr:          DefaultAddr,
		DataDir:       DefaultDataDir,
		DBDriver:      DefaultDBDriver,
		DBDSN:         "",
		DBPath:        DefaultDBPath,
		AdminUsername: DefaultAdminUsername,
		AdminPassword: "",
	}
	if startup.Config != want {
		t.Fatalf("Config = %+v, want %+v", startup.Config, want)
	}
	if startup.Mode.Enabled || startup.Mode.Explicit {
		t.Fatalf("Mode = %+v, want zero", startup.Mode)
	}
	if startup.MasterKey != nil || !errors.Is(startup.MasterKeyErr, ErrNoMasterKey) {
		t.Fatalf("MasterKey = %v, err = %v, want nil/ErrNoMasterKey", startup.MasterKey, startup.MasterKeyErr)
	}
	if startup.LocalGiteaOrigin != "" || startup.LocalGiteaRepos != "" {
		t.Fatalf("LocalGitea = %q/%q, want empty", startup.LocalGiteaOrigin, startup.LocalGiteaRepos)
	}
}

func TestParseCommandLineEnvFallback(t *testing.T) {
	clearStartupEnv(t)
	t.Setenv("PIPEWRIGHT_ADDR", ":9999")
	t.Setenv("PIPEWRIGHT_DATA_DIR", "/tmp/data")
	t.Setenv("PIPEWRIGHT_DB_DRIVER", "postgres")
	t.Setenv("PIPEWRIGHT_DB_DSN", "postgres://dsn")
	t.Setenv("PIPEWRIGHT_DB", "/tmp/db.sqlite")
	t.Setenv("PIPEWRIGHT_ADMIN_USERNAME", "root")
	t.Setenv("PIPEWRIGHT_ADMIN_PASSWORD", "env-pass")
	t.Setenv("PIPEWRIGHT_LOCAL_GITEA_ORIGIN", "http://localhost:3000")
	t.Setenv("PIPEWRIGHT_LOCAL_GITEA_REPOS", "team/demo.git")

	startup, err := parseCommandLine(t)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	want := Config{
		Addr:          ":9999",
		DataDir:       "/tmp/data",
		DBDriver:      "postgres",
		DBDSN:         "postgres://dsn",
		DBPath:        "/tmp/db.sqlite",
		AdminUsername: "root",
		AdminPassword: "env-pass",
	}
	if startup.Config != want {
		t.Fatalf("Config = %+v, want %+v", startup.Config, want)
	}
	if startup.LocalGiteaOrigin != "http://localhost:3000" || startup.LocalGiteaRepos != "team/demo.git" {
		t.Fatalf("LocalGitea = %q/%q", startup.LocalGiteaOrigin, startup.LocalGiteaRepos)
	}
}

func TestParseCommandLineFlagOverridesEnv(t *testing.T) {
	clearStartupEnv(t)
	t.Setenv("PIPEWRIGHT_ADDR", ":9999")
	t.Setenv("PIPEWRIGHT_DATA_DIR", "/tmp/env-data")
	t.Setenv("PIPEWRIGHT_DB", "/tmp/env.db")
	t.Setenv("PIPEWRIGHT_ADMIN_USERNAME", "envadmin")
	t.Setenv("PIPEWRIGHT_LOCAL_GITEA_REPOS", "env/repo.git")

	startup, err := parseCommandLine(t,
		"--addr=:7777",
		"--data-dir=/tmp/flag-data",
		"--db=/tmp/flag.db",
		"--admin-username=flagadmin",
		"--local-gitea-repos=flag/repo.git",
	)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.Config.Addr != ":7777" || startup.Config.DataDir != "/tmp/flag-data" || startup.Config.DBPath != "/tmp/flag.db" || startup.Config.AdminUsername != "flagadmin" {
		t.Fatalf("Config = %+v, want flag values", startup.Config)
	}
	if startup.LocalGiteaRepos != "flag/repo.git" {
		t.Fatalf("LocalGiteaRepos = %q, want flag value", startup.LocalGiteaRepos)
	}
}

func TestParseCommandLineExplicitEmptyOverridesEnv(t *testing.T) {
	clearStartupEnv(t)
	t.Setenv("PIPEWRIGHT_ADMIN_PASSWORD", "env-pass")
	t.Setenv("PIPEWRIGHT_DB_DSN", "postgres://env-dsn")

	startup, err := parseCommandLine(t, "--admin-password=", "--db-dsn=")
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.Config.AdminPassword != "" || startup.Config.DBDSN != "" {
		t.Fatalf("Config = %+v, want explicit empty values", startup.Config)
	}
}

func TestParseCommandLineRejectsEmptyRequiredFlags(t *testing.T) {
	clearStartupEnv(t)

	for _, arg := range []string{"--addr=", "--data-dir=", "--db="} {
		_, err := parseCommandLine(t, arg)
		if err == nil {
			t.Fatalf("%s: want error, got nil", arg)
		}
		if errors.Is(err, flag.ErrHelp) {
			t.Fatalf("%s: want config error, got ErrHelp", arg)
		}
		if !strings.Contains(err.Error(), strings.TrimSuffix(strings.TrimPrefix(arg, "--"), "=")) {
			t.Fatalf("%s: error %q does not name the flag", arg, err)
		}
	}
}

func TestParseCommandLineMultiTenantThreeState(t *testing.T) {
	cases := []struct {
		name    string
		env     string
		envSet  bool
		args    []string
		want    MultiTenantMode
		wantErr bool
	}{
		{name: "unset", want: MultiTenantMode{}},
		{name: "env true", env: "true", envSet: true, want: MultiTenantMode{Enabled: true, Explicit: true}},
		{name: "env false", env: "false", envSet: true, want: MultiTenantMode{Explicit: true}},
		{name: "flag true over unset", args: []string{"--multi-tenant"}, want: MultiTenantMode{Enabled: true, Explicit: true}},
		{name: "flag false over env true", env: "true", envSet: true, args: []string{"--multi-tenant=false"}, want: MultiTenantMode{Explicit: true}},
		{name: "flag true over env false", env: "false", envSet: true, args: []string{"--multi-tenant=true"}, want: MultiTenantMode{Enabled: true, Explicit: true}},
		{name: "flag invalid", args: []string{"--multi-tenant=1"}, wantErr: true},
		{name: "env invalid", env: "1", envSet: true, wantErr: true},
		{name: "env present empty", env: "", envSet: true, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearStartupEnv(t)
			if tc.envSet {
				t.Setenv("PIPEWRIGHT_MULTI_TENANT", tc.env)
			}
			startup, err := parseCommandLine(t, tc.args...)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", startup.Mode)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseCommandLine: %v", err)
			}
			if startup.Mode != tc.want {
				t.Fatalf("Mode = %+v, want %+v", startup.Mode, tc.want)
			}
		})
	}
}

func TestParseCommandLineMasterKeyPrecedence(t *testing.T) {
	clearStartupEnv(t)

	flagRaw, flagKey := validMasterKey(t, 1)
	envRaw, _ := validMasterKey(t, 100)

	// flag key 覆盖 env key(即使 env 非法也不影响)。
	t.Setenv("PIPEWRIGHT_MASTER_KEY", "not-valid-base64")
	startup, err := parseCommandLine(t, "--master-key="+flagRaw)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != flagKey {
		t.Fatalf("MasterKey = %v, err = %v, want flag key", startup.MasterKey, startup.MasterKeyErr)
	}

	// flag file 覆盖 env key。
	clearStartupEnv(t)
	t.Setenv("PIPEWRIGHT_MASTER_KEY", envRaw)
	filePath := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(filePath, []byte(flagRaw+"\n"), 0o600); err != nil {
		t.Fatalf("write master key file: %v", err)
	}
	startup, err = parseCommandLine(t, "--master-key-file="+filePath)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != flagKey {
		t.Fatalf("MasterKey = %v, err = %v, want file key", startup.MasterKey, startup.MasterKeyErr)
	}

	// 两个 flag 同给:key 优先于 file。
	clearStartupEnv(t)
	startup, err = parseCommandLine(t, "--master-key="+flagRaw, "--master-key-file="+filePath)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != flagKey {
		t.Fatalf("MasterKey = %v, err = %v, want flag key", startup.MasterKey, startup.MasterKeyErr)
	}

	// 显式空 --master-key= 回落 env。
	clearStartupEnv(t)
	t.Setenv("PIPEWRIGHT_MASTER_KEY", envRaw)
	startup, err = parseCommandLine(t, "--master-key=")
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil {
		t.Fatalf("MasterKey = %v, err = %v, want env fallback", startup.MasterKey, startup.MasterKeyErr)
	}
}

func TestParseCommandLineMasterKeyEnvOnly(t *testing.T) {
	clearStartupEnv(t)
	raw, want := validMasterKey(t, 7)
	t.Setenv("PIPEWRIGHT_MASTER_KEY", raw)
	startup, err := parseCommandLine(t)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != want {
		t.Fatalf("MasterKey = %v, err = %v, want env key", startup.MasterKey, startup.MasterKeyErr)
	}

	clearStartupEnv(t)
	filePath := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(filePath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write master key file: %v", err)
	}
	t.Setenv("PIPEWRIGHT_MASTER_KEY_FILE", filePath)
	startup, err = parseCommandLine(t)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != want {
		t.Fatalf("MasterKey = %v, err = %v, want file key", startup.MasterKey, startup.MasterKeyErr)
	}
}

func TestParseCommandLineInvalidMasterKeyIsNonFatal(t *testing.T) {
	clearStartupEnv(t)
	const secret = "sentinel-not-base64-value"
	startup, err := parseCommandLine(t, "--master-key="+secret)
	if err != nil {
		t.Fatalf("ParseCommandLine must not fail on bad key: %v", err)
	}
	if startup.MasterKeyErr == nil {
		t.Fatal("MasterKeyErr = nil, want decode error")
	}
	if strings.Contains(startup.MasterKeyErr.Error(), secret) {
		t.Fatalf("error %q leaks key content", startup.MasterKeyErr)
	}
}

func TestParseCommandLineHelp(t *testing.T) {
	clearStartupEnv(t)
	t.Setenv("PIPEWRIGHT_MASTER_KEY", "sentinel-secret-master-key")
	t.Setenv("PIPEWRIGHT_ADMIN_PASSWORD", "sentinel-secret-password")

	for _, arg := range []string{"--help", "-h"} {
		var buf bytes.Buffer
		_, err := ParseCommandLine([]string{arg}, &buf)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("%s: err = %v, want flag.ErrHelp", arg, err)
		}
		out := buf.String()
		if !strings.Contains(out, "Usage: pipewright") || !strings.Contains(out, "PIPEWRIGHT_ADDR") || !strings.Contains(out, "YAML startup settings file") {
			t.Fatalf("%s: usage missing expected content:\n%s", arg, out)
		}
		if strings.Contains(out, "sentinel-secret") {
			t.Fatalf("%s: usage leaks env secrets:\n%s", arg, out)
		}
	}
}

func TestParseCommandLineRejectsUnknownAndPositionalArgs(t *testing.T) {
	clearStartupEnv(t)

	for _, args := range [][]string{
		{"--nope"},
		{"serve"},
		{"--multi-tenant", "true"},
	} {
		_, err := parseCommandLine(t, args...)
		if err == nil {
			t.Fatalf("%v: want error, got nil", args)
		}
		if errors.Is(err, flag.ErrHelp) {
			t.Fatalf("%v: want config error, got ErrHelp", args)
		}
	}
	if _, err := parseCommandLine(t, "--nope"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("unknown flag error %v does not name the flag", err)
	}
}

func TestParseCommandLineDBDriver(t *testing.T) {
	clearStartupEnv(t)

	if _, err := parseCommandLine(t, "--db-driver=bogus"); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("bogus driver error = %v, want mention of value", err)
	}

	// mysql 缺 DSN 不在解析期报错,保留 StoreConfig 单一校验点。
	startup, err := parseCommandLine(t, "--db-driver=mysql")
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if _, _, err := startup.Config.StoreConfig(); err == nil {
		t.Fatal("StoreConfig should reject mysql without DSN")
	}
}

func TestValidDBDriver(t *testing.T) {
	cases := []struct {
		driver string
		want   bool
	}{
		{"", true},
		{"sqlite", true},
		{"mysql", true},
		{"postgres", true},
		{"sqlserver", true},
		{"dm", true},
		{"MySQL", false},
		{"oracle", false},
	}
	for _, tc := range cases {
		if got := ValidDBDriver(tc.driver); got != tc.want {
			t.Fatalf("ValidDBDriver(%q) = %v, want %v", tc.driver, got, tc.want)
		}
	}
}

func writeStartupConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pipewright.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	return path
}

func TestParseCommandLineConfigFile(t *testing.T) {
	clearStartupEnv(t)
	raw, wantKey := validMasterKey(t, 11)
	path := writeStartupConfig(t, `
addr: ":18080"
data-dir: /tmp/cfg-data
db-driver: postgres
db-dsn: postgres://cfg
db: /tmp/cfg.db
admin-username: cfgadmin
admin-password: cfg-pass
master-key: `+raw+`
multi-tenant: true
local-gitea-origin: http://localhost:3000
local-gitea-repos: team/cfg.git
`)

	startup, err := parseCommandLine(t, "--config="+path)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	want := Config{
		Addr:          ":18080",
		DataDir:       "/tmp/cfg-data",
		DBDriver:      "postgres",
		DBDSN:         "postgres://cfg",
		DBPath:        "/tmp/cfg.db",
		AdminUsername: "cfgadmin",
		AdminPassword: "cfg-pass",
	}
	if startup.Config != want {
		t.Fatalf("Config = %+v, want %+v", startup.Config, want)
	}
	if startup.Mode != (MultiTenantMode{Enabled: true, Explicit: true}) {
		t.Fatalf("Mode = %+v, want enabled", startup.Mode)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != wantKey {
		t.Fatalf("MasterKey = %v, err = %v, want file key", startup.MasterKey, startup.MasterKeyErr)
	}
	if startup.LocalGiteaOrigin != "http://localhost:3000" || startup.LocalGiteaRepos != "team/cfg.git" {
		t.Fatalf("LocalGitea = %q/%q", startup.LocalGiteaOrigin, startup.LocalGiteaRepos)
	}
}

func TestParseCommandLineConfigFileEmpty(t *testing.T) {
	clearStartupEnv(t)
	path := writeStartupConfig(t, "")

	startup, err := parseCommandLine(t, "--config="+path)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	want := Config{
		Addr:          DefaultAddr,
		DataDir:       DefaultDataDir,
		DBDriver:      DefaultDBDriver,
		DBDSN:         "",
		DBPath:        DefaultDBPath,
		AdminUsername: DefaultAdminUsername,
		AdminPassword: "",
	}
	if startup.Config != want {
		t.Fatalf("Config = %+v, want defaults %+v", startup.Config, want)
	}
	if startup.Mode != (MultiTenantMode{}) {
		t.Fatalf("Mode = %+v, want zero", startup.Mode)
	}
	if !errors.Is(startup.MasterKeyErr, ErrNoMasterKey) {
		t.Fatalf("MasterKeyErr = %v, want ErrNoMasterKey", startup.MasterKeyErr)
	}
}

func TestParseCommandLineConfigFilePrecedence(t *testing.T) {
	// env 覆盖文件值。
	clearStartupEnv(t)
	path := writeStartupConfig(t, "addr: \":18080\"\nadmin-password: file-pass\ndb-dsn: file-dsn\n")
	t.Setenv("PIPEWRIGHT_ADDR", ":19090")
	t.Setenv("PIPEWRIGHT_ADMIN_PASSWORD", "env-pass")
	startup, err := parseCommandLine(t, "--config="+path)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.Config.Addr != ":19090" || startup.Config.AdminPassword != "env-pass" {
		t.Fatalf("Config = %+v, want env values", startup.Config)
	}
	if startup.Config.DBDSN != "file-dsn" {
		t.Fatalf("DBDSN = %q, want file value", startup.Config.DBDSN)
	}

	// flag 覆盖 env 与文件值。
	clearStartupEnv(t)
	t.Setenv("PIPEWRIGHT_ADDR", ":19090")
	startup, err = parseCommandLine(t, "--config="+path, "--addr=:17070")
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.Config.Addr != ":17070" {
		t.Fatalf("Addr = %q, want flag value", startup.Config.Addr)
	}
}

func TestParseCommandLineConfigFileMultiTenant(t *testing.T) {
	cases := []struct {
		name  string
		env   string
		envOn bool
		file  string
		args  []string
		want  MultiTenantMode
	}{
		{name: "file true", file: "multi-tenant: true\n", want: MultiTenantMode{Enabled: true, Explicit: true}},
		{name: "file false", file: "multi-tenant: false\n", want: MultiTenantMode{Explicit: true}},
		{name: "file absent", file: "addr: \":18080\"\n", want: MultiTenantMode{}},
		{name: "env true beats file false", env: "true", envOn: true, file: "multi-tenant: false\n", want: MultiTenantMode{Enabled: true, Explicit: true}},
		{name: "flag false beats env and file", env: "true", envOn: true, file: "multi-tenant: true\n", args: []string{"--multi-tenant=false"}, want: MultiTenantMode{Explicit: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearStartupEnv(t)
			if tc.envOn {
				t.Setenv("PIPEWRIGHT_MULTI_TENANT", tc.env)
			}
			path := writeStartupConfig(t, tc.file)
			args := append([]string{"--config=" + path}, tc.args...)
			startup, err := parseCommandLine(t, args...)
			if err != nil {
				t.Fatalf("ParseCommandLine: %v", err)
			}
			if startup.Mode != tc.want {
				t.Fatalf("Mode = %+v, want %+v", startup.Mode, tc.want)
			}
		})
	}
}

func TestParseCommandLineConfigFileMasterKey(t *testing.T) {
	// 仅文件 master-key。
	clearStartupEnv(t)
	raw, wantKey := validMasterKey(t, 21)
	path := writeStartupConfig(t, "master-key: "+raw+"\n")
	startup, err := parseCommandLine(t, "--config="+path)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != wantKey {
		t.Fatalf("MasterKey = %v, err = %v, want file key", startup.MasterKey, startup.MasterKeyErr)
	}

	// 仅文件 master-key-file。
	clearStartupEnv(t)
	keyPath := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(keyPath, []byte(raw+"\n"), 0o600); err != nil {
		t.Fatalf("write master key file: %v", err)
	}
	path = writeStartupConfig(t, "master-key-file: "+keyPath+"\n")
	startup, err = parseCommandLine(t, "--config="+path)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != wantKey {
		t.Fatalf("MasterKey = %v, err = %v, want key file", startup.MasterKey, startup.MasterKeyErr)
	}

	// env key 覆盖文件 key。
	clearStartupEnv(t)
	envRaw, envKey := validMasterKey(t, 61)
	fileRaw, _ := validMasterKey(t, 101)
	t.Setenv("PIPEWRIGHT_MASTER_KEY", envRaw)
	path = writeStartupConfig(t, "master-key: "+fileRaw+"\n")
	startup, err = parseCommandLine(t, "--config="+path)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != envKey {
		t.Fatalf("MasterKey = %v, err = %v, want env key", startup.MasterKey, startup.MasterKeyErr)
	}

	// flag key 覆盖 env 与文件。
	clearStartupEnv(t)
	flagRaw, flagKey := validMasterKey(t, 141)
	startup, err = parseCommandLine(t, "--config="+path, "--master-key="+flagRaw)
	if err != nil {
		t.Fatalf("ParseCommandLine: %v", err)
	}
	if startup.MasterKeyErr != nil || startup.MasterKey == nil || *startup.MasterKey != flagKey {
		t.Fatalf("MasterKey = %v, err = %v, want flag key", startup.MasterKey, startup.MasterKeyErr)
	}

	// 文件中的非法 key 与 env 一致:非致命,仅记录错误。
	clearStartupEnv(t)
	path = writeStartupConfig(t, "master-key: not-valid-base64\n")
	startup, err = parseCommandLine(t, "--config="+path)
	if err != nil {
		t.Fatalf("ParseCommandLine must not fail on bad key: %v", err)
	}
	if startup.MasterKeyErr == nil || startup.MasterKey != nil {
		t.Fatalf("MasterKey = %v, err = %v, want decode error", startup.MasterKey, startup.MasterKeyErr)
	}
}

func TestParseCommandLineConfigFileErrors(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		missing  bool
		emptyArg bool
		want     string
	}{
		{name: "missing file", missing: true, want: "read config file"},
		{name: "empty --config", emptyArg: true, want: "--config must not be empty"},
		{name: "unknown key", content: "nope: 1\n", want: "nope"},
		{name: "empty addr", content: "addr: \"\"\n", want: "addr must not be empty"},
		{name: "empty data-dir", content: "data-dir: \"  \"\n", want: "data-dir must not be empty"},
		{name: "invalid driver", content: "db-driver: oracle\n", want: "oracle"},
		{name: "loose bool", content: "multi-tenant: yes\n", want: "must be true or false"},
		{name: "multiple documents", content: "addr: \":1\"\n---\naddr: \":2\"\n", want: "single YAML document"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearStartupEnv(t)
			arg := "--config="
			switch {
			case tc.emptyArg:
			case tc.missing:
				arg = "--config=" + filepath.Join(t.TempDir(), "absent.yaml")
			default:
				arg = "--config=" + writeStartupConfig(t, tc.content)
			}
			_, err := parseCommandLine(t, arg)
			if err == nil {
				t.Fatalf("want error mentioning %q, got nil", tc.want)
			}
			if errors.Is(err, flag.ErrHelp) {
				t.Fatalf("want config error, got ErrHelp")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}
