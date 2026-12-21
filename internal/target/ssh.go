package target

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// dialTimeout 是 TCP 拨号 + SSH 握手的兜底超时(ctx 无 deadline 时生效)。
const dialTimeout = 10 * time.Second

// sshDialer 是基于 golang.org/x/crypto/ssh 的默认 SSHDialer 实现。
//
// AC-SEC-02:cmd 以 []string(程序 + 参数)传入,经 quoteArgs 对各参数 POSIX shell 转义
// 后再交 session.Run。调用方**不**拼接原始 shell 字符串,杜绝命令注入(参数中的
// `; rm -rf /`、`$(...)`、反引号等被当作字面量,绝不被远端 shell 解释执行)。
//
// HostKeyCallback:本期 dev 用 InsecureIgnoreHostKey 以便对 localhost 真测。
// ⚠️ DEFERRED(生产硬性):生产必须固定 known_hosts(ssh.FixedHostKey / knownhosts.New),
// 否则无法防 MITM。本机自测场景无 known_hosts,故暂放宽;切勿带此设置上生产。
type sshDialer struct{}

func (sshDialer) Run(ctx context.Context, addr string, cfg SSHConfig, cmd []string) (*ExecResult, error) {
	auth, err := authMethods(cfg)
	if err != nil {
		return nil, NotStarted(err)
	}

	clientCfg := &ssh.ClientConfig{
		User: cfg.User,
		Auth: auth,
		// DEFERRED:生产应固定 known_hosts(见上方类型注释)。
		HostKeyCallback: configuredHostKey(cfg),
		Timeout:         resolveTimeout(ctx),
	}

	client, cleanup, err := dialSSH(ctx, addr, clientCfg)
	if err != nil {
		return nil, NotStarted(err)
	}
	defer cleanup()
	defer func() { _ = client.Close() }()

	session, err := client.NewSession()
	if err != nil {
		return nil, NotStarted(ErrUnreachable)
	}
	defer func() { _ = session.Close() }()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	// AC-SEC-02:array → 安全转义的单行命令(各参数 %q POSIX 转义),不让调用方拼 shell。
	runErr := runWithContext(ctx, session, quoteArgs(cmd))

	res := &ExecResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}

	if runErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(runErr, &exitErr) {
			// 远端命令以非零退出:不是连接错误,exitCode 据实回传。
			res.ExitCode = exitErr.ExitStatus()
			return res, nil
		}
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			return nil, runErr
		}
		return nil, runErr
	}
	res.ExitCode = 0
	return res, nil
}

// RunWithStdin 同 Run,但把 stdin 接到远端命令标准输入(供 `cat > file` 流式上传产物字节)。
// 与 Run 同样的连接/认证/超时/退出码语义;stdin 读尽即由 session 关闭远端 stdin。
func (sshDialer) RunWithStdin(ctx context.Context, addr string, cfg SSHConfig, cmd []string, stdin io.Reader) (*ExecResult, error) {
	auth, err := authMethods(cfg)
	if err != nil {
		return nil, NotStarted(err)
	}
	clientCfg := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            auth,
		HostKeyCallback: configuredHostKey(cfg),
		Timeout:         resolveTimeout(ctx),
	}
	client, cleanup, err := dialSSH(ctx, addr, clientCfg)
	if err != nil {
		return nil, NotStarted(err)
	}
	defer cleanup()
	defer func() { _ = client.Close() }()

	session, err := client.NewSession()
	if err != nil {
		return nil, NotStarted(ErrUnreachable)
	}
	defer func() { _ = session.Close() }()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr
	session.Stdin = stdin // 产物字节经 stdin 流式喂给远端 `cat > file`(无 argv 长度限)。

	runErr := runWithContext(ctx, session, quoteArgs(cmd))
	res := &ExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if runErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitStatus()
			return res, nil
		}
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			return nil, runErr
		}
		return nil, runErr
	}
	res.ExitCode = 0
	return res, nil
}

// RunStream 建连后在 session 上启动 cmd 并返回 stdout 流。底层 client/session 的生命周期
// 绑定到返回的 ReadCloser:Close()(或 ctx 取消)即关 session + client,释放远端进程与 TCP。
//
// AC-SEC-02:cmd 经 quoteArgs 各参数 POSIX 转义后 Start,杜绝注入(同 Run)。
func (sshDialer) RunStream(ctx context.Context, addr string, cfg SSHConfig, cmd []string) (io.ReadCloser, error) {
	auth, err := authMethods(cfg)
	if err != nil {
		return nil, err
	}

	clientCfg := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            auth,
		HostKeyCallback: configuredHostKey(cfg),
		Timeout:         resolveTimeout(ctx),
	}

	d := net.Dialer{Timeout: clientCfg.Timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%w", classifyDialErr(err))
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, clientCfg)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w", classifyHandshakeErr(err))
	}
	client := ssh.NewClient(sshConn, chans, reqs)

	session, err := client.NewSession()
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("%w", ErrUnreachable)
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		_ = session.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w", ErrUnreachable)
	}

	if err := session.Start(quoteArgs(cmd)); err != nil {
		_ = session.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w", ErrUnreachable)
	}

	rc := &streamReadCloser{
		r:       stdout,
		session: session,
		client:  client,
	}

	// ctx 取消时主动收尾(客户端断开 / 超时):杀远端进程并关 session/client,防泄漏挂死。
	stop := make(chan struct{})
	rc.stop = stop
	go func() {
		select {
		case <-ctx.Done():
			rc.Close()
		case <-stop:
		}
	}()

	return rc, nil
}

// RunInteractive 建连后请求 PTY、接好 stdin/stdout/stderr,启动 cmd 并返回双向 Session
// (Story 6.4;FR-18)。底层 client/session 的生命周期绑定到返回的 Session:Close()(或
// ctx 取消)即关 session + client,释放远端 PTY/进程与 TCP(不泄漏)。
//
// AC-SEC-02:cmd 经 quoteArgs 各参数 POSIX 转义后作为单行命令 Start(同 Run/RunStream),
// 杜绝注入(`docker exec -it <id> <shell>` 各参数被当字面量,绝不被远端 shell 二次解释)。
func (sshDialer) RunInteractive(ctx context.Context, addr string, cfg SSHConfig, cmd []string) (Session, error) {
	auth, err := authMethods(cfg)
	if err != nil {
		return nil, err
	}

	clientCfg := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            auth,
		HostKeyCallback: configuredHostKey(cfg),
		Timeout:         resolveTimeout(ctx),
	}

	// During setup parent cancellation must interrupt even a blocked SSH channel
	// request. After setup, only Session.Close owns transport teardown so it can
	// send SIGKILL first. Detach inheritance and explicitly hand off cancellation.
	creationCtx, cancelCreation := context.WithCancel(context.WithoutCancel(ctx))
	parentForwarded := make(chan struct{})
	stopParent := context.AfterFunc(ctx, func() { cancelCreation(); close(parentForwarded) })
	defer stopParent()
	creationExpired := make(chan struct{})
	timer := time.AfterFunc(15*time.Second, func() { cancelCreation(); close(creationExpired) })
	client, cleanup, err := dialSSH(creationCtx, addr, clientCfg)
	if err != nil {
		timer.Stop()
		cancelCreation()
		return nil, err
	}
	established := false
	defer func() {
		timer.Stop()
		if !established {
			cancelCreation()
			cleanup()
		}
	}()
	session, err := client.NewSession()
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("%w", ErrUnreachable)
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		_ = session.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w", ErrUnreachable)
	}
	// stdout + stderr 合流到同一个管道(交互终端里二者本就交织呈现)。
	pr, pw := io.Pipe()
	session.Stdout = pw
	session.Stderr = pw

	// 请求 PTY。xterm + 合理初值;后续 WindowChange 据前端 fit 调整。
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := session.RequestPty("xterm-256color", 24, 80, modes); err != nil {
		_ = session.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w", ErrUnreachable)
	}

	if err := session.Start(quoteArgs(cmd)); err != nil {
		_ = session.Close()
		_ = client.Close()
		return nil, fmt.Errorf("%w", ErrUnreachable)
	}

	if !timer.Stop() {
		<-creationExpired
	}
	// Join a cancellation callback already in flight. If stopping wins, later
	// parent cancellation is handled by the established-session watcher below.
	if !stopParent() {
		<-parentForwarded
	}
	creationErr := creationCtx.Err()
	if creationErr == nil {
		creationErr = ctx.Err()
	}
	if creationErr != nil {
		_ = pw.Close()
		_ = pr.Close()
		return nil, creationErr
	}
	established = true
	is := &interactiveSession{
		cleanup: func() { cancelCreation(); cleanup() },
		stdin:   stdin,
		out:     pr,
		outW:    pw,
		session: session,
		client:  client,
	}

	// 远端进程退出 → 关 pw 让读侧得到 EOF(否则 Read 永久阻塞)。
	go func() {
		_ = session.Wait()
		_ = pw.Close()
	}()

	// ctx 取消(客户端断开 / 超时)→ 主动收尾,防泄漏挂死。
	stop := make(chan struct{})
	is.stop = stop
	go func() {
		select {
		case <-ctx.Done():
			_ = is.Close()
		case <-stop:
		}
	}()

	return is, nil
}

// interactiveSession 实现 target.Session:把 SSH PTY 会话包成双向 ReadWriteCloser + Resize。
// Close 幂等(防 ctx 协程与调用方并发关 + 多次关)。
type interactiveSession struct {
	cleanup func()
	stdin   io.WriteCloser
	out     io.Reader // io.Pipe 读端(stdout+stderr 合流)
	outW    io.Closer // io.Pipe 写端(Close 时一并关,解阻塞 Wait 协程外的 Read)
	session *ssh.Session
	client  *ssh.Client
	stop    chan struct{}
	once    sync.Once
}

func (s *interactiveSession) Read(p []byte) (int, error)  { return s.out.Read(p) }
func (s *interactiveSession) Write(p []byte) (int, error) { return s.stdin.Write(p) }

// Resize 通知远端 PTY 调整窗口(列 cols × 行 rows)。非法尺寸归一为 1;失败忽略(非致命)。
func (s *interactiveSession) Resize(cols, rows int) error {
	if cols <= 0 {
		cols = 1
	}
	if rows <= 0 {
		rows = 1
	}
	return s.session.WindowChange(rows, cols)
}

func (s *interactiveSession) Close() error {
	s.once.Do(func() {
		if s.stop != nil {
			close(s.stop)
		}
		// Give the remote process its best-effort kill signal before closing the
		// transport. A peer that stops reading must not block Signal (or the
		// subsequent channel close) indefinitely: closing the raw socket unblocks
		// SSH's writer, and cleanup is safe when cancellation races this timer.
		cleanup := func() {
			if s.cleanup != nil {
				s.cleanup()
			} else {
				_ = s.client.Close()
			}
		}
		timer := time.AfterFunc(250*time.Millisecond, cleanup)
		defer func() { timer.Stop(); cleanup() }()
		// 先发 SIGKILL 杀远端 shell/容器 exec(否则远端进程驻留);忽略错误。
		_ = s.session.Signal(ssh.SIGKILL)
		_ = s.stdin.Close()
		_ = s.session.Close()
		_ = s.client.Close()
		_ = s.outW.Close() // 解阻塞任何在 Read 上等待的读者
	})
	return nil
}

// streamReadCloser 把 SSH session 的 stdout 包成 ReadCloser,Close 时杀远端进程并关 session/client。
// Close 幂等(防多次关 + ctx 协程与调用方并发关)。
type streamReadCloser struct {
	r       io.Reader
	session *ssh.Session
	client  *ssh.Client
	stop    chan struct{}
	once    sync.Once
}

func (s *streamReadCloser) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *streamReadCloser) Close() error {
	s.once.Do(func() {
		if s.stop != nil {
			close(s.stop)
		}
		// 先发 SIGKILL 杀远端 tail -f / journalctl -f(否则远端进程驻留);忽略错误。
		_ = s.session.Signal(ssh.SIGKILL)
		_ = s.session.Close()
		_ = s.client.Close()
	})
	return nil
}

// runWithContext 在 session 上跑 cmd,并让 ctx 取消/超时能中断阻塞的 Run。
func runWithContext(ctx context.Context, session *ssh.Session, cmd string) error {
	if err := ctx.Err(); err != nil {
		return NotStarted(err)
	}
	// A Start request may have reached the peer even when its reply is lost.
	if err := session.Start(cmd); err != nil {
		return OutcomeUnknown(ErrUnreachable)
	}
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()
	select {
	case <-ctx.Done():
		// dialSSH closes the socket, unblocking Run and its output pumps.
		<-done
		return OutcomeUnknown(ctx.Err())
	case err := <-done:
		if err == nil {
			return nil
		}
		var exited *ssh.ExitError
		if errors.As(err, &exited) {
			return err
		}
		return OutcomeUnknown(ErrUnreachable)
	}
}

// authMethods 据 cfg 装配 SSH 认证法(私钥优先,否则口令)。明文仅进程内,不外泄。
func authMethods(cfg SSHConfig) ([]ssh.AuthMethod, error) {
	if cfg.PrivateKey != "" {
		signer, err := ssh.ParsePrivateKey([]byte(cfg.PrivateKey))
		if err != nil {
			// 解析失败:不回显私钥内容,只给干净领域错误。
			return nil, ErrInvalidCredential
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	}
	if cfg.Password != "" {
		return []ssh.AuthMethod{ssh.Password(cfg.Password)}, nil
	}
	return nil, ErrInvalidCredential
}

// resolveTimeout 取 ctx 剩余时间作为拨号超时;无 deadline 时用 dialTimeout 兜底。
func resolveTimeout(ctx context.Context) time.Duration {
	limit := dialTimeout
	if opts, ok := ctx.Value(transferTimeoutKey{}).(transferTimeouts); ok && opts.connect > 0 {
		limit = opts.connect
	}
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 {
			if d < limit {
				return d
			}
			return limit
		}
		return time.Millisecond // 已超时:让拨号立即失败
	}
	return limit
}

// classifyDialErr 把 TCP 拨号错误映射为干净领域错误(绝不含内部地址/栈)。
func classifyDialErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrUnreachable
	}
	return ErrUnreachable
}

// classifyHandshakeErr 把 SSH 握手错误映射:认证类 → ErrAuth,其余 → ErrUnreachable。
// 仅看错误**类别**,绝不透传可能含敏感细节的原始文本。
func classifyHandshakeErr(err error) error {
	if errors.Is(err, ErrHostIdentity) {
		return ErrHostIdentity
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "unable to authenticate") ||
		strings.Contains(msg, "auth") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "no supported methods") {
		return ErrAuth
	}
	return ErrUnreachable
}

// quoteArgs 把命令 array 转为安全的单行 shell 命令:程序名 + 各参数经 POSIX 单引号转义。
// AC-SEC-02 防注入核心:参数里的特殊字符(空格、`;`、`$()`、反引号、引号)全被当字面量。
func quoteArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = shellQuote(a)
	}
	return strings.Join(parts, " ")
}

// shellQuote 对单个参数做 POSIX 单引号转义。空串 → ”。内部单引号用 '\” 序列拼接。
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	// 若全为安全字符,免引号(更可读;不影响安全)。
	safe := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == '/' || r == ':' || r == '=' || r == '@') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Every ordinary team connection has an administrator-approved pinned host key.
// Empty is retained exclusively for the existing single-admin compatibility path.
func configuredHostKey(cfg SSHConfig) ssh.HostKeyCallback {
	if cfg.HostKey != "" {
		return secretHostKey(cfg.HostKey)
	}
	return ssh.InsecureIgnoreHostKey() //nolint:gosec // Legacy/admin unassigned policy; team assignment requires a key.
}
