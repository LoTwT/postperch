package domain

import (
	"encoding/json"
	"strings"
)

type EventType string

const (
	EventMessageReceived    EventType = "message.received"
	EventMessageReadChanged EventType = "message.read_changed"
	EventMessageTriaged     EventType = "message.triaged"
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

func IsValidEventType(t EventType) bool {
	switch t {
	case EventMessageReceived,
		EventMessageReadChanged,
		EventMessageTriaged,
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
