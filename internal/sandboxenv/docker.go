package sandboxenv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/target"
)

const ownerLabel = "pipewright.sandbox"

var dockerID = regexp.MustCompile("^[0-9a-f]{64}$")

type command func(context.Context, ...string) (string, error)
type docker struct {
	key    string
	daemon string
	run    command
}

func dockerProvider(ctx context.Context, t Target, servers target.Service) (provider, error) {
	d := &docker{key: digest(t), daemon: t.Identity, run: local}
	if t.Server != "" {
		ssh, ok := servers.(target.SecretExecutor)
		if !ok {
			return nil, errUnavailable
		}
		snap, e := ssh.Capture(ctx, t.Server)
		if e != nil {
			return nil, errUnavailable
		}
		d.key = digest([]any{t, snap.Fingerprint()})
		d.run = func(ctx context.Context, args ...string) (string, error) {
			out, e := ssh.ExecSecretPinned(ctx, snap, t.HostKey, args, nil)
			if e != nil || out == nil || out.ExitCode != 0 || out.Truncated {
				return "", errUnavailable
			}
			return strings.TrimSpace(string(out.Stdout)), nil
		}
	}
	return d, nil
}

type limited struct{ bytes.Buffer }

func (w *limited) Write(b []byte) (int, error) {
	if w.Len()+len(b) > 1<<20 {
		return 0, errUnavailable
	}
	return w.Buffer.Write(b)
}
func local(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var w limited
	cmd.Stdout = &w
	if cmd.Run() != nil {
		return "", errUnavailable
	}
	return strings.TrimSpace(w.String()), nil
}
func (d *docker) binding() string { return d.key }
func (d *docker) check(ctx context.Context, nodes []Node) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	identity, e := d.run(ctx, "docker", "info", "--format", "{{.ID}}")
	if e != nil || identity != d.daemon {
		return errIdentity
	}
	for _, n := range nodes {
		// Refuse implicit anonymous volumes: cleanup can only own recorded storage.
		text, e := d.run(ctx, "docker", "image", "inspect", "--format", "{{json .Config.Volumes}}", n.Image)
		var volumes map[string]any
		if e != nil || json.Unmarshal([]byte(text), &volumes) != nil {
			return errArtifact
		}
		for path := range volumes {
			if path != n.Data {
				return errArtifact
			}
		}
	}
	return nil
}
func (d *docker) foundation(owner string, nodes []Node, _ string) []Resource {
	resources := []Resource{resource("network", owner, "")}
	for _, n := range nodes {
		resources = append(resources, resource("volume", owner+"-"+n.Name, n.Name))
	}
	return resources
}
func (d *docker) workload(owner string, n Node) Resource {
	return resource("container", owner+"-"+n.Name, n.Name)
}

type volume struct {
	Name, Driver, CreatedAt string
	Labels, Options         map[string]string
}

func (d *docker) volume(ctx context.Context, r Resource, owner string, receipt string) (string, error) {
	text, e := d.run(ctx, "docker", "volume", "inspect", "--format", "{{json .}}", r.Name)
	var v volume
	if e != nil || json.Unmarshal([]byte(text), &v) != nil || v.Name != r.Name || v.Labels[ownerLabel] != owner || v.Labels["pipewright.receipt"] == "" || receipt != "" && v.Labels["pipewright.receipt"] != receipt || v.CreatedAt == "" || v.Driver != "local" || v.Options["type"] != "tmpfs" {
		return "", errIdentity
	}
	return digest(v), nil
}
func (d *docker) create(ctx context.Context, owner string, r Resource, n Node, _ Limits) (string, error) {
	if e := guard(ctx); e != nil {
		return "", e
	}
	label := ownerLabel + "=" + owner
	switch r.Kind {
	case "network":
		id, e := d.run(ctx, "docker", "network", "create", "--internal", "--driver", "bridge", "--label", label, owner)
		if e != nil || !dockerID.MatchString(id) {
			return "", errUnknown
		}
		return id, nil
	case "volume":
		opts := fmt.Sprintf("o=size=%dm,uid=%d,gid=%d,mode=0700", n.Disk, n.UID, n.UID)
		receipt := uuid.NewString()
		name, e := d.run(ctx, "docker", "volume", "create", "--driver", "local", "--label", label, "--label", "pipewright.receipt="+receipt, "--opt", "type=tmpfs", "--opt", "device=tmpfs", "--opt", opts, r.Name)
		if e != nil || name != r.Name {
			return "", errUnknown
		}
		return d.volume(ctx, r, owner, receipt)
	case "container":
		network, e := received(ctx, "network", owner)
		if e != nil {
			return "", e
		}
		storage, e := received(ctx, "volume", r.Name)
		if e != nil {
			return "", e
		}
		proof, e := d.volume(ctx, storage, owner, "")
		if e != nil || proof != storage.ID {
			return "", errIdentity
		}
		users, e := d.run(ctx, "docker", "ps", "-aq", "--filter", "volume="+r.Name)
		if e != nil || users != "" {
			return "", errShared
		}
		uid := strconv.Itoa(n.UID)
		id, e := d.run(ctx, "docker", "create", "--pull=never", "--name", r.Name, "--label", label, "--network", network.ID, "--network-alias", n.Name,
			"--user", uid+":"+uid, "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=256", "--read-only", "--log-driver=none",
			"--memory", strconv.Itoa(n.Memory)+"m", "--memory-swap", strconv.Itoa(n.Memory)+"m", "--cpus", fmt.Sprintf("%.3f", float64(n.CPU)/1000),
			"--mount", "type=volume,source="+r.Name+",target="+n.Data+",volume-nocopy", n.Image)
		if e != nil || !dockerID.MatchString(id) {
			return "", errUnknown
		}
		if e = guard(ctx); e != nil {
			return id, e
		}
		if _, e = d.run(ctx, "docker", "start", id); e != nil {
			return id, errUnavailable
		}
		return id, nil
	}
	return "", errInvalid
}

func poll(ctx context.Context, probe func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		if ok, e := probe(); ok || e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return errHealth
		case <-time.After(time.Second):
		}
	}
}
func (d *docker) ready(ctx context.Context, owner string, r Resource, n Node) (string, error) {
	endpoint := ""
	err := poll(ctx, func() (bool, error) {
		text, e := d.run(ctx, "docker", "container", "inspect", "--format", `{{.Id}} {{index .Config.Labels "pipewright.sandbox"}} {{.State.Running}} {{range $net,$v := .NetworkSettings.Networks}}{{$net}} {{$v.IPAddress}} {{end}}`, r.ID)
		fields := strings.Fields(text)
		if e != nil || len(fields) != 5 || fields[0] != r.ID || fields[1] != owner || fields[3] != owner {
			return false, errIdentity
		}
		if fields[2] != "true" {
			return false, errHealth
		}
		ip := net.ParseIP(fields[4])
		if !ip.IsPrivate() {
			return false, errIdentity
		}
		port := strconv.Itoa(n.Port)
		if n.Health == "tcp" {
			_, e = d.run(ctx, "nc", "-z", "-w", "2", ip.String(), port)
			return e == nil, nil
		}
		endpoint = "http://" + net.JoinHostPort(ip.String(), port)
		code, e := d.run(ctx, "curl", "-q", "--noproxy", "*", "--silent", "--max-time", "3", "--output", "/dev/null", "--write-out", "%{http_code}", endpoint+n.Health)
		return e == nil && len(code) == 3 && code[0] == '2', nil
	})
	return endpoint, err
}

func (d *docker) remove(ctx context.Context, owner string, r Resource) error {
	if !dockerID.MatchString(r.ID) {
		return errIdentity
	}
	var args []string
	switch r.Kind {
	case "container", "network":
		format := `{{.Id}} {{index .Config.Labels "pipewright.sandbox"}}`
		if r.Kind == "network" {
			format = `{{.ID}} {{index .Labels "pipewright.sandbox"}}`
		}
		identity, e := d.run(ctx, "docker", r.Kind, "inspect", "--format", format, r.ID)
		if e != nil || identity != r.ID+" "+owner {
			return errIdentity
		}
		if r.Kind == "network" {
			count, e := d.run(ctx, "docker", "network", "inspect", "--format", "{{len .Containers}}", r.ID)
			if e != nil || count != "0" {
				return errShared
			}
			args = []string{"docker", "network", "rm", r.ID}
		} else {
			args = []string{"docker", "container", "rm", "--force", r.ID}
		}
	case "volume":
		users, e := d.run(ctx, "docker", "ps", "-aq", "--filter", "volume="+r.Name)
		if e != nil || users != "" {
			return errShared
		}
		id, e := d.volume(ctx, r, owner, "")
		if e != nil || id != r.ID {
			return errIdentity
		}
		args = []string{"docker", "volume", "rm", r.Name}
	default:
		return errIdentity
	}
	if e := guard(ctx); e != nil {
		return e
	}
	if _, e := d.run(ctx, args...); e != nil {
		return errUnknown
	}
	return nil
}

// Detect foreign network clients and shared volumes before stopping any app.
func (d *docker) verify(ctx context.Context, owner string, receipts []Resource) error {
	ours := map[string]string{}
	for _, r := range receipts {
		if r.Status == "removed" {
			continue
		}
		if !dockerID.MatchString(r.ID) {
			return errUnknown
		}
		if r.Kind == "container" {
			ours[r.ID] = r.Service
		}
	}
	for _, r := range receipts {
		if r.Status == "removed" || r.Kind == "container" {
			continue
		}
		var out string
		var e error
		if r.Kind == "network" {
			out, e = d.run(ctx, "docker", "network", "inspect", "--format", `{{range $id,$v := .Containers}}{{$id}} {{end}}`, r.ID)
		} else if r.Kind == "volume" {
			observed, err := d.volume(ctx, r, owner, "")
			if err != nil || observed != r.ID {
				return errIdentity
			}
			out, e = d.run(ctx, "docker", "ps", "--no-trunc", "-aq", "--filter", "volume="+r.Name)
		} else {
			return errIdentity
		}
		if e != nil {
			return errUnknown
		}
		for _, id := range strings.Fields(out) {
			if service, ok := ours[id]; !ok || r.Kind == "volume" && service != r.Service {
				return errShared
			}
		}
	}
	return nil
}
