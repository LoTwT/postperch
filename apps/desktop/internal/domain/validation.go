package domain

import (
	"fmt"
	"net/url"
	"strings"
)

type ValidatedMessageListInput struct {
	SourceID          *string
	Kind              *string
	ReadStatus        *ReadStatus
	TriageStatus      *TriageStatus
	TriagedBy         *TriageActor
	Label             *string
	ReceivedAfterUTC  *string
	ReceivedBeforeUTC *string
	Limit             int
	Cursor            *KeysetCursor
	CursorTSUTC       string
}

type ValidatedMessageTriageInput struct {
	MessageID        string
	TriageStatus     TriageStatus
	Actor            TriageActor
	ExpectedRevision int64
	Summary          FieldPatch[string]
	Labels           FieldPatch[[]string]
}

type ValidatedEventListInput struct {
	AfterSeq int64
	Types    []EventType
	SourceID *string
	TargetID *string
	Limit    int
}

func requireNonEmptyString(field, value string) error {
	if strings.TrimSpace(value) == "" {
		return InvalidArgument(fmt.Sprintf("%s must be a non-empty string", field))
	}
	return nil
}

func validateLimit(limit *int, defaultLimit int) (int, error) {
	if limit == nil {
		return defaultLimit, nil
	}
	if *limit < MinListLimit || *limit > MaxListLimit {
		return 0, InvalidArgument(fmt.Sprintf("limit must be an integer between %d and %d", MinListLimit, MaxListLimit))
	}
	return *limit, nil
}

func ValidateMessageCreateInput(in MessageCreateInput) error {
	if err := requireNonEmptyString("source_id", in.SourceID); err != nil {
		return err
	}
	if err := requireNonEmptyString("external_id", in.ExternalID); err != nil {
		return err
	}
	if err := requireNonEmptyString("kind", in.Kind); err != nil {
		return err
	}
	if err := requireNonEmptyString("title", in.Title); err != nil {
		return err
	}
	if !in.ContentType.IsValid() {
		return InvalidArgument(`content_type must be one of "text/plain", "text/markdown", or "text/html"`)
	}
	if in.OccurredAt != nil && !IsValidRFC3339(*in.OccurredAt) {
		return InvalidArgument("occurred_at must be an RFC 3339 timestamp with timezone")
	}
	if in.OriginalURL != nil {
		if err := validateURL(*in.OriginalURL); err != nil {
			return err
		}
	}
	if len(in.Metadata) > 0 {
		if err := ValidateJSONObject(in.Metadata); err != nil {
			return InvalidArgument("metadata must be a JSON object")
		}
	}
	return nil
}

func validateURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return InvalidArgument("original_url must be a non-empty URL string")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || (u.Host == "" && u.Opaque == "") {
		return InvalidArgument("original_url must be a valid URL string")
	}
	return nil
}

func ValidateMessageListInput(in MessageListInput) (ValidatedMessageListInput, error) {
	limit, err := validateLimit(in.Limit, DefaultMessageListLimit)
	if err != nil {
		return ValidatedMessageListInput{}, err
	}

	out := ValidatedMessageListInput{
		Limit: limit,
	}

	if in.SourceID != nil {
		if err := requireNonEmptyString("source_id", *in.SourceID); err != nil {
			return ValidatedMessageListInput{}, err
		}
		out.SourceID = clonePtr(in.SourceID)
	}
	if in.Kind != nil {
		if err := requireNonEmptyString("kind", *in.Kind); err != nil {
			return ValidatedMessageListInput{}, err
		}
		out.Kind = clonePtr(in.Kind)
	}
	if in.ReadStatus != nil {
		if !in.ReadStatus.IsValid() {
			return ValidatedMessageListInput{}, InvalidArgument(`read_status must be "unread" or "read"`)
		}
		out.ReadStatus = clonePtr(in.ReadStatus)
	}
	if in.TriageStatus != nil {
		if !in.TriageStatus.IsValid() {
			return ValidatedMessageListInput{}, InvalidArgument(`triage_status must be "untriaged", "triaged", "archived", or "dismissed"`)
		}
		out.TriageStatus = clonePtr(in.TriageStatus)
	}
	if in.TriagedBy != nil {
		if !in.TriagedBy.IsValid() {
			return ValidatedMessageListInput{}, InvalidArgument(`triaged_by must be "human" or "agent"`)
		}
		out.TriagedBy = clonePtr(in.TriagedBy)
	}
	if in.Label != nil {
		if err := requireNonEmptyString("label", *in.Label); err != nil {
			return ValidatedMessageListInput{}, err
		}
		// Preserve exact label text (including leading/trailing spaces, commas, newlines).
		out.Label = clonePtr(in.Label)
	}
	if in.ReceivedAfter != nil {
		afterUTC, err := FormatLowerBoundUTC(*in.ReceivedAfter)
		if err != nil {
			return ValidatedMessageListInput{}, InvalidArgument("received_after must be an RFC 3339 timestamp with timezone")
		}
		out.ReceivedAfterUTC = &afterUTC
	}
	if in.ReceivedBefore != nil {
		beforeUTC, err := FormatUpperBoundUTC(*in.ReceivedBefore)
		if err != nil {
			return ValidatedMessageListInput{}, InvalidArgument("received_before must be an RFC 3339 timestamp with timezone")
		}
		out.ReceivedBeforeUTC = &beforeUTC
	}
	if in.ReceivedAfter != nil && in.ReceivedBefore != nil {
		cmp, err := CompareRFC3339(*in.ReceivedAfter, *in.ReceivedBefore)
		if err != nil {
			return ValidatedMessageListInput{}, err
		}
		if cmp > 0 {
			return ValidatedMessageListInput{}, InvalidArgument("received_after must not be after received_before")
		}
	}
	if in.Cursor != nil {
		cursor, err := DecodeKeysetCursor(CursorKindMessage, *in.Cursor)
		if err != nil {
			return ValidatedMessageListInput{}, err
		}
		cursorTSUTC, err := FormatUpperBoundUTC(cursor.TS)
		if err != nil {
			return ValidatedMessageListInput{}, InvalidArgument("cursor is malformed")
		}
		out.Cursor = &cursor
		out.CursorTSUTC = cursorTSUTC
	}

	return out, nil
}

func ValidateMessageSetReadInput(in MessageSetReadInput) error {
	return requireNonEmptyString("message_id", in.MessageID)
}

func ValidateMessageTriageInput(in MessageTriageInput) (ValidatedMessageTriageInput, error) {
	if err := requireNonEmptyString("message_id", in.MessageID); err != nil {
		return ValidatedMessageTriageInput{}, err
	}
	if !in.TriageStatus.IsValid() {
		return ValidatedMessageTriageInput{}, InvalidArgument(`triage_status must be "untriaged", "triaged", "archived", or "dismissed"`)
	}
	if !in.Actor.IsValid() {
		return ValidatedMessageTriageInput{}, InvalidArgument(`actor must be "human" or "agent"`)
	}
	if in.ExpectedRevision < 0 {
		return ValidatedMessageTriageInput{}, InvalidArgument("expected_revision must be a non-negative integer")
	}

	var summaryPatch FieldPatch[string]
	switch in.Summary.Op {
	case PatchPreserve:
		summaryPatch = Preserve[string]()
	case PatchClear:
		summaryPatch = Clear[string]()
	case PatchSet:
		if in.Summary.Value == "" {
			summaryPatch = Clear[string]()
		} else if strings.TrimSpace(in.Summary.Value) == "" {
			return ValidatedMessageTriageInput{}, InvalidArgument(`summary must be a non-empty string, "", or null (whitespace-only is invalid)`)
		} else {
			summaryPatch = Set(in.Summary.Value)
		}
	default:
		return ValidatedMessageTriageInput{}, InvalidArgument("invalid summary patch operation")
	}

	var labelsPatch FieldPatch[[]string]
	switch in.Labels.Op {
	case PatchPreserve:
		labelsPatch = Preserve[[]string]()
	case PatchClear:
		labelsPatch = Clear[[]string]()
	case PatchSet:
		if len(in.Labels.Value) == 0 {
			labelsPatch = Clear[[]string]()
		} else {
			deduped := make([]string, 0, len(in.Labels.Value))
			seen := make(map[string]struct{}, len(in.Labels.Value))
			for _, label := range in.Labels.Value {
				if strings.TrimSpace(label) == "" {
					return ValidatedMessageTriageInput{}, InvalidArgument("each label must be a non-empty string")
				}
				// Lossless label handling: never trim or split on commas/newlines.
				if _, exists := seen[label]; !exists {
					seen[label] = struct{}{}
					deduped = append(deduped, label)
				}
			}
			labelsPatch = Set(deduped)
		}
	default:
		return ValidatedMessageTriageInput{}, InvalidArgument("invalid labels patch operation")
	}

	return ValidatedMessageTriageInput{
		MessageID:        in.MessageID,
		TriageStatus:     in.TriageStatus,
		Actor:            in.Actor,
		ExpectedRevision: in.ExpectedRevision,
		Summary:          summaryPatch,
		Labels:           labelsPatch,
	}, nil
}

func ValidateEventListInput(in EventListInput) (ValidatedEventListInput, error) {
	if in.AfterSeq < 0 {
		return ValidatedEventListInput{}, InvalidArgument("after_seq must be a non-negative integer")
	}
	limit, err := validateLimit(in.Limit, DefaultEventListLimit)
	if err != nil {
		return ValidatedEventListInput{}, err
	}

	out := ValidatedEventListInput{
		AfterSeq: in.AfterSeq,
		Limit:    limit,
	}

	if in.Types != nil {
		if len(in.Types) == 0 {
			return ValidatedEventListInput{}, InvalidArgument("types must be a non-empty array of event names")
		}
		deduped := make([]EventType, 0, len(in.Types))
		seen := make(map[EventType]struct{}, len(in.Types))
		for _, evType := range in.Types {
			if !IsValidEventType(evType) {
				return ValidatedEventListInput{}, InvalidArgument(fmt.Sprintf("unknown event type %q", evType))
			}
			if _, exists := seen[evType]; !exists {
				seen[evType] = struct{}{}
				deduped = append(deduped, evType)
			}
		}
		out.Types = deduped
	}

	if in.SourceID != nil {
		if err := requireNonEmptyString("source_id", *in.SourceID); err != nil {
			return ValidatedEventListInput{}, err
		}
		out.SourceID = clonePtr(in.SourceID)
	}
	if in.TargetID != nil {
		if err := requireNonEmptyString("target_id", *in.TargetID); err != nil {
			return ValidatedEventListInput{}, err
		}
		out.TargetID = clonePtr(in.TargetID)
	}

	return out, nil
}
