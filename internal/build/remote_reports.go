package build

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/tenancy"
)

type reportStream interface {
	ExecStream(context.Context, string, []string) (io.ReadCloser, error)
}

const maxReportBytes = 8 << 20

// find walks physical directories, never descends into symlinks, and invokes
// tar in the containing directory. Only a single regular file is accepted.
// No remote file is extracted onto the controller.
const readReportScript = `set -eu
export PATH=/usr/bin:/bin
cd -P -- "$1"
[ "$(pwd -P)" = "$1" ] || exit 1
find -P . -path "./$2" -type f -links 1 -size -8388609c -execdir tar -cf - -- {} \;`

func readRemoteReport(ctx context.Context, t RemoteExecer, id, ws, rel string) ([]byte, error) {
	stream, ok := t.(reportStream)
	rel = strings.TrimPrefix(rel, "./")
	if !ok || len(rel) > 1024 || !fs.ValidPath(rel) || rel == "." || strings.ContainsAny(rel, "\\:*?[]\x00\r\n") || !path.IsAbs(ws) || path.Clean(ws) != ws || ws == "/" {
		return nil, fs.ErrInvalid
	}
	if err := tenancy.VerifyExecution(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rc, err := stream.ExecStream(ctx, id, []string{"sh", "-c", readReportScript, "pw-report", ws, rel})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	tr := tar.NewReader(io.LimitReader(rc, maxReportBytes+(64<<10)))
	h, err := tr.Next()
	if err != nil || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > maxReportBytes || strings.TrimPrefix(h.Name, "./") != path.Base(rel) {
		return nil, fs.ErrInvalid
	}
	body, err := io.ReadAll(tr)
	if err != nil || int64(len(body)) != h.Size {
		return nil, fs.ErrInvalid
	}
	if _, err = tr.Next(); !errors.Is(err, io.EOF) || ctx.Err() != nil {
		return nil, fs.ErrInvalid
	}
	if err = tenancy.VerifyExecution(ctx); err != nil {
		return nil, err
	}
	return body, nil
}

// A captured job has its own result, even for parallel jobs sharing a stage.
// Never fall back to an XML file from the local clone after a remote attempt.
type reportCaptureKey struct{}
type reportCapture struct {
	spec  *reportSpec
	files map[string][]byte
}

func (c *reportCapture) read(rel string) ([]byte, error) {
	data, ok := c.files[rel]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return data, nil
}
func (c *reportCapture) fetch(ctx context.Context, t RemoteExecer, id, ws string) {
	c.files = make(map[string][]byte)
	for _, rel := range []string{c.spec.reportPath, c.spec.coveragePath} {
		if rel == "" {
			continue
		}
		if data, err := readRemoteReport(ctx, t, id, ws, rel); err == nil {
			c.files[rel] = data
		}
	}
}
