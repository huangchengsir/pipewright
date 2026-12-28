// Command pipewright-agent makes outbound requests only to its configured
// HTTPS controller. The enrollment code is read once from stdin.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/huangchengsir/pipewright/internal/agentwire"
)

var (
	errAuth   = errors.New("device identity rejected, expired or revoked")
	errConfig = errors.New("invalid HTTPS address or private identity file")
)

type identity struct{ Server, ID, Token string }
type client struct {
	http *http.Client
	identity
	execute func(context.Context, agentwire.Job, chan<- agentwire.Line) agentwire.Result
}

func main() {
	server := flag.String("server", "", "Pipewright HTTPS origin")
	file := flag.String("identity", "", "private device identity path")
	rotate := flag.Bool("rotate", false, "rotate device key and request approval again")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, strings.TrimSuffix(*server, "/"), *file, *rotate); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, server, file string, rotate bool) error {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || file == "" {
		return errConfig
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	if runtime.GOOS == "linux" {
		if os.Geteuid() == 0 {
			return errors.New("run Agent as a dedicated unprivileged account")
		}
		if _, e := exec.LookPath("docker"); e != nil {
			return errors.New("Docker CLI required")
		}
	}
	c := &client{http: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, execute: executeDocker}
	info, err := os.Lstat(file)
	create := errors.Is(err, os.ErrNotExist)
	if create {
		if rotate {
			return errConfig
		}
		fmt.Fprintln(os.Stderr, "Enter the one-time pairing code on stdin")
		code, err := bufio.NewReader(io.LimitReader(os.Stdin, 200)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return errConfig
		}
		id, key, ok := strings.Cut(strings.TrimSpace(code), ".")
		if !ok || len(id) != 36 || len(key) != 64 {
			return errConfig
		}
		c.identity = identity{server, id, key}
	} else {
		if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
			return errConfig
		}
		data, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(data, &c.identity) != nil || c.Server != server || len(c.ID) != 36 || len(c.Token) != 64 {
			return errConfig
		}
	}
	if create || rotate {
		action := "enroll"
		if rotate {
			action = "rotate"
		}
		next := identity{server, c.ID, agentwire.Token()}
		data, _ := json.Marshal(next)
		tmp, err := os.CreateTemp(filepath.Dir(file), ".agent-*")
		if err != nil {
			return errConfig
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(data)
		syncErr := tmp.Sync()
		if tmp.Close() != nil || syncErr != nil || err != nil {
			return errConfig
		}
		if _, err = c.call(ctx, agentwire.Request{Action: action, Platform: platform, Fingerprint: agentwire.Digest([]byte(next.Token))}); err != nil {
			return errors.New("enrollment failed, check pairing code, platform and TLS trust")
		}
		if err = os.Rename(tmp.Name(), file); err != nil {
			return errConfig
		}
		c.identity = next
	}
	fmt.Fprintln(os.Stderr, "Device SHA-256 fingerprint", agentwire.Digest([]byte(c.Token)))
	var workers sync.WaitGroup
	defer workers.Wait()
	for ctx.Err() == nil {
		response, err := c.call(ctx, agentwire.Request{Action: "poll"})
		if errors.Is(err, errAuth) {
			return err
		}
		if response.State == "unsupported" {
			return errors.New("platform registered, native execution unavailable")
		}
		if err == nil && response.Job != nil {
			job := *response.Job
			workers.Go(func() { c.work(ctx, job) })
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return ctx.Err()
}

func (c *client) call(ctx context.Context, in agentwire.Request) (agentwire.Response, error) {
	var out agentwire.Response
	b, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.Server+"/api/agent/v1", bytes.NewReader(b))
	if err != nil {
		return out, errConfig
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.ID+"."+c.Token)
	res, err := c.http.Do(req)
	if err != nil {
		return out, errors.New("agent connection failed")
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict:
		return out, errAuth
	case http.StatusOK:
		if json.NewDecoder(io.LimitReader(res.Body, agentwire.MaxMessage)).Decode(&out) == nil {
			return out, nil
		}
	}
	return agentwire.Response{}, errors.New("agent controller unavailable")
}

func (c *client) retry(ctx context.Context, req agentwire.Request) (agentwire.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	for {
		out, err := c.call(ctx, req)
		if err == nil || errors.Is(err, errAuth) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// At-most-once start. Only cursor-addressed output and final receipts can be
// retransmitted after a dropped response. Heartbeats propagate cancellation.
func (c *client) work(parent context.Context, job agentwire.Job) {
	req := agentwire.Request{ID: job.ID, Lease: job.Lease, Action: "start"}
	if job.Validate() != nil {
		return
	}
	out, err := c.call(parent, req)
	if err != nil || out.Cancel {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Hour)
	defer cancel()
	lines := make(chan agentwire.Line, 128)
	done := make(chan agentwire.Result, 1)
	go func() { done <- c.execute(ctx, job, lines); close(lines) }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	req.Action = "update"
	var result agentwire.Result
	running := true
	for running {
		select {
		case line, ok := <-lines:
			if !ok {
				result = <-done
				running = false
			} else {
				req.Lines = append(req.Lines, line)
			}
			if ok && len(req.Lines) < 64 {
				continue
			}
		case <-tick.C:
		}
		if !running && len(req.Lines) == 0 {
			break
		}
		ack, err := c.retry(ctx, req)
		if err != nil || ack.Cancel {
			cancel()
			if running {
				result = <-done
			}
			break
		}
		req.Cursor += int64(len(req.Lines))
		req.Lines = nil
	}
	req.Action = "finish"
	req.Lines = nil
	req.Result = &result
	_, _ = c.retry(context.WithoutCancel(parent), req)
}
