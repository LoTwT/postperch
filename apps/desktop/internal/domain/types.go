package domain

import "encoding/json"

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
	TriageActorHuman TriageActor = "human"
	TriageActorAgent TriageActor = "agent"
)

func (a TriageActor) IsValid() bool {
	return a == TriageActorHuman || a == TriageActorAgent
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
)

func (f FinalizedBy) IsValid() bool {
	return f == FinalizedBySender || f == FinalizedByLeaseExpired
}

const (
	DefaultMessageListLimit = 20
	DefaultEventListLimit   = 50
	MinListLimit            = 1
	MaxListLimit            = 100
)

// Message represents a persisted inbox item in PostPerch Desktop.
type Message struct {
	ID             string          `json:"id"`
	SourceID       string          `json:"source_id"`
	ExternalID     string          `json:"external_id"`
	Kind           string          `json:"kind"`
	Title          string          `json:"title"`
	Content        string          `json:"content"`
	ContentType    ContentType     `json:"content_type"`
	ReceivedAt     string          `json:"received_at"`
	OccurredAt     *string         `json:"occurred_at,omitempty"`
	OriginalURL    *string         `json:"original_url,omitempty"`
	Metadata       json.RawMessage `json:"metadata,omitempty"`
	ReadStatus     ReadStatus      `json:"read_status"`
	ReadAt         *string         `json:"read_at,omitempty"`
	TriageStatus   TriageStatus    `json:"triage_status"`
	Labels         []string        `json:"labels"`
	Summary        *string         `json:"summary,omitempty"`
	TriagedBy      *TriageActor    `json:"triaged_by,omitempty"`
	TriagedAt      *string         `json:"triaged_at,omitempty"`
	TriageRevision int64           `json:"triage_revision"`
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
}

type EventListInput struct {
	AfterSeq int64       `json:"after_seq,omitempty"`
	Types    []EventType `json:"types,omitempty"`
	SourceID *string     `json:"source_id,omitempty"`
	TargetID *string     `json:"target_id,omitempty"`
	Limit    *int        `json:"limit,omitempty"`
}

type EventListOutput struct {
	Events       []DomainEvent `json:"events"`
	NextAfterSeq int64         `json:"next_after_seq"`
	HasMore      bool          `json:"has_more"`
	LatestSeq    int64         `json:"latest_seq"`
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
