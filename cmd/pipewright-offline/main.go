// Command pipewright-offline verifies full delivery bundles and coordinates
// the site's trusted, local deployment driver. It never contacts a controller.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/huangchengsir/pipewright/internal/offline/bundle"
)

type driver string

// The acknowledgement binds the controller to the exact verified package.
// Do not print child stdout/stderr or include it in the signed receipt.
func (d driver) Phase(ctx context.Context, phase, dir string, v bundle.Verified) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	path := string(d)
	info, e := os.Lstat(path)
	if !filepath.IsAbs(path) || e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return bundle.ErrPreflight
	}
	raw, e := json.Marshal(v)
	if e != nil {
		return bundle.ErrInvalid
	}
	cmd := exec.CommandContext(ctx, path, phase)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(raw)
	cmd.WaitDelay = 3 * time.Second
	expected := "ok " + v.Digest + "\n"
	out := &limited{remaining: len(expected)}
	cmd.Stdout = out
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 10 && ctx.Err() == nil {
		return bundle.ErrInstall
	}
	if err != nil || string(out.data) != expected {
		return bundle.ErrReconcile
	}
	return nil
}

type limited struct {
	remaining int
	data      []byte
}

func (w *limited) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, bundle.ErrInvalid
	}
	w.remaining -= len(p)
	w.data = append(w.data, p...)
	return len(p), nil
}

var usage = errors.New("usage: pipewright-offline keygen FILE | verify -issuer FILE PACKAGE | preflight -site FILE PACKAGE | install -site FILE -confirm DIGEST -maintenance -backup ID -drill ID [-irreversible] PACKAGE")

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 2 && args[0] == "keygen" {
		pub, e := bundle.NewKey(args[1])
		if e != nil {
			return e
		}
		_, e = fmt.Fprintln(out, pub)
		return e
	}
	if len(args) < 2 {
		return usage
	}
	action := args[0]
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var siteFile, issuer string
	var c bundle.Confirmation
	flags.StringVar(&issuer, "issuer", "", "trusted issuer public key file")
	flags.StringVar(&siteFile, "site", "", "trusted site profile")
	flags.StringVar(&c.Digest, "confirm", "", "digest from preflight")
	flags.BoolVar(&c.Window, "maintenance", false, "approved maintenance window")
	flags.BoolVar(&c.Irreversible, "irreversible", false, "approved irreversible database recovery")
	flags.StringVar(&c.Backup, "backup", "", "verified backup reference")
	flags.StringVar(&c.Drill, "drill", "", "verified recovery drill reference")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 1 {
		return usage
	}
	src, e := os.Open(flags.Arg(0))
	if e != nil {
		return bundle.ErrInvalid
	}
	defer src.Close()
	enc := json.NewEncoder(out)
	if action == "verify" {
		pub, e := publicFile(issuer)
		if e != nil {
			return e
		}
		v, e := bundle.Verify(src, pub)
		if e != nil {
			return e
		}
		return enc.Encode(v)
	}
	if action != "preflight" && action != "install" {
		return usage
	}
	var site bundle.Site
	raw, e := os.ReadFile(siteFile)
	if e != nil || json.Unmarshal(raw, &site) != nil || !filepath.IsAbs(site.KeyFile) {
		return bundle.ErrPreflight
	}
	key, e := bundle.ReadKey(site.KeyFile)
	if e != nil {
		return e
	}
	defer clear(key)
	i := bundle.Installer{Site: site, Runtime: driver(site.Driver)}
	if site.Driver == "compose-static" {
		if site.Static == nil {
			return bundle.ErrPreflight
		}
		i.Runtime = &staticRuntime{config: *site.Static}
	}
	if action == "preflight" {
		v, e := i.Preflight(ctx, src, key)
		if e != nil {
			return e
		}
		return enc.Encode(v)
	}
	receipt, e := i.Install(ctx, src, key, c)
	if receipt.ID != "" {
		if err := enc.Encode(receipt); err != nil {
			return err
		}
	}
	return e
}

func publicFile(path string) (ed25519.PublicKey, error) {
	raw, e := os.ReadFile(path)
	pub, decodeErr := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(raw)))
	if e != nil || decodeErr != nil || len(pub) != ed25519.PublicKeySize {
		return nil, bundle.ErrKey
	}
	return pub, nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if e := run(ctx, os.Args[1:], os.Stdout); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
