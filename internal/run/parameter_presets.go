package run

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

const maxParameterPresets = 24

var (
	ErrInvalidParameterPreset   = errors.New("run: invalid parameter preset")
	ErrParameterPresetNotFound  = errors.New("run: parameter preset not found")
	ErrParameterPresetNameTaken = errors.New("run: parameter preset name is already in use")
)

type ParameterPreset struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Values map[string]string `json:"values"`
}

type ParameterPresetItem struct {
	ParameterPreset
	NeedsReview bool `json:"needsReview"`
}

type ParameterPresetList struct {
	Items       []ParameterPresetItem `json:"items"`
	AllowedKeys []string              `json:"allowedKeys"`
}

type ParameterPresetService interface {
	ListPresets(context.Context, string) (ParameterPresetList, error)
	SavePreset(context.Context, string, ParameterPreset) (string, error)
	DeletePreset(context.Context, string, string) error
}

type storedParameterPreset struct {
	ParameterPreset
	Definitions string `json:"definitions"`
}

// AuthorizeParameterPresetRead also allows operators who may start a run but
// cannot read the project's pipeline configuration.
func AuthorizeParameterPresetRead(ctx context.Context, db *sql.DB, projectID string) error {
	err := tenancy.CheckRunAdmission(ctx, db, projectID, "new-resource")
	if errors.Is(err, tenancy.ErrForbidden) {
		return tenancy.Check(ctx, db, "pipeline.edit", "project", projectID)
	}
	return err
}

func (s *parameterService) parameterPresets(ctx context.Context, projectID string) ([]storedParameterPreset, error) {
	var raw string
	err := configstate.Queryer(ctx, s.db).QueryRowContext(ctx,
		"SELECT presets_json FROM project_parameters WHERE project_id=?", projectID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []storedParameterPreset{}, nil
	}
	if err != nil {
		return nil, err
	}
	var values []storedParameterPreset
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, err
	}
	return values, nil
}

func presetDefinitions(defs []ParamDef) (map[string]ParamDef, []string) {
	allowed := make(map[string]ParamDef)
	keys := make([]string, 0)
	for _, d := range defs {
		// A preset persists values as shared configuration. Permit explicitly
		// opted-in structured inputs only, keeping arbitrary text out of storage.
		if !d.AllowPreset || (d.Type != ParamTypeBoolean && d.Type != ParamTypeNumber && d.Type != ParamTypeChoice) {
			continue
		}
		allowed[d.Key] = d
		keys = append(keys, d.Key)
	}
	return allowed, keys
}

func presetDefinitionFingerprint(defs []ParamDef) string {
	raw, _ := json.Marshal(defs) // ParamDef contains only JSON-native values.
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func validPresetValues(allowed map[string]ParamDef, values map[string]string) bool {
	if len(values) == 0 || len(values) > len(allowed) {
		return false
	}
	size := 0
	for key, value := range values {
		size += len(key) + len(value)
		d, ok := allowed[key]
		if size > 8<<10 || !ok || value == "" || len(value) > 256 || strings.TrimSpace(value) != value ||
			validateParamValue(key, d.Type, d.Options, value) != nil {
			return false
		}
		if d.Type == ParamTypeNumber {
			number, err := strconv.ParseFloat(value, 64)
			if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
				return false
			}
		}
	}
	return true
}

func (s *parameterService) ListPresets(ctx context.Context, projectID string) (ParameterPresetList, error) {
	var list ParameterPresetList
	if err := AuthorizeParameterPresetRead(ctx, s.db, projectID); err != nil {
		return list, err
	}
	err := configstate.WithReadTxContext(ctx, s.db, func(ctx context.Context, _ configstate.DBTX) error {
		cfg, err := s.get(ctx, projectID)
		if err != nil {
			return err
		}
		saved, err := s.parameterPresets(ctx, projectID)
		if err != nil {
			return err
		}
		allowed, keys := presetDefinitions(cfg.Defs)
		list = ParameterPresetList{Items: make([]ParameterPresetItem, 0, len(saved)), AllowedKeys: keys}
		fingerprint := presetDefinitionFingerprint(cfg.Defs)
		for _, preset := range saved {
			item := ParameterPresetItem{ParameterPreset: preset.ParameterPreset}
			item.NeedsReview = preset.Definitions != fingerprint || !validPresetValues(allowed, preset.Values)
			if item.NeedsReview {
				item.Values = nil
			}
			list.Items = append(list.Items, item)
		}
		return nil
	})
	if err != nil {
		return list, err
	}
	return list, AuthorizeParameterPresetRead(ctx, s.db, projectID)
}

func (s *parameterService) SavePreset(ctx context.Context, projectID string, in ParameterPreset) (string, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len([]rune(in.Name)) > 64 || strings.ContainsFunc(in.Name, unicode.IsControl) {
		return "", ErrInvalidParameterPreset
	}
	id := in.ID
	err := s.changePresets(ctx, projectID, func(ctx context.Context, saved []storedParameterPreset) ([]storedParameterPreset, error) {
		cfg, err := s.get(ctx, projectID)
		if err != nil {
			return nil, err
		}
		allowed, _ := presetDefinitions(cfg.Defs)
		if !validPresetValues(allowed, in.Values) {
			return nil, ErrInvalidParameterPreset
		}
		position := -1
		for i, preset := range saved {
			if preset.ID == id {
				position = i
			} else if strings.EqualFold(preset.Name, in.Name) {
				return nil, ErrParameterPresetNameTaken
			}
		}
		if id == "" {
			if len(saved) >= maxParameterPresets {
				return nil, ErrInvalidParameterPreset
			}
			id = uuid.NewString()
			position = len(saved)
			saved = append(saved, storedParameterPreset{})
		} else if position == -1 {
			return nil, ErrParameterPresetNotFound
		}
		in.ID = id
		saved[position] = storedParameterPreset{ParameterPreset: in, Definitions: presetDefinitionFingerprint(cfg.Defs)}
		return saved, nil
	})
	return id, err
}

func (s *parameterService) DeletePreset(ctx context.Context, projectID, id string) error {
	return s.changePresets(ctx, projectID, func(_ context.Context, saved []storedParameterPreset) ([]storedParameterPreset, error) {
		for i, preset := range saved {
			if preset.ID == id {
				return append(saved[:i], saved[i+1:]...), nil
			}
		}
		return nil, ErrParameterPresetNotFound
	})
}

func (s *parameterService) changePresets(ctx context.Context, projectID string, change func(context.Context, []storedParameterPreset) ([]storedParameterPreset, error)) error {
	return editProjectConfiguration(ctx, s.db, projectID, func(ctx context.Context) error {
		return configstate.MutateProject(ctx, s.db, projectID, func(ctx context.Context, q configstate.DBTX) error {
			saved, err := s.parameterPresets(ctx, projectID)
			if err != nil {
				return err
			}
			next, err := change(ctx, saved)
			if err != nil {
				return err
			}
			raw, err := json.Marshal(next)
			if err != nil {
				return err
			}
			_, err = q.ExecContext(ctx, "UPDATE project_parameters SET presets_json=? WHERE project_id=?", string(raw), projectID)
			return err
		})
	})
}
