package domain

import (
	"encoding/json"
	"fmt"
	"strings"
)

// PluginKind identifies whether a plugin instance ingests messages ("source") or delivers them ("target").
type PluginKind string

const (
	PluginKindSource PluginKind = "source"
	PluginKindTarget PluginKind = "target"
)

func (k PluginKind) IsValid() bool {
	return k == PluginKindSource || k == PluginKindTarget
}

// PluginInstanceStatus captures the persisted operational state of an installed plugin instance.
type PluginInstanceStatus string

const (
	PluginStatusIdle               PluginInstanceStatus = "idle"
	PluginStatusRunning            PluginInstanceStatus = "running"
	PluginStatusError              PluginInstanceStatus = "error"
	PluginStatusReapprovalRequired PluginInstanceStatus = "reapproval_required"
	PluginStatusPaused             PluginInstanceStatus = "paused"
	PluginStatusDisabled           PluginInstanceStatus = "disabled"
)

func (s PluginInstanceStatus) IsValid() bool {
	switch s {
	case PluginStatusIdle,
		PluginStatusRunning,
		PluginStatusError,
		PluginStatusReapprovalRequired,
		PluginStatusPaused,
		PluginStatusDisabled:
		return true
	default:
		return false
	}
}

// PluginInstance is the persisted governance record for an authorized local plugin instance.
// Secrets are NEVER stored in ConfigJSON; they live exclusively in SecretsStore.
type PluginInstance struct {
	InstanceID           string               `json:"instance_id"`
	PluginID             string               `json:"plugin_id"`
	Kind                 PluginKind           `json:"kind"`
	DisplayName          string               `json:"display_name"`
	ArtifactPath         string               `json:"artifact_path"`
	ApprovedSHA256       string               `json:"approved_sha256"`
	ApprovedManifestJSON json.RawMessage      `json:"approved_manifest_json"`
	ApprovalRecordJSON   json.RawMessage      `json:"approval_record_json"`
	ConfigJSON           json.RawMessage      `json:"config_json"`
	Enabled              bool                 `json:"enabled"`
	Paused               bool                 `json:"paused"`
	Status               PluginInstanceStatus `json:"status"`
	LastRunAt            *string              `json:"last_run_at,omitempty"`
	LastErrorSummary     *string              `json:"last_error_summary,omitempty"`
	NextRunAt            *string              `json:"next_run_at,omitempty"`
	CreatedAt            string               `json:"created_at"`
	UpdatedAt            string               `json:"updated_at"`
}

// Clone returns a deep copy of PluginInstance.
func (p PluginInstance) Clone() PluginInstance {
	out := p
	out.LastRunAt = clonePtr(p.LastRunAt)
	out.LastErrorSummary = clonePtr(p.LastErrorSummary)
	out.NextRunAt = clonePtr(p.NextRunAt)
	if p.ApprovedManifestJSON != nil {
		out.ApprovedManifestJSON = append(json.RawMessage(nil), p.ApprovedManifestJSON...)
	}
	if p.ApprovalRecordJSON != nil {
		out.ApprovalRecordJSON = append(json.RawMessage(nil), p.ApprovalRecordJSON...)
	}
	if p.ConfigJSON != nil {
		out.ConfigJSON = append(json.RawMessage(nil), p.ConfigJSON...)
	}
	return out
}

// SourceCheckpoint stores the versioned atomic checkpoint for a Source plugin instance.
type SourceCheckpoint struct {
	InstanceID     string          `json:"instance_id"`
	Revision       int64           `json:"revision"`
	CheckpointJSON json.RawMessage `json:"checkpoint,omitempty"`
	UpdatedAt      string          `json:"updated_at"`
}

func (c SourceCheckpoint) Clone() SourceCheckpoint {
	out := c
	if c.CheckpointJSON != nil {
		out.CheckpointJSON = append(json.RawMessage(nil), c.CheckpointJSON...)
	}
	return out
}

// ValidatePluginInstance validates required fields and JSON payloads of a PluginInstance.
func ValidatePluginInstance(p PluginInstance) error {
	if err := requireNonEmptyString("instance_id", p.InstanceID); err != nil {
		return err
	}
	if err := requireNonEmptyString("plugin_id", p.PluginID); err != nil {
		return err
	}
	if !p.Kind.IsValid() {
		return InvalidArgument(`kind must be "source" or "target"`)
	}
	if err := requireNonEmptyString("display_name", p.DisplayName); err != nil {
		return err
	}
	if err := requireNonEmptyString("artifact_path", p.ArtifactPath); err != nil {
		return err
	}
	if err := requireNonEmptyString("approved_sha256", p.ApprovedSHA256); err != nil {
		return err
	}
	if len(p.ApprovedManifestJSON) == 0 || !json.Valid(p.ApprovedManifestJSON) {
		return InvalidArgument("approved_manifest_json must be valid JSON")
	}
	if len(p.ApprovalRecordJSON) == 0 || !json.Valid(p.ApprovalRecordJSON) {
		return InvalidArgument("approval_record_json must be valid JSON")
	}
	if len(p.ConfigJSON) > 0 {
		if err := ValidateJSONObject(p.ConfigJSON); err != nil {
			return InvalidArgument("config_json must be a JSON object")
		}
	}
	if p.Status != "" && !p.Status.IsValid() {
		return InvalidArgument(fmt.Sprintf("invalid plugin status %q", p.Status))
	}
	if strings.ContainsRune(p.InstanceID, 0) {
		return InvalidArgument("instance_id must not contain NUL")
	}
	return nil
}
