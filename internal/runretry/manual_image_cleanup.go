package runretry

import (
	"context"
	"strings"

	"github.com/huangchengsir/pipewright/internal/configstate"
)

// RetainedImage records are controller-owned encrypted evidence. A browser
// supplies neither the image target nor the expected runtime identity.
type RetainedImage struct {
	ImageRef
	Done bool
	root string
	key  string
}

func (s *Service) ReadRetainedImages(ctx context.Context, q configstate.DBTX, id string) ([]RetainedImage, error) {
	rows, err := q.QueryContext(ctx, `SELECT root_id,effect_key,state,ciphertext
		FROM run_retry_effects WHERE attempt_id=? AND effect_key LIKE 'image_gc:%'
		AND state IN ('retained_image','gc_done','gc_preserved') ORDER BY effect_key`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RetainedImage
	for rows.Next() {
		var item RetainedImage
		var state string
		var cipher []byte
		if err := rows.Scan(&item.root, &item.key, &state, &cipher); err != nil {
			return nil, err
		}
		if s.open(cipher, "retained-image", item.root, item.key, &item.ImageRef) != nil ||
			item.ProducerAttemptID != id || !strings.HasPrefix(item.Ref, "pipewright/") {
			continue
		}
		item.Done = state == "gc_done"
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Service) RecordManualImageCleanup(ctx context.Context, q configstate.DBTX, item RetainedImage, removed bool) error {
	state := "gc_preserved"
	if removed {
		state = "gc_done"
	}
	_, err := q.ExecContext(ctx, `UPDATE run_retry_effects SET state=?
		WHERE root_id=? AND effect_key=? AND attempt_id=? AND state IN ('retained_image','gc_preserved')`,
		state, item.root, item.key, item.ProducerAttemptID)
	return err
}
