// Package agentwire defines the outbound Agent protocol. Neither the CLI nor
// its jobs link the control plane's database, SSH, vault or auth packages.
package agentwire

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path"
	"regexp"
	"strconv"
	"strings"
)

const (
	MaxWorkspace = 32 << 20
	MaxMessage   = 48 << 20
	MaxLogLine   = 64 << 10
)

var ErrInvalid = errors.New("invalid agent message or unsupported job")

func Digest(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
func Token() string             { var b [32]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

type Request struct {
	Action      string
	Platform    string  `json:",omitempty"`
	Fingerprint string  `json:",omitempty"`
	ID          string  `json:",omitempty"`
	Lease       string  `json:",omitempty"`
	Cursor      int64   `json:",omitempty"`
	Lines       []Line  `json:",omitempty"`
	Result      *Result `json:",omitempty"`
}

type Response struct {
	State  string
	Slots  int
	Cancel bool
	Job    *Job `json:",omitempty"`
}
type Line struct{ Stream, Text string }
type Archive struct {
	Bytes  []byte
	SHA256 string
}
type Job struct {
	ID, Lease      string
	Image, Workdir string
	Env, Command   []string
	CPU, Memory    string
	Workspace      Archive
}
type Result struct {
	ExitCode          int
	Canceled, Unknown bool
	Workspace         Archive
}

var (
	imageName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@-]{0,254}$`)
	envName   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	memory    = regexp.MustCompile(`^([0-9]{1,10})([bkmg]?)$`)
)

func (j *Job) Validate() error {
	if !imageName.MatchString(j.Image) || strings.ContainsAny(j.Workdir, "\x00\r\n") || path.Clean(j.Workdir) != j.Workdir || (j.Workdir != "/workspace" && !strings.HasPrefix(j.Workdir, "/workspace/")) ||
		len(j.Command) < 3 || j.Command[0] != "sh" || j.Command[1] != "-c" || len(j.Command) > 16 || len(j.Env) > 512 {
		return ErrInvalid
	}
	size := len(j.Workdir)
	for _, arg := range j.Command {
		size += len(arg)
		if strings.ContainsRune(arg, 0) {
			return ErrInvalid
		}
	}
	for _, kv := range j.Env {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || !envName.MatchString(key) || strings.ContainsAny(kv, "\x00\r\n") {
			return ErrInvalid
		}
		size += len(kv)
	}
	if size > 512<<10 {
		return ErrInvalid
	}
	if j.CPU == "" {
		j.CPU = "1"
	}
	if j.Memory == "" {
		j.Memory = "1g"
	}
	cpu, err := strconv.ParseFloat(j.CPU, 64)
	if err != nil || !(cpu >= 0.01 && cpu <= 2) {
		return ErrInvalid
	}
	j.CPU = strconv.FormatFloat(cpu, 'f', -1, 64)
	m := memory.FindStringSubmatch(strings.ToLower(j.Memory))
	if len(m) != 3 {
		return ErrInvalid
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	scale := map[string]int64{"": 1, "b": 1, "k": 1024, "m": 1 << 20, "g": 1 << 30}[m[2]]
	if n < 1 || n > (2<<30)/scale || n*scale < 6<<20 {
		return ErrInvalid
	}
	j.Memory = strconv.FormatInt(n*scale, 10)
	return nil
}
