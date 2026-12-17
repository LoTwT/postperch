package domain

import (
	"encoding/json"
	"net/url"
	"strings"
)

type EventType string

const (
	EventMessageReceived    EventType = "message.received"
	EventMessageReadChanged EventType = "message.read_changed"
	EventMessageTriaged     EventType = "message.triaged"
	EventEntityObserved     EventType = "entity.observed"
	EventEntityTriaged      EventType = "entity.triaged"
	EventEntityResurfaced   EventType = "entity.resurfaced"
	EventEntityReadChanged  EventType = "entity.read_changed"
	EventDeliveryPending    EventType = "delivery.pending"
	EventDeliveryClaimed    EventType = "delivery.claimed"
	EventDeliveryDelivered  EventType = "delivery.delivered"
	EventDeliveryFailed     EventType = "delivery.failed"
	EventDeliveryUnknown    EventType = "delivery.unknown"
)

const (
	ResourceURIEvents = "postperch://events"
	ResourceURIInbox  = "postperch://inbox"
)

type PendingReason string

const (
	PendingReasonCreated      PendingReason = "created"
	PendingReasonLeaseExpired PendingReason = "lease_expired"
	PendingReasonAbandoned    PendingReason = "abandoned"
)

func IsValidEventType(t EventType) bool {
	switch t {
	case EventMessageReceived,
		EventMessageReadChanged,
		EventMessageTriaged,
		EventEntityObserved,
		EventEntityTriaged,
		EventEntityResurfaced,
		EventEntityReadChanged,
		EventDeliveryPending,
		EventDeliveryClaimed,
		EventDeliveryDelivered,
		EventDeliveryFailed,
		EventDeliveryUnknown:
		return true
	default:
		return false
	}
}

func IsMessageEvent(t EventType) bool {
	return strings.HasPrefix(string(t), "message.")
}

func IsEntityEvent(t EventType) bool {
	switch t {
	case EventEntityObserved,
		EventEntityTriaged,
		EventEntityResurfaced,
		EventEntityReadChanged:
		return true
	default:
		return false
	}
}

// IsInboxEvent reports whether an event advances the postperch://inbox watermark and triggers
// inbox resource update notifications.
func IsInboxEvent(t EventType) bool {
	return IsMessageEvent(t) || IsEntityEvent(t)
}

func IsDeliveryEvent(t EventType) bool {
	return strings.HasPrefix(string(t), "delivery.")
}

// BuildTargetPendingURI constructs the internal resource URI for a target's pending queue.
// External MCP servers must still enforce their own 2-URI whitelist (events + inbox).
func BuildTargetPendingURI(targetID string) string {
	return "postperch://targets/" + url.PathEscape(targetID) + "/pending"
}

// AffectedResourceURIs returns the deduplicated set of resource URIs affected by a batch of
// committed events, preserving deterministic order:
//   - postperch://events for any non-empty event batch
//   - postperch://inbox for any message.* event
//   - postperch://targets/<target_id>/pending for any delivery.pending event with a target_id
func AffectedResourceURIs(events []DomainEvent) []string {
	if len(events) == 0 {
		return nil
	}

	seen := map[string]struct{}{
		ResourceURIEvents: {},
	}
	uris := []string{ResourceURIEvents}

	for _, ev := range events {
		if IsInboxEvent(ev.Type) {
			if _, ok := seen[ResourceURIInbox]; !ok {
				seen[ResourceURIInbox] = struct{}{}
				uris = append(uris, ResourceURIInbox)
			}
		} else if ev.Type == EventDeliveryPending && ev.TargetID != nil && *ev.TargetID != "" {
			uri := BuildTargetPendingURI(*ev.TargetID)
			if _, ok := seen[uri]; !ok {
				seen[uri] = struct{}{}
				uris = append(uris, uri)
			}
		}
	}
	return uris
}

func NewMessageReceivedEvent(msg Message) (NewDomainEvent, error) {
	payload, err := json.Marshal(struct {
		MessageID  string `json:"message_id"`
		SourceID   string `json:"source_id"`
		ExternalID string `json:"external_id"`
		Kind       string `json:"kind"`
		ReceivedAt string `json:"received_at"`
	}{
		MessageID:  msg.ID,
		SourceID:   msg.SourceID,
		ExternalID: msg.ExternalID,
		Kind:       msg.Kind,
		ReceivedAt: msg.ReceivedAt,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventMessageReceived,
		RecordedAt: msg.ReceivedAt,
		EntityID:   msg.ID,
		SourceID:   msg.SourceID,
		Payload:    payload,
	}, nil
}

func NewMessageReadChangedEvent(msg Message, recordedAt string) (NewDomainEvent, error) {
	payload, err := json.Marshal(struct {
		MessageID  string     `json:"message_id"`
		ReadStatus ReadStatus `json:"read_status"`
		ReadAt     *string    `json:"read_at,omitempty"`
	}{
		MessageID:  msg.ID,
		ReadStatus: msg.ReadStatus,
		ReadAt:     msg.ReadAt,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventMessageReadChanged,
		RecordedAt: recordedAt,
		EntityID:   msg.ID,
		SourceID:   msg.SourceID,
		Payload:    payload,
	}, nil
}

func NewMessageTriagedEvent(msg Message, recordedAt string) (NewDomainEvent, error) {
	labels := msg.Labels
	if labels == nil {
		labels = []string{}
	}
	payload, err := json.Marshal(struct {
		MessageID      string       `json:"message_id"`
		TriageStatus   TriageStatus `json:"triage_status"`
		TriagedBy      *TriageActor `json:"triaged_by,omitempty"`
		Labels         []string     `json:"labels"`
		TriagedAt      *string      `json:"triaged_at,omitempty"`
		Summary        *string      `json:"summary,omitempty"`
		TriageRevision int64        `json:"triage_revision"`
	}{
		MessageID:      msg.ID,
		TriageStatus:   msg.TriageStatus,
		TriagedBy:      msg.TriagedBy,
		Labels:         labels,
		TriagedAt:      msg.TriagedAt,
		Summary:        msg.Summary,
		TriageRevision: msg.TriageRevision,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventMessageTriaged,
		RecordedAt: recordedAt,
		EntityID:   msg.ID,
		SourceID:   msg.SourceID,
		Payload:    payload,
	}, nil
}

func NewEntityObservedEvent(
	entity Entity,
	messageID string,
	change ObservationChange,
	recordedAt string,
) (NewDomainEvent, error) {
	payload, err := json.Marshal(struct {
		EntityID       string            `json:"entity_id"`
		SourceKey      string            `json:"source_key"`
		EntityKey      string            `json:"entity_key"`
		MessageID      string            `json:"message_id"`
		Change         ObservationChange `json:"change"`
		ObservedState  string            `json:"observed_state"`
		ObservationSeq int64             `json:"observation_seq"`
		TriageStatus   TriageStatus      `json:"triage_status"`
		TriageRevision int64             `json:"triage_revision"`
		ReadStatus     ReadStatus        `json:"read_status"`
	}{
		EntityID:       entity.ID,
		SourceKey:      entity.SourceKey,
		EntityKey:      entity.EntityKey,
		MessageID:      messageID,
		Change:         change,
		ObservedState:  entity.ObservedState,
		ObservationSeq: entity.ObservationSeq,
		TriageStatus:   entity.TriageStatus,
		TriageRevision: entity.TriageRevision,
		ReadStatus:     entity.ReadStatus,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventEntityObserved,
		RecordedAt: recordedAt,
		EntityID:   entity.ID,
		SourceID:   entity.SourceKey,
		Payload:    payload,
	}, nil
}

func NewEntityTriagedEvent(
	entity Entity,
	actor TriageActor,
	reason string,
	recordedAt string,
) (NewDomainEvent, error) {
	labels := entity.Labels
	if labels == nil {
		labels = []string{}
	}
	var actorPtr *TriageActor
	if actor != "" {
		a := actor
		actorPtr = &a
	}
	payload, err := json.Marshal(struct {
		EntityID       string       `json:"entity_id"`
		MessageID      string       `json:"message_id,omitempty"`
		TriageStatus   TriageStatus `json:"triage_status"`
		Actor          *TriageActor `json:"actor,omitempty"`
		TriagedBy      *TriageActor `json:"triaged_by,omitempty"`
		Labels         []string     `json:"labels"`
		TriagedAt      *string      `json:"triaged_at,omitempty"`
		Summary        *string      `json:"summary,omitempty"`
		ObservationSeq int64        `json:"observation_seq"`
		TriageRevision int64        `json:"triage_revision"`
		Reason         string       `json:"reason,omitempty"`
	}{
		EntityID:       entity.ID,
		MessageID:      entity.HeadMessageID,
		TriageStatus:   entity.TriageStatus,
		Actor:          actorPtr,
		TriagedBy:      entity.TriagedBy,
		Labels:         labels,
		TriagedAt:      entity.TriagedAt,
		Summary:        entity.Summary,
		ObservationSeq: entity.ObservationSeq,
		TriageRevision: entity.TriageRevision,
		Reason:         reason,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventEntityTriaged,
		RecordedAt: recordedAt,
		EntityID:   entity.ID,
		SourceID:   entity.SourceKey,
		Payload:    payload,
	}, nil
}

func NewEntityResurfacedEvent(
	entity Entity,
	messageID string,
	previousStatus TriageStatus,
	reason string,
	recordedAt string,
) (NewDomainEvent, error) {
	actor := TriageActorSystem
	payload, err := json.Marshal(struct {
		EntityID       string       `json:"entity_id"`
		MessageID      string       `json:"message_id"`
		ObservationSeq int64        `json:"observation_seq"`
		TriageRevision int64        `json:"triage_revision"`
		PreviousStatus TriageStatus `json:"previous_status"`
		TriageStatus   TriageStatus `json:"triage_status"`
		Actor          TriageActor  `json:"actor"`
		Reason         string       `json:"reason"`
	}{
		EntityID:       entity.ID,
		MessageID:      messageID,
		ObservationSeq: entity.ObservationSeq,
		TriageRevision: entity.TriageRevision,
		PreviousStatus: previousStatus,
		TriageStatus:   entity.TriageStatus,
		Actor:          actor,
		Reason:         reason,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventEntityResurfaced,
		RecordedAt: recordedAt,
		EntityID:   entity.ID,
		SourceID:   entity.SourceKey,
		Payload:    payload,
	}, nil
}

func NewEntityReadChangedEvent(entity Entity, recordedAt string) (NewDomainEvent, error) {
	payload, err := json.Marshal(struct {
		EntityID       string     `json:"entity_id"`
		MessageID      string     `json:"message_id,omitempty"`
		ObservationSeq int64      `json:"observation_seq"`
		TriageRevision int64      `json:"triage_revision"`
		ReadStatus     ReadStatus `json:"read_status"`
		ReadAt         *string    `json:"read_at,omitempty"`
	}{
		EntityID:       entity.ID,
		MessageID:      entity.HeadMessageID,
		ObservationSeq: entity.ObservationSeq,
		TriageRevision: entity.TriageRevision,
		ReadStatus:     entity.ReadStatus,
		ReadAt:         entity.ReadAt,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventEntityReadChanged,
		RecordedAt: recordedAt,
		EntityID:   entity.ID,
		SourceID:   entity.SourceKey,
		Payload:    payload,
	}, nil
}

func NewDeliveryPendingEvent(
	delivery Delivery,
	sourceID string,
	reason PendingReason,
	recordedAt string,
) (NewDomainEvent, error) {
	payload, err := json.Marshal(struct {
		DeliveryID       string        `json:"delivery_id"`
		MessageID        string        `json:"message_id"`
		TargetID         string        `json:"target_id"`
		TargetInstanceID string        `json:"target_instance_id"`
		ConfigRevision   int64         `json:"config_revision"`
		Reason           PendingReason `json:"reason"`
		AttemptCount     int           `json:"attempt_count"`
		MaxAttempts      int           `json:"max_attempts"`
	}{
		DeliveryID:       delivery.ID,
		MessageID:        delivery.MessageID,
		TargetID:         delivery.TargetID,
		TargetInstanceID: delivery.TargetInstanceID,
		ConfigRevision:   delivery.ConfigRevision,
		Reason:           reason,
		AttemptCount:     delivery.AttemptCount,
		MaxAttempts:      delivery.MaxAttempts,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventDeliveryPending,
		RecordedAt: recordedAt,
		EntityID:   delivery.ID,
		SourceID:   sourceID,
		TargetID:   Ptr(delivery.TargetID),
		Payload:    payload,
	}, nil
}

func NewDeliveryClaimedEvent(
	delivery Delivery,
	sourceID string,
	recordedAt string,
) (NewDomainEvent, error) {
	payload, err := json.Marshal(struct {
		DeliveryID       string  `json:"delivery_id"`
		MessageID        string  `json:"message_id"`
		TargetID         string  `json:"target_id"`
		TargetInstanceID string  `json:"target_instance_id"`
		ConfigRevision   int64   `json:"config_revision"`
		ClaimID          *string `json:"claim_id,omitempty"`
		AttemptCount     int     `json:"attempt_count"`
		MaxAttempts      int     `json:"max_attempts"`
		LeaseExpiresAt   *string `json:"lease_expires_at,omitempty"`
	}{
		DeliveryID:       delivery.ID,
		MessageID:        delivery.MessageID,
		TargetID:         delivery.TargetID,
		TargetInstanceID: delivery.TargetInstanceID,
		ConfigRevision:   delivery.ConfigRevision,
		ClaimID:          delivery.ClaimID,
		AttemptCount:     delivery.AttemptCount,
		MaxAttempts:      delivery.MaxAttempts,
		LeaseExpiresAt:   delivery.LeaseExpiresAt,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventDeliveryClaimed,
		RecordedAt: recordedAt,
		EntityID:   delivery.ID,
		SourceID:   sourceID,
		TargetID:   Ptr(delivery.TargetID),
		Payload:    payload,
	}, nil
}

func NewDeliveryDeliveredEvent(
	delivery Delivery,
	sourceID string,
	recordedAt string,
) (NewDomainEvent, error) {
	payload, err := json.Marshal(struct {
		DeliveryID       string          `json:"delivery_id"`
		MessageID        string          `json:"message_id"`
		TargetID         string          `json:"target_id"`
		TargetInstanceID string          `json:"target_instance_id"`
		ConfigRevision   int64           `json:"config_revision"`
		ClaimID          *string         `json:"claim_id,omitempty"`
		Receipt          json.RawMessage `json:"receipt"`
	}{
		DeliveryID:       delivery.ID,
		MessageID:        delivery.MessageID,
		TargetID:         delivery.TargetID,
		TargetInstanceID: delivery.TargetInstanceID,
		ConfigRevision:   delivery.ConfigRevision,
		ClaimID:          delivery.ClaimID,
		Receipt:          delivery.ReceiptJSON,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventDeliveryDelivered,
		RecordedAt: recordedAt,
		EntityID:   delivery.ID,
		SourceID:   sourceID,
		TargetID:   Ptr(delivery.TargetID),
		Payload:    payload,
	}, nil
}

func NewDeliveryFailedEvent(
	delivery Delivery,
	sourceID string,
	recordedAt string,
) (NewDomainEvent, error) {
	var errRaw *json.RawMessage
	if len(delivery.ErrorJSON) > 0 {
		copied := append(json.RawMessage(nil), delivery.ErrorJSON...)
		errRaw = &copied
	}
	payload, err := json.Marshal(struct {
		DeliveryID       string           `json:"delivery_id"`
		MessageID        string           `json:"message_id"`
		TargetID         string           `json:"target_id"`
		TargetInstanceID string           `json:"target_instance_id"`
		ConfigRevision   int64            `json:"config_revision"`
		ClaimID          *string          `json:"claim_id,omitempty"`
		FinalizedBy      *FinalizedBy     `json:"finalized_by,omitempty"`
		Error            *json.RawMessage `json:"error,omitempty"`
	}{
		DeliveryID:       delivery.ID,
		MessageID:        delivery.MessageID,
		TargetID:         delivery.TargetID,
		TargetInstanceID: delivery.TargetInstanceID,
		ConfigRevision:   delivery.ConfigRevision,
		ClaimID:          delivery.ClaimID,
		FinalizedBy:      delivery.FinalizedBy,
		Error:            errRaw,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventDeliveryFailed,
		RecordedAt: recordedAt,
		EntityID:   delivery.ID,
		SourceID:   sourceID,
		TargetID:   Ptr(delivery.TargetID),
		Payload:    payload,
	}, nil
}

func NewDeliveryUnknownEvent(
	delivery Delivery,
	sourceID string,
	recordedAt string,
) (NewDomainEvent, error) {
	var errRaw *json.RawMessage
	if len(delivery.ErrorJSON) > 0 {
		copied := append(json.RawMessage(nil), delivery.ErrorJSON...)
		errRaw = &copied
	}
	payload, err := json.Marshal(struct {
		DeliveryID       string           `json:"delivery_id"`
		MessageID        string           `json:"message_id"`
		TargetID         string           `json:"target_id"`
		TargetInstanceID string           `json:"target_instance_id"`
		ConfigRevision   int64            `json:"config_revision"`
		ClaimID          *string          `json:"claim_id,omitempty"`
		FinalizedBy      *FinalizedBy     `json:"finalized_by,omitempty"`
		AttemptCount     int              `json:"attempt_count"`
		MaxAttempts      int              `json:"max_attempts"`
		Error            *json.RawMessage `json:"error,omitempty"`
	}{
		DeliveryID:       delivery.ID,
		MessageID:        delivery.MessageID,
		TargetID:         delivery.TargetID,
		TargetInstanceID: delivery.TargetInstanceID,
		ConfigRevision:   delivery.ConfigRevision,
		ClaimID:          delivery.ClaimID,
		FinalizedBy:      delivery.FinalizedBy,
		AttemptCount:     delivery.AttemptCount,
		MaxAttempts:      delivery.MaxAttempts,
		Error:            errRaw,
	})
	if err != nil {
		return NewDomainEvent{}, err
	}
	return NewDomainEvent{
		Type:       EventDeliveryUnknown,
		RecordedAt: recordedAt,
		EntityID:   delivery.ID,
		SourceID:   sourceID,
		TargetID:   Ptr(delivery.TargetID),
		Payload:    payload,
	}, nil
}
