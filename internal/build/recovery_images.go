package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/runretry"
)

type recoveryImageInspector interface {
	ImageIdentity(context.Context, string) (runretry.ImageRef, error)
}

func (d *shellDriver) ImageIdentity(ctx context.Context, ref string) (runretry.ImageRef, error) {
	out := runretry.ImageRef{Ref: ref}
	if !validLocalImageReference(ref) {
		return out, runretry.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	runtime, _, code, err := d.cmdr.Run(ctx, d.bin, []string{"info", "--format", "{{.ID}}"}, "")
	if err != nil || code != 0 || len(runtime) > 4096 || strings.TrimSpace(runtime) == "" || strings.Contains(runtime, "<no value>") {
		return out, runretry.ErrUnavailable
	}
	data, _, code, err := d.cmdr.Run(ctx, d.bin, []string{"image", "inspect", ref, "--format", "{{json .}}"}, "")
	if err != nil || code != 0 || len(data) > 1<<20 {
		return out, runretry.ErrUnavailable
	}
	var image struct {
		ID          string          `json:"Id"`
		Config      json.RawMessage `json:"Config"`
		RepoDigests []string        `json:"RepoDigests"`
	}
	if json.Unmarshal([]byte(data), &image) != nil || len(image.ID) != 71 || !strings.HasPrefix(image.ID, "sha256:") {
		return out, runretry.ErrUnavailable
	}
	runtimeHash := sha256.Sum256([]byte(d.bin + "\x00" + strings.TrimSpace(runtime)))
	configHash := sha256.Sum256(image.Config)
	out.RuntimeID = hex.EncodeToString(runtimeHash[:])
	out.ImageID = image.ID
	out.ConfigSHA = hex.EncodeToString(configHash[:])
	for _, digest := range image.RepoDigests {
		if i := strings.LastIndex(digest, "@sha256:"); i >= 0 {
			out.Digest = digest[i+1:]
			break
		}
	}
	return out, nil
}
func (b *Builder) checkpointImage(ctx context.Context, ref string) (runretry.ImageRef, error) {
	inspector, ok := b.driver.(recoveryImageInspector)
	if !ok {
		return runretry.ImageRef{}, runretry.ErrUnavailable
	}
	return inspector.ImageIdentity(ctx, ref)
}

// ValidateCheckpointImage is a read-only preflight and is repeated at the last
// boundary before a consumer can cause an external effect. A moved tag never
// substitutes another image even when its human-readable reference is equal.
func (b *Builder) ValidateCheckpointImage(ctx context.Context, want runretry.ImageRef) error {
	got, err := b.checkpointImage(ctx, want.Ref)
	if err != nil {
		return err
	}
	if want.RuntimeID == "" || want.ImageID == "" || want.ConfigSHA == "" || got.RuntimeID != want.RuntimeID || got.ImageID != want.ImageID || got.ConfigSHA != want.ConfigSHA {
		return runretry.ErrUnavailable
	}
	if want.Digest != "" && got.Digest != want.Digest {
		return runretry.ErrUnavailable
	}
	return nil
}
func (b *Builder) validateRecoveryImages(ctx context.Context, images map[string]runretry.ImageRef) error {
	for _, key := range runretry.SortedKeys(images) {
		if err := b.ValidateCheckpointImage(ctx, images[key]); err != nil {
			return err
		}
	}
	return nil
}

func (d *shellDriver) ReadyService(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		out, _, code, err := d.cmdr.Run(ctx, d.bin, []string{"inspect", "--format", "{{json .State}}", name}, "")
		if err != nil || code != 0 || len(out) > 64<<10 {
			return runretry.ErrUnavailable
		}
		var state struct {
			Running bool
			Health  *struct{ Status string }
		}
		if json.Unmarshal([]byte(out), &state) != nil || !state.Running {
			return runretry.ErrUnavailable
		}
		if state.Health == nil || state.Health.Status == "healthy" {
			return nil
		}
		if state.Health.Status == "unhealthy" {
			return runretry.ErrUnavailable
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// ReleaseCheckpointImage is only called after retention has released all pins.
// It never force-removes an image or broadens cleanup to a repository/runtime.
func (b *Builder) ReleaseCheckpointImage(ctx context.Context, image runretry.ImageRef) error {
	if !ownedImageJobTag.MatchString(image.Ref) || image.Metadata["pushed"] == true {
		return runretry.ErrInvalid
	}
	if local, _ := image.Metadata["localReference"].(string); local != "" && local != image.Ref {
		return runretry.ErrInvalid
	}
	if err := b.ValidateCheckpointImage(ctx, image); err != nil {
		return err
	}
	cleaner, ok := b.driver.(imageTagReleaser)
	if !ok {
		return runretry.ErrUnavailable
	}
	return cleaner.releaseImageTag(ctx, image.Ref)
}

// RemoveUnsharedCheckpointImage uses the immutable ID for the final deletion.
// Docker rejects deletion without --force if another tag or container uses it.
func (b *Builder) RemoveUnsharedCheckpointImage(ctx context.Context, image runretry.ImageRef) (bool, error) {
	d, ok := b.driver.(*shellDriver)
	if !ok || !ownedImageJobTag.MatchString(image.Ref) || image.Metadata["pushed"] == true ||
		len(image.ImageID) != 71 || !strings.HasPrefix(image.ImageID, "sha256:") || image.RuntimeID == "" || image.ConfigSHA == "" {
		return false, runretry.ErrInvalid
	}
	if _, err := hex.DecodeString(image.ImageID[7:]); err != nil {
		return false, runretry.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	runtime, _, code, err := d.cmdr.Run(ctx, d.bin, []string{"info", "--format", "{{.ID}}"}, "")
	runtimeHash := sha256.Sum256([]byte(d.bin + "\x00" + strings.TrimSpace(runtime)))
	if err != nil || code != 0 || hex.EncodeToString(runtimeHash[:]) != image.RuntimeID {
		return false, runretry.ErrUnavailable
	}
	info, _, code, err := d.cmdr.Run(ctx, d.bin, []string{"image", "inspect", image.ImageID, "--format", "{{json .}}"}, "")
	if err != nil || code != 0 {
		list, _, listCode, listErr := d.cmdr.Run(ctx, d.bin, []string{"image", "ls", "--all", "--quiet", "--no-trunc"}, "")
		if listErr != nil || listCode != 0 || len(list) > 1<<20 {
			return false, runretry.ErrUnavailable
		}
		for _, id := range strings.Fields(list) {
			if id == image.ImageID {
				return false, runretry.ErrUnavailable
			}
		}
		return true, nil
	}
	var current struct {
		ID          string `json:"Id"`
		Config      json.RawMessage
		RepoTags    []string
		RepoDigests []string
	}
	if len(info) > 1<<20 || json.Unmarshal([]byte(info), &current) != nil {
		return false, runretry.ErrUnavailable
	}
	configHash := sha256.Sum256(current.Config)
	if current.ID != image.ImageID || hex.EncodeToString(configHash[:]) != image.ConfigSHA ||
		len(current.RepoTags) != 1 || current.RepoTags[0] != image.Ref {
		return false, nil
	}
	// The containerd image store also gives a locally imported image a
	// repository digest. Only additional repository identities are shared.
	localRepo := imageReferenceRepository(image.Ref)
	for _, reference := range current.RepoDigests {
		repo, digest, ok := strings.Cut(reference, "@sha256:")
		if !ok || len(digest) != 64 || (repo != localRepo && repo != "docker.io/"+localRepo) {
			return false, nil
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return false, nil
		}
	}
	containers, _, code, err := d.cmdr.Run(ctx, d.bin,
		[]string{"container", "ls", "--all", "--quiet", "--filter", "ancestor=" + image.ImageID}, "")
	if err != nil || code != 0 {
		return false, runretry.ErrUnavailable
	}
	if strings.TrimSpace(containers) != "" {
		return false, nil
	}
	_, _, code, err = d.cmdr.Run(ctx, d.bin, []string{"image", "rm", "--no-prune", image.ImageID}, "")
	if err != nil || code != 0 {
		return false, runretry.ErrUnavailable
	}
	return true, nil
}
