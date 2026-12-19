package domain

import (
	"encoding/json"
	"time"
)

type ContentType string

const (
	ContentTypePlain    ContentType = "text/plain"
	ContentTypeMarkdown ContentType = "text/markdown"
	ContentTypeHTML     ContentType = "text/html"
)

func (c ContentType) IsValid() bool {
	switch c {
	case ContentTypePlain, ContentTypeMarkdown, ContentTypeHTML:
		return true
	default:
		return false
	}
}

type ReadStatus string

const (
	ReadStatusUnread ReadStatus = "unread"
	ReadStatusRead   ReadStatus = "read"
)

func (r ReadStatus) IsValid() bool {
	return r == ReadStatusUnread || r == ReadStatusRead
}

type TriageStatus string

const (
	TriageStatusUntriaged TriageStatus = "untriaged"
	TriageStatusTriaged   TriageStatus = "triaged"
	TriageStatusArchived  TriageStatus = "archived"
	TriageStatusDismissed TriageStatus = "dismissed"
)

func (s TriageStatus) IsValid() bool {
	switch s {
	case TriageStatusUntriaged, TriageStatusTriaged, TriageStatusArchived, TriageStatusDismissed:
		return true
	default:
		return false
	}
}

type TriageActor string

const (
	TriageActorHuman  TriageActor = "human"
	TriageActorAgent  TriageActor = "agent"
	TriageActorSystem TriageActor = "system"
)

func (a TriageActor) IsValid() bool {
	return a == TriageActorHuman || a == TriageActorAgent || a == TriageActorSystem
}

// IsExternalActor reports whether the actor is permitted on external write APIs (UI/MCP).
// TriageActorSystem is reserved exclusively for internal host state-machine transitions.
func (a TriageActor) IsExternalActor() bool {
	return a == TriageActorHuman || a == TriageActorAgent
}

type SourceStatus string

const (
	SourceStatusActive     SourceStatus = "active"
	SourceStatusTombstoned SourceStatus = "tombstoned"
)

func (s SourceStatus) IsValid() bool {
	return s == SourceStatusActive || s == SourceStatusTombstoned
}

type ObservationChange string

const (
	ObservationChangeCreated        ObservationChange = "created"
	ObservationChangeTerminal       ObservationChange = "terminal"
	ObservationChangeRevive         ObservationChange = "revive"
	ObservationChangeLifecycleOther ObservationChange = "lifecycle_other"
	ObservationChangeUpdate         ObservationChange = "update"
)

func (c ObservationChange) IsValid() bool {
	switch c {
	case ObservationChangeCreated,
		ObservationChangeTerminal,
		ObservationChangeRevive,
		ObservationChangeLifecycleOther,
		ObservationChangeUpdate:
		return true
	default:
		return false
	}
}

type TargetIdempotency string

const (
	TargetIdempotencyDeliveryID TargetIdempotency = "delivery_id"
	TargetIdempotencyUnknown    TargetIdempotency = "unknown"
)

func (i TargetIdempotency) IsValid() bool {
	return i == TargetIdempotencyDeliveryID || i == TargetIdempotencyUnknown
}

type DeliveryStatus string

const (
	DeliveryStatusPending   DeliveryStatus = "pending"
	DeliveryStatusClaimed   DeliveryStatus = "claimed"
	DeliveryStatusDelivered DeliveryStatus = "delivered"
	DeliveryStatusFailed    DeliveryStatus = "failed"
	DeliveryStatusUnknown   DeliveryStatus = "unknown"
)

func (s DeliveryStatus) IsValid() bool {
	switch s {
	case DeliveryStatusPending,
		DeliveryStatusClaimed,
		DeliveryStatusDelivered,
		DeliveryStatusFailed,
		DeliveryStatusUnknown:
		return true
	default:
		return false
	}
}

type FinalizedBy string

const (
	FinalizedBySender       FinalizedBy = "sender"
	FinalizedByLeaseExpired FinalizedBy = "lease_expired"
	FinalizedBySystem       FinalizedBy = "system"
)

func (f FinalizedBy) IsValid() bool {
	return f == FinalizedBySender || f == FinalizedByLeaseExpired || f == FinalizedBySystem
}

type PendingDispatchStatus string

const (
	PendingDispatchStatusPending PendingDispatchStatus = "pending"
)

func (s PendingDispatchStatus) IsValid() bool {
	return s == PendingDispatchStatusPending
}

const (
	DefaultMessageListLimit             = 20
	DefaultEntityListLimit              = 20
	DefaultEntityObservationLimit       = 10
	MaxEntityObservationLimit           = 50
	DefaultMessageGetDeliveriesLimit    = 50
	DefaultDeliveryListLimit            = 20
	DefaultEventListLimit               = 50
	DefaultMaxAttempts                  = 3
	MinListLimit                        = 1
	MaxListLimit                        = 100
	ReservedObservationExternalIDPrefix = "__obs__:"
	MaxBatchSerializedBytes             = 1572864 // 1.5 MiB
	MaxBatchEmitCount                   = 50
	MaxBatchEntryCount                  = 100
	MaxEntityKeyBytes                   = 512
	MaxEntityLookupKeys                 = 100
	MaxEntityLookupInputBytes           = 64 << 10 // 64 KiB
	MaxEntitySearchQueryRunes           = 200
	MaxEntitySearchQueryTerms           = 10
	MaxEntityBatchSize                  = 100
	MaxEntityKindRunes                  = 128
)

// Source represents a durable logical source identity that outlives plugin uninstall/reinstall.
type Source struct {
	SourceKey             string       `json:"source_key"`
	PluginID              string       `json:"plugin_id"`
	DisplayName           string       `json:"display_name"`
	Status                SourceStatus `json:"status"`
	BoundInstanceID       *string      `json:"bound_instance_id,omitempty"`
	AutoArchiveOnTerminal bool         `json:"auto_archive_on_terminal"`
	CreatedAt             string       `json:"created_at"`
	UpdatedAt             string       `json:"updated_at"`
}

func (s Source) Clone() Source {
	out := s
	out.BoundInstanceID = clonePtr(s.BoundInstanceID)
	return out
}

type SourceListInput struct {
	Status   *SourceStatus `json:"status,omitempty"`
	PluginID *string       `json:"plugin_id,omitempty"`
}

// Entity is the single source of truth for inbox triage, read status, labels, summary,
// and latest observed upstream state across one or more immutable observation messages.
type Entity struct {
	ID                    string        `json:"id"`
	SourceKey             string        `json:"source_key"`
	EntityKey             string        `json:"entity_key"`
	ObservedState         string        `json:"observed_state"`
	ObservedHash          string        `json:"observed_hash"`
	ObservationSeq        int64         `json:"observation_seq"`
	HeadMessageID         string        `json:"head_message_id"`
	OriginalURL           *string       `json:"original_url,omitempty"`
	LastActivityAt        string        `json:"last_activity_at"`
	ReadStatus            ReadStatus    `json:"read_status"`
	ReadAt                *string       `json:"read_at,omitempty"`
	TriageStatus          TriageStatus  `json:"triage_status"`
	TriagedBy             *TriageActor  `json:"triaged_by,omitempty"`
	TriagedAt             *string       `json:"triaged_at,omitempty"`
	LastHumanStatus       *TriageStatus `json:"last_human_status,omitempty"`
	HumanDismissProtected bool          `json:"human_dismiss_protected"`
	TriageRevision        int64         `json:"triage_revision"`
	Labels                []string      `json:"labels"`
	Summary               *string       `json:"summary,omitempty"`
	CreatedAt             string        `json:"created_at"`
	UpdatedAt             string        `json:"updated_at"`
}

func (e Entity) Clone() Entity {
	out := e
	out.OriginalURL = clonePtr(e.OriginalURL)
	out.ReadAt = clonePtr(e.ReadAt)
	out.TriagedBy = clonePtr(e.TriagedBy)
	out.TriagedAt = clonePtr(e.TriagedAt)
	out.LastHumanStatus = clonePtr(e.LastHumanStatus)
	out.Summary = clonePtr(e.Summary)
	if len(e.Labels) == 0 {
		out.Labels = []string{}
	} else {
		out.Labels = make([]string, len(e.Labels))
		copy(out.Labels, e.Labels)
	}
	return out
}

// EntityListItem enriches an Entity with lightweight head snapshot summary fields for listing.
type EntityListItem struct {
	Entity
	HeadTitle         string            `json:"head_title"`
	HeadKind          string            `json:"head_kind"`
	HeadContentType   ContentType       `json:"head_content_type"`
	HeadReceivedAt    string            `json:"head_received_at"`
	HeadOccurredAt    *string           `json:"head_occurred_at,omitempty"`
	HeadChange        ObservationChange `json:"head_change"`
	SourceDisplayName string            `json:"source_display_name,omitempty"`
}

func (i EntityListItem) Clone() EntityListItem {
	out := i
	out.Entity = i.Entity.Clone()
	out.HeadOccurredAt = clonePtr(i.HeadOccurredAt)
	return out
}

type EntityListInput struct {
	SourceKey         *string       `json:"source_key,omitempty"`
	Kind              *string       `json:"kind,omitempty"`
	ReadStatus        *ReadStatus   `json:"read_status,omitempty"`
	TriageStatus      *TriageStatus `json:"triage_status,omitempty"`
	TriagedBy         *TriageActor  `json:"triaged_by,omitempty"`
	Label             *string       `json:"label,omitempty"`
	Query             string        `json:"query,omitempty"`
	Limit             *int          `json:"limit,omitempty"`
	Cursor            *string       `json:"cursor,omitempty"`
	ExcludeSourceKeys []string      `json:"-"`
}

type EntityListOutput struct {
	Entities   []EntityListItem `json:"entities"`
	NextCursor *string          `json:"next_cursor"`
}

// EntityObservationSummary is a bounded lightweight timeline entry returned by entity_get.
type EntityObservationSummary struct {
	MessageID      string            `json:"message_id"`
	ObservationSeq int64             `json:"observation_seq"`
	Change         ObservationChange `json:"change"`
	Kind           string            `json:"kind"`
	Title          string            `json:"title"`
	ReceivedAt     string            `json:"received_at"`
	OccurredAt     *string           `json:"occurred_at,omitempty"`
	OriginalURL    *string           `json:"original_url,omitempty"`
}

func (o EntityObservationSummary) Clone() EntityObservationSummary {
	out := o
	out.OccurredAt = clonePtr(o.OccurredAt)
	out.OriginalURL = clonePtr(o.OriginalURL)
	return out
}

type EntityGetInput struct {
	EntityID             string `json:"entity_id"`
	ObservationsLimit    *int   `json:"observations_limit,omitempty"`
	BeforeObservationSeq *int64 `json:"before_observation_seq,omitempty"`
}

type EntityGetOutput struct {
	Entity              Entity                     `json:"entity"`
	HeadMessage         Message                    `json:"head_message"`
	Observations        []EntityObservationSummary `json:"observations"`
	HasMoreObservations bool                       `json:"has_more_observations"`
	NextBeforeSeq       *int64                     `json:"next_before_seq,omitempty"`
}

type EntitySetReadInput struct {
	EntityID string `json:"entity_id"`
	Read     bool   `json:"read"`
}

// EntityTriageInput requests an atomic entity triage update with strict human protection,
// expected_revision CAS, and optional based_on_seq staleness detection.
type EntityTriageInput struct {
	EntityID         string               `json:"entity_id"`
	TriageStatus     TriageStatus         `json:"triage_status"`
	Actor            TriageActor          `json:"actor"`
	ExpectedRevision int64                `json:"expected_revision"`
	BasedOnSeq       *int64               `json:"based_on_seq,omitempty"`
	Summary          FieldPatch[string]   `json:"summary,omitzero"`
	Labels           FieldPatch[[]string] `json:"labels,omitzero"`
	// ExplicitStatus signals an explicit human status action (e.g. clicking "退回待分拣" or
	// selecting a status button) even when TriageStatus equals the current status.
	// When false and TriageStatus == current.TriageStatus, human saves never alter status
	// ownership or human_dismiss_protected.
	ExplicitStatus bool `json:"-"`
	// ExcludeSourceKeys and EnforceMCPExclusion are internal-only fields (never JSON-decoded
	// from external callers) used by the external MCP server to intercept hidden sources inside
	// the write transaction before human-protection or CAS checks.
	ExcludeSourceKeys   []string `json:"-"`
	EnforceMCPExclusion bool     `json:"-"`
}

// EntityBatchTriageItem binds a target entity_id to the triage_revision locked at selection time.
type EntityBatchTriageItem struct {
	EntityID         string `json:"entity_id"`
	ExpectedRevision int64  `json:"expected_revision"`
}

// EntityBatchTriageInput requests a human-only multi-select batch triage status update.
// Never exposed to external MCP agents.
type EntityBatchTriageInput struct {
	Items        []EntityBatchTriageItem `json:"items"`
	TriageStatus TriageStatus            `json:"triage_status"`
	Actor        TriageActor             `json:"actor"`
}

// EntityBatchSetReadInput requests a human-only multi-select batch read/unread update.
// Never exposed to external MCP agents.
type EntityBatchSetReadInput struct {
	EntityIDs []string    `json:"entity_ids"`
	Read      bool        `json:"read"`
	Actor     TriageActor `json:"actor"`
}

// EntityBatchFailure records a per-item recoverable failure (such as triage_conflict or not_found).
type EntityBatchFailure struct {
	EntityID string    `json:"entity_id"`
	Code     ErrorCode `json:"code"`
	Message  string    `json:"message"`
}

// EntityBatchResult reports succeeded, idempotent no-op, and per-item recoverable failures.
type EntityBatchResult struct {
	SucceededIDs   []string             `json:"succeeded_ids"`
	SkippedNoOpIDs []string             `json:"skipped_noop_ids"`
	Failed         []EntityBatchFailure `json:"failed"`
}

// EntityObserveEmit carries an immutable observation snapshot to append to an entity.
type EntityObserveEmit struct {
	ExternalID  string            `json:"external_id"`
	Change      ObservationChange `json:"change"`
	Kind        string            `json:"kind"`
	Title       string            `json:"title"`
	Content     string            `json:"content"`
	ContentType ContentType       `json:"content_type"`
	OccurredAt  *string           `json:"occurred_at,omitempty"`
	OriginalURL *string           `json:"original_url,omitempty"`
	Metadata    json.RawMessage   `json:"metadata,omitempty"`
}

// EntityObserveInput applies either a silent observed_state/observed_hash update (Emit == nil)
// or appends a new observation message with full 7x4 triage linkage rules (Emit != nil).
type EntityObserveInput struct {
	SourceKey     string             `json:"source_key"`
	EntityKey     string             `json:"entity_key"`
	ObservedState string             `json:"observed_state"`
	ObservedHash  string             `json:"observed_hash"`
	Emit          *EntityObserveEmit `json:"emit,omitempty"`
}

type EntityObserveOutput struct {
	Entity       Entity   `json:"entity"`
	Message      *Message `json:"message,omitempty"`
	Created      bool     `json:"created"`
	Deduplicated bool     `json:"deduplicated"`
	Resurfaced   bool     `json:"resurfaced"`
	AutoArchived bool     `json:"auto_archived"`
}

// EntityLookupSnapshot is the minimal read-only projection returned to source plugins
// by host.entities.lookup(keys). It intentionally excludes content, labels, summary, and triage state.
type EntityLookupSnapshot struct {
	State string `json:"state"`
	Hash  string `json:"hash"`
	Seq   int64  `json:"seq"`
}

// EntityBatchExpect specifies optional preconditions checked against the entity's in-transaction
// state (including effects of earlier entries in the same commitBatch call) before applying an Entry.
type EntityBatchExpect struct {
	Exists *bool   `json:"exists,omitempty"`
	State  *string `json:"state,omitempty"`
	Hash   *string `json:"hash,omitempty"`
	Seq    *int64  `json:"seq,omitempty"`
}

// EntityBatchEntry represents either an entity emit Entry (Emit != nil) or a silent observed
// update Entry (Emit == nil) within a source commitBatch call.
type EntityBatchEntry struct {
	EntityKey     string             `json:"entity_key"`
	ObservedState string             `json:"observed_state"`
	ObservedHash  string             `json:"observed_hash"`
	Emit          *EntityObserveEmit `json:"emit,omitempty"`
	Expect        *EntityBatchExpect `json:"expect,omitempty"`
}

// SourceBatchItem preserves the exact submission order of a commitBatch element.
// Exactly one of LegacyMessage or EntityEntry must be non-nil.
type SourceBatchItem struct {
	LegacyMessage *MessageCreateInput
	EntityEntry   *EntityBatchEntry
}

// Message represents a persisted immutable observation snapshot with live entity state projection.
type Message struct {
	ID             string            `json:"id"`
	EntityID       string            `json:"entity_id,omitempty"`
	SourceID       string            `json:"source_id"`
	ExternalID     string            `json:"external_id"`
	ObservationSeq int64             `json:"observation_seq,omitempty"`
	Change         ObservationChange `json:"change,omitempty"`
	Kind           string            `json:"kind"`
	Title          string            `json:"title"`
	Content        string            `json:"content"`
	ContentType    ContentType       `json:"content_type"`
	ReceivedAt     string            `json:"received_at"`
	OccurredAt     *string           `json:"occurred_at,omitempty"`
	OriginalURL    *string           `json:"original_url,omitempty"`
	Metadata       json.RawMessage   `json:"metadata,omitempty"`
	ReadStatus     ReadStatus        `json:"read_status"`
	ReadAt         *string           `json:"read_at,omitempty"`
	TriageStatus   TriageStatus      `json:"triage_status"`
	Labels         []string          `json:"labels"`
	Summary        *string           `json:"summary,omitempty"`
	TriagedBy      *TriageActor      `json:"triaged_by,omitempty"`
	TriagedAt      *string           `json:"triaged_at,omitempty"`
	TriageRevision int64             `json:"triage_revision"`
}

// Clone returns a deep copy of the message so callers cannot mutate shared slices or pointers.
func (m Message) Clone() Message {
	out := m
	out.OccurredAt = clonePtr(m.OccurredAt)
	out.OriginalURL = clonePtr(m.OriginalURL)
	out.ReadAt = clonePtr(m.ReadAt)
	out.Summary = clonePtr(m.Summary)
	out.TriagedBy = clonePtr(m.TriagedBy)
	out.TriagedAt = clonePtr(m.TriagedAt)
	if m.Metadata != nil {
		out.Metadata = append(json.RawMessage(nil), m.Metadata...)
	}
	if len(m.Labels) == 0 {
		out.Labels = []string{}
	} else {
		out.Labels = make([]string, len(m.Labels))
		copy(out.Labels, m.Labels)
	}
	return out
}

// DomainEvent represents a persisted append-only outbox event.
type DomainEvent struct {
	Seq        int64           `json:"seq"`
	Type       EventType       `json:"type"`
	RecordedAt string          `json:"recorded_at"`
	EntityID   string          `json:"entity_id"`
	SourceID   string          `json:"source_id"`
	TargetID   *string         `json:"target_id,omitempty"`
	Payload    json.RawMessage `json:"payload"`
}

// Clone returns a deep copy of the event.
func (e DomainEvent) Clone() DomainEvent {
	out := e
	out.TargetID = clonePtr(e.TargetID)
	if e.Payload != nil {
		out.Payload = append(json.RawMessage(nil), e.Payload...)
	}
	return out
}

// NewDomainEvent is an event ready to be appended to the outbox table.
type NewDomainEvent struct {
	Type       EventType
	RecordedAt string
	EntityID   string
	SourceID   string
	TargetID   *string
	Payload    json.RawMessage
}

type MessageCreateInput struct {
	SourceID    string          `json:"source_id"`
	ExternalID  string          `json:"external_id"`
	Kind        string          `json:"kind"`
	Title       string          `json:"title"`
	Content     string          `json:"content"`
	ContentType ContentType     `json:"content_type"`
	OccurredAt  *string         `json:"occurred_at,omitempty"`
	OriginalURL *string         `json:"original_url,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
}

type MessageCreateOutput struct {
	Message      Message `json:"message"`
	Deduplicated bool    `json:"deduplicated"`
}

type MessageListInput struct {
	SourceID       *string       `json:"source_id,omitempty"`
	Kind           *string       `json:"kind,omitempty"`
	ReadStatus     *ReadStatus   `json:"read_status,omitempty"`
	TriageStatus   *TriageStatus `json:"triage_status,omitempty"`
	TriagedBy      *TriageActor  `json:"triaged_by,omitempty"`
	Label          *string       `json:"label,omitempty"`
	ReceivedAfter  *string       `json:"received_after,omitempty"`
	ReceivedBefore *string       `json:"received_before,omitempty"`
	Limit          *int          `json:"limit,omitempty"`
	Cursor         *string       `json:"cursor,omitempty"`
}

type MessageListOutput struct {
	Messages   []Message `json:"messages"`
	NextCursor *string   `json:"next_cursor"`
}

type MessageSetReadInput struct {
	MessageID string `json:"message_id"`
	Read      bool   `json:"read"`
}

// MessageTriageInput requests an atomic triage update.
// Desktop intentionally omits override_human to enforce human triage protection.
type MessageTriageInput struct {
	MessageID        string               `json:"message_id"`
	TriageStatus     TriageStatus         `json:"triage_status"`
	Actor            TriageActor          `json:"actor"`
	ExpectedRevision int64                `json:"expected_revision"`
	Summary          FieldPatch[string]   `json:"summary,omitzero"`
	Labels           FieldPatch[[]string] `json:"labels,omitzero"`
	ExplicitStatus   bool                 `json:"-"`
}

type EventListInput struct {
	AfterSeq         int64       `json:"after_seq,omitempty"`
	Types            []EventType `json:"types,omitempty"`
	SourceID         *string     `json:"source_id,omitempty"`
	TargetID         *string     `json:"target_id,omitempty"`
	Limit            *int        `json:"limit,omitempty"`
	ExcludeSourceIDs []string    `json:"-"`
}

type EventListOutput struct {
	Events           []DomainEvent `json:"events"`
	NextAfterSeq     int64         `json:"next_after_seq"`
	HasMore          bool          `json:"has_more"`
	LatestSeq        int64         `json:"latest_seq"`
	PrunedThroughSeq int64         `json:"pruned_through_seq"`
	GapDetected      bool          `json:"gap_detected"`
}

// TargetConfig represents a delivery target identity and versioned configuration (R5-a).
type TargetConfig struct {
	InstanceID          string            `json:"instance_id"`
	TargetID            string            `json:"target_id"`
	PluginInstanceID    string            `json:"plugin_instance_id"`
	DestinationMetaJSON json.RawMessage   `json:"destination_meta_json"`
	Idempotency         TargetIdempotency `json:"idempotency"`
	MaxAttempts         int               `json:"max_attempts"`
	ConfigRevision      int64             `json:"config_revision"`
	DeletedAt           *string           `json:"deleted_at,omitempty"`
	UpdatedAt           string            `json:"updated_at"`
}

func (t TargetConfig) Clone() TargetConfig {
	out := t
	out.DeletedAt = clonePtr(t.DeletedAt)
	if t.DestinationMetaJSON != nil {
		out.DestinationMetaJSON = append(json.RawMessage(nil), t.DestinationMetaJSON...)
	}
	return out
}

type TargetConfigCreateInput struct {
	TargetID            string            `json:"target_id"`
	PluginInstanceID    string            `json:"plugin_instance_id"`
	DestinationMetaJSON json.RawMessage   `json:"destination_meta_json,omitempty"`
	Idempotency         TargetIdempotency `json:"idempotency"`
	MaxAttempts         int               `json:"max_attempts,omitempty"`
}

type TargetConfigUpdateInput struct {
	TargetID            string             `json:"target_id"`
	InstanceID          string             `json:"instance_id,omitempty"`
	ExpectedRevision    int64              `json:"expected_revision"`
	NewRevision         *int64             `json:"new_revision,omitempty"`
	PluginInstanceID    *string            `json:"plugin_instance_id,omitempty"`
	DestinationMetaJSON json.RawMessage    `json:"destination_meta_json,omitempty"`
	Idempotency         *TargetIdempotency `json:"idempotency,omitempty"`
	MaxAttempts         *int               `json:"max_attempts,omitempty"`
}

// PendingDispatch records a local outbound dispatch intent keyed by request_id so
// multiple intents for the same (message_id, target_id) can coexist and be reconciled across restarts.
type PendingDispatch struct {
	RequestID        string                `json:"request_id"`
	MessageID        string                `json:"message_id"`
	TargetID         string                `json:"target_id"`
	TargetInstanceID string                `json:"target_instance_id"`
	CreatedAt        string                `json:"created_at"`
	Status           PendingDispatchStatus `json:"status"`
}

type PendingDispatchCreateInput struct {
	RequestID        string `json:"request_id"`
	MessageID        string `json:"message_id"`
	TargetID         string `json:"target_id"`
	TargetInstanceID string `json:"target_instance_id,omitempty"`
}

type PendingDispatchListInput struct {
	MessageID *string                `json:"message_id,omitempty"`
	TargetID  *string                `json:"target_id,omitempty"`
	Status    *PendingDispatchStatus `json:"status,omitempty"`
}

type PendingDispatchReconcileResult struct {
	Dispatch *PendingDispatch `json:"dispatch,omitempty"`
	Delivery *Delivery        `json:"delivery,omitempty"`
	Found    bool             `json:"found"`
}

// DeliveryError is the structured error object persisted in deliveries.error_json.
type DeliveryError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Delivery represents a persisted outbound delivery task and its state machine record.
type Delivery struct {
	ID                string            `json:"id"`
	MessageID         string            `json:"message_id"`
	TargetID          string            `json:"target_id"`
	TargetInstanceID  string            `json:"target_instance_id"`
	ConfigRevision    int64             `json:"config_revision"`
	TargetIdempotency TargetIdempotency `json:"target_idempotency"`
	RequestID         string            `json:"request_id"`
	Status            DeliveryStatus    `json:"status"`
	AttemptCount      int               `json:"attempt_count"`
	MaxAttempts       int               `json:"max_attempts"`
	SendAttempted     bool              `json:"send_attempted"`
	ClaimID           *string           `json:"claim_id,omitempty"`
	LeaseExpiresAt    *string           `json:"lease_expires_at,omitempty"`
	FinalizedBy       *FinalizedBy      `json:"finalized_by,omitempty"`
	ReceiptJSON       json.RawMessage   `json:"receipt,omitempty"`
	ErrorJSON         json.RawMessage   `json:"error,omitempty"`
	CreatedAt         string            `json:"created_at"`
	UpdatedAt         string            `json:"updated_at"`
}

func (d Delivery) Clone() Delivery {
	out := d
	out.ClaimID = clonePtr(d.ClaimID)
	out.LeaseExpiresAt = clonePtr(d.LeaseExpiresAt)
	out.FinalizedBy = clonePtr(d.FinalizedBy)
	if d.ReceiptJSON != nil {
		out.ReceiptJSON = append(json.RawMessage(nil), d.ReceiptJSON...)
	}
	if d.ErrorJSON != nil {
		out.ErrorJSON = append(json.RawMessage(nil), d.ErrorJSON...)
	}
	return out
}

type MessageGetOutput struct {
	Message           Message    `json:"message"`
	Deliveries        []Delivery `json:"deliveries"`
	DeliveriesHasMore bool       `json:"deliveries_has_more,omitempty"`
}

type DeliveryCreateInput struct {
	MessageID              string `json:"message_id"`
	TargetID               string `json:"target_id"`
	RequestID              string `json:"request_id"`
	ExpectedConfigRevision int64  `json:"expected_config_revision,omitempty"`
}

// DeliveryCreateReplacingPendingDispatchInput atomically verifies that an unresolved
// pending_dispatches row still has no materialized delivery and still matches the active
// target instance, creates the replacement delivery under NewRequestID, and deletes
// OldRequestID (and any NewRequestID placeholder) inside one BEGIN IMMEDIATE transaction.
type DeliveryCreateReplacingPendingDispatchInput struct {
	OldRequestID           string `json:"old_request_id"`
	NewRequestID           string `json:"new_request_id"`
	MessageID              string `json:"message_id"`
	TargetID               string `json:"target_id"`
	ExpectedTargetInstance string `json:"expected_target_instance"`
}

type DeliveryCreateOutput struct {
	Delivery     Delivery `json:"delivery"`
	Deduplicated bool     `json:"deduplicated"`
}

type DeliveryListInput struct {
	MessageID   *string         `json:"message_id,omitempty"`
	TargetID    *string         `json:"target_id,omitempty"`
	Status      *DeliveryStatus `json:"status,omitempty"`
	FinalizedBy *FinalizedBy    `json:"finalized_by,omitempty"`
	Limit       *int            `json:"limit,omitempty"`
	Cursor      *string         `json:"cursor,omitempty"`
}

type DeliveryListOutput struct {
	Deliveries []Delivery `json:"deliveries"`
	NextCursor *string    `json:"next_cursor"`
}

type DeliveryClaimInput struct {
	TargetID string        `json:"target_id"`
	LeaseTTL time.Duration `json:"lease_ttl,omitempty"`
}

type DeliveryClaimOutput struct {
	Delivery *Delivery `json:"delivery"`
	Message  *Message  `json:"message"`
}

type DeliveryAbandonInput struct {
	DeliveryID string          `json:"delivery_id"`
	ClaimID    string          `json:"claim_id"`
	ErrorJSON  json.RawMessage `json:"error,omitempty"`
}

type DeliveryReportInput struct {
	DeliveryID  string          `json:"delivery_id"`
	ClaimID     string          `json:"claim_id"`
	Outcome     DeliveryStatus  `json:"outcome"`
	ReceiptJSON json.RawMessage `json:"receipt,omitempty"`
	ErrorJSON   json.RawMessage `json:"error,omitempty"`
}

type RecoverExpiredLeasesOutput struct {
	SettledCount     int        `json:"settled_count"`
	NextLeaseExpires *time.Time `json:"next_lease_expires,omitempty"`
}

// Ptr returns a pointer to a copy of v.
func Ptr[T any](v T) *T {
	return &v
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
