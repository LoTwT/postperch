package domain

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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
	ExplicitStatus   bool
}

type ValidatedEventListInput struct {
	AfterSeq         int64
	Types            []EventType
	SourceID         *string
	TargetID         *string
	Limit            int
	ExcludeSourceIDs []string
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
	if strings.HasPrefix(in.ExternalID, ReservedObservationExternalIDPrefix) {
		return InvalidArgument(fmt.Sprintf("external_id must not use reserved prefix %q", ReservedObservationExternalIDPrefix))
	}
	return validateMessagePayloadFields(in)
}

func validateMessagePayloadFields(in MessageCreateInput) error {
	if err := requireNonEmptyString("kind", in.Kind); err != nil {
		return err
	}
	if err := requireNonEmptyString("title", in.Title); err != nil {
		return err
	}
	if !in.ContentType.IsValid() {
		return InvalidArgument(`content_type must be one of "text/plain", "text/markdown", or "text/html"`)
	}
	if in.OccurredAt != nil {
		if _, err := NormalizeRFC3339UTC(*in.OccurredAt); err != nil {
			return InvalidArgument("occurred_at must be a valid RFC 3339 timestamp with timezone within 0000..9999 UTC")
		}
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
			return ValidatedMessageListInput{}, InvalidArgument(`triaged_by must be "human", "agent", or "system"`)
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
	if !in.Actor.IsExternalActor() {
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
		if strings.TrimSpace(in.Summary.Value) == "" {
			return ValidatedMessageTriageInput{}, InvalidArgument("summary must be a non-empty string; use explicit Clear/null to clear")
		}
		summaryPatch = Set(in.Summary.Value)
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
		ExplicitStatus:   in.ExplicitStatus,
	}, nil
}

type ValidatedEntityListInput struct {
	SourceKey         *string
	Kind              *string
	ReadStatus        *ReadStatus
	TriageStatus      *TriageStatus
	TriagedBy         *TriageActor
	Label             *string
	Query             string
	FTSTerms          []string
	ShortTerms        []string
	Limit             int
	Cursor            *KeysetCursor
	CursorTSUTC       string
	ExcludeSourceKeys []string
}

func hasASCIIControlOrNUL(s string) bool {
	for _, r := range s {
		if r == 0 || (r >= 0 && r < 0x20) || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// ValidateEntityKind validates and trims an entity head-message kind filter value.
// It rejects NUL/control characters, blank strings, and values exceeding MaxEntityKindRunes.
func ValidateEntityKind(raw string) (string, error) {
	if hasASCIIControlOrNUL(raw) {
		return "", InvalidArgument("kind must not contain NUL or control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", InvalidArgument("kind must be a non-empty string")
	}
	if utf8.RuneCountInString(raw) > MaxEntityKindRunes {
		return "", InvalidArgument(
			fmt.Sprintf("kind exceeds maximum length of %d characters", MaxEntityKindRunes),
		)
	}
	return trimmed, nil
}

func ValidateEntityListInput(in EntityListInput) (ValidatedEntityListInput, error) {
	limit, err := validateLimit(in.Limit, DefaultEntityListLimit)
	if err != nil {
		return ValidatedEntityListInput{}, err
	}
	out := ValidatedEntityListInput{
		Limit:             limit,
		ExcludeSourceKeys: normalizeExcludedSourceKeys(in.ExcludeSourceKeys),
	}
	if in.SourceKey != nil {
		if err := requireNonEmptyString("source_key", *in.SourceKey); err != nil {
			return ValidatedEntityListInput{}, err
		}
		out.SourceKey = clonePtr(in.SourceKey)
	}
	if in.Kind != nil {
		trimmed, err := ValidateEntityKind(*in.Kind)
		if err != nil {
			return ValidatedEntityListInput{}, err
		}
		out.Kind = &trimmed
	}
	if in.ReadStatus != nil {
		if !in.ReadStatus.IsValid() {
			return ValidatedEntityListInput{}, InvalidArgument(`read_status must be "unread" or "read"`)
		}
		out.ReadStatus = clonePtr(in.ReadStatus)
	}
	if in.TriageStatus != nil {
		if !in.TriageStatus.IsValid() {
			return ValidatedEntityListInput{}, InvalidArgument(`triage_status must be "untriaged", "triaged", "archived", or "dismissed"`)
		}
		out.TriageStatus = clonePtr(in.TriageStatus)
	}
	if in.TriagedBy != nil {
		if !in.TriagedBy.IsValid() {
			return ValidatedEntityListInput{}, InvalidArgument(`triaged_by must be "human", "agent", or "system"`)
		}
		out.TriagedBy = clonePtr(in.TriagedBy)
	}
	if in.Label != nil {
		if err := requireNonEmptyString("label", *in.Label); err != nil {
			return ValidatedEntityListInput{}, err
		}
		out.Label = clonePtr(in.Label)
	}
	if in.Query != "" {
		if strings.ContainsRune(in.Query, 0) {
			return ValidatedEntityListInput{}, InvalidArgument("query must not contain NUL bytes")
		}
		if utf8.RuneCountInString(in.Query) > MaxEntitySearchQueryRunes {
			return ValidatedEntityListInput{}, InvalidArgument(
				fmt.Sprintf("query exceeds maximum length of %d runes", MaxEntitySearchQueryRunes),
			)
		}
		trimmed := strings.TrimSpace(in.Query)
		if trimmed != "" {
			rawTerms := strings.Fields(trimmed)
			seen := make(map[string]struct{}, len(rawTerms))
			distinctCount := 0
			for _, term := range rawTerms {
				if _, exists := seen[term]; exists {
					continue
				}
				seen[term] = struct{}{}
				distinctCount++
				if distinctCount > MaxEntitySearchQueryTerms {
					return ValidatedEntityListInput{}, InvalidArgument(
						fmt.Sprintf("query must contain at most %d distinct terms", MaxEntitySearchQueryTerms),
					)
				}
				if utf8.RuneCountInString(term) >= 3 {
					out.FTSTerms = append(out.FTSTerms, term)
				} else {
					out.ShortTerms = append(out.ShortTerms, term)
				}
			}
			out.Query = trimmed
		}
	}
	if in.Cursor != nil {
		cursor, err := DecodeKeysetCursor(CursorKindEntity, *in.Cursor)
		if err != nil {
			return ValidatedEntityListInput{}, err
		}
		cursorTSUTC, err := FormatUpperBoundUTC(cursor.TS)
		if err != nil {
			return ValidatedEntityListInput{}, InvalidArgument("cursor is malformed")
		}
		out.Cursor = &cursor
		out.CursorTSUTC = cursorTSUTC
	}
	return out, nil
}

type ValidatedEntityGetInput struct {
	EntityID             string
	ObservationsLimit    int
	BeforeObservationSeq *int64
}

func ValidateEntityGetInput(in EntityGetInput) (ValidatedEntityGetInput, error) {
	if err := requireNonEmptyString("entity_id", in.EntityID); err != nil {
		return ValidatedEntityGetInput{}, err
	}
	limit := DefaultEntityObservationLimit
	if in.ObservationsLimit != nil {
		if *in.ObservationsLimit < MinListLimit || *in.ObservationsLimit > MaxEntityObservationLimit {
			return ValidatedEntityGetInput{}, InvalidArgument(
				fmt.Sprintf("observations_limit must be an integer between %d and %d", MinListLimit, MaxEntityObservationLimit),
			)
		}
		limit = *in.ObservationsLimit
	}
	var beforeSeq *int64
	if in.BeforeObservationSeq != nil {
		if *in.BeforeObservationSeq < 1 {
			return ValidatedEntityGetInput{}, InvalidArgument("before_observation_seq must be a positive integer (>= 1)")
		}
		beforeSeq = clonePtr(in.BeforeObservationSeq)
	}
	return ValidatedEntityGetInput{
		EntityID:             in.EntityID,
		ObservationsLimit:    limit,
		BeforeObservationSeq: beforeSeq,
	}, nil
}

func ValidateEntitySetReadInput(in EntitySetReadInput) error {
	return requireNonEmptyString("entity_id", in.EntityID)
}

type ValidatedEntityTriageInput struct {
	EntityID            string
	TriageStatus        TriageStatus
	Actor               TriageActor
	ExpectedRevision    int64
	BasedOnSeq          *int64
	Summary             FieldPatch[string]
	Labels              FieldPatch[[]string]
	ExplicitStatus      bool
	ExcludeSourceKeys   []string
	EnforceMCPExclusion bool
}

func ValidateEntityTriageInput(in EntityTriageInput) (ValidatedEntityTriageInput, error) {
	if err := requireNonEmptyString("entity_id", in.EntityID); err != nil {
		return ValidatedEntityTriageInput{}, err
	}
	if !in.TriageStatus.IsValid() {
		return ValidatedEntityTriageInput{}, InvalidArgument(`triage_status must be "untriaged", "triaged", "archived", or "dismissed"`)
	}
	if !in.Actor.IsExternalActor() {
		return ValidatedEntityTriageInput{}, InvalidArgument(`actor must be "human" or "agent"`)
	}
	if in.ExpectedRevision < 0 {
		return ValidatedEntityTriageInput{}, InvalidArgument("expected_revision must be a non-negative integer")
	}
	var basedOnSeq *int64
	if in.BasedOnSeq != nil {
		if *in.BasedOnSeq < 1 {
			return ValidatedEntityTriageInput{}, InvalidArgument("based_on_seq must be a positive integer (>= 1)")
		}
		basedOnSeq = clonePtr(in.BasedOnSeq)
	}

	var summaryPatch FieldPatch[string]
	switch in.Summary.Op {
	case PatchPreserve:
		summaryPatch = Preserve[string]()
	case PatchClear:
		summaryPatch = Clear[string]()
	case PatchSet:
		if strings.TrimSpace(in.Summary.Value) == "" {
			return ValidatedEntityTriageInput{}, InvalidArgument("summary must be a non-empty string; use explicit Clear/null to clear")
		}
		summaryPatch = Set(in.Summary.Value)
	default:
		return ValidatedEntityTriageInput{}, InvalidArgument("invalid summary patch operation")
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
					return ValidatedEntityTriageInput{}, InvalidArgument("each label must be a non-empty string")
				}
				if _, exists := seen[label]; !exists {
					seen[label] = struct{}{}
					deduped = append(deduped, label)
				}
			}
			labelsPatch = Set(deduped)
		}
	default:
		return ValidatedEntityTriageInput{}, InvalidArgument("invalid labels patch operation")
	}

	return ValidatedEntityTriageInput{
		EntityID:            in.EntityID,
		TriageStatus:        in.TriageStatus,
		Actor:               in.Actor,
		ExpectedRevision:    in.ExpectedRevision,
		BasedOnSeq:          basedOnSeq,
		Summary:             summaryPatch,
		Labels:              labelsPatch,
		ExplicitStatus:      in.ExplicitStatus,
		ExcludeSourceKeys:   normalizeExcludedSourceKeys(in.ExcludeSourceKeys),
		EnforceMCPExclusion: in.EnforceMCPExclusion,
	}, nil
}

type ValidatedEntityBatchTriageInput struct {
	Items        []EntityBatchTriageItem
	TriageStatus TriageStatus
	Actor        TriageActor
}

// ValidateEntityBatchTriageInput enforces human-only actor, 1..100 items, valid status,
// deduplication of identical (entity_id, expected_revision) entries, and rejection of
// conflicting expected_revision values for the same entity_id.
func ValidateEntityBatchTriageInput(in EntityBatchTriageInput) (ValidatedEntityBatchTriageInput, error) {
	if in.Actor != TriageActorHuman {
		return ValidatedEntityBatchTriageInput{}, InvalidArgument(`batch triage is restricted to actor "human"`)
	}
	if !in.TriageStatus.IsValid() {
		return ValidatedEntityBatchTriageInput{}, InvalidArgument(`triage_status must be "untriaged", "triaged", "archived", or "dismissed"`)
	}
	if len(in.Items) < 1 || len(in.Items) > MaxEntityBatchSize {
		return ValidatedEntityBatchTriageInput{}, InvalidArgument(
			fmt.Sprintf("items must contain between 1 and %d entries", MaxEntityBatchSize),
		)
	}

	deduped := make([]EntityBatchTriageItem, 0, len(in.Items))
	seen := make(map[string]int64, len(in.Items))
	for i, item := range in.Items {
		if err := requireNonEmptyString(fmt.Sprintf("items[%d].entity_id", i), item.EntityID); err != nil {
			return ValidatedEntityBatchTriageInput{}, err
		}
		if item.ExpectedRevision < 0 {
			return ValidatedEntityBatchTriageInput{}, InvalidArgument(
				fmt.Sprintf("items[%d].expected_revision must be a non-negative integer", i),
			)
		}
		if prevRev, exists := seen[item.EntityID]; exists {
			if prevRev != item.ExpectedRevision {
				return ValidatedEntityBatchTriageInput{}, InvalidArgument(
					fmt.Sprintf(
						"duplicate entity_id %q carries conflicting expected_revision values (%d vs %d)",
						item.EntityID,
						prevRev,
						item.ExpectedRevision,
					),
				)
			}
			continue
		}
		seen[item.EntityID] = item.ExpectedRevision
		deduped = append(deduped, item)
	}

	return ValidatedEntityBatchTriageInput{
		Items:        deduped,
		TriageStatus: in.TriageStatus,
		Actor:        in.Actor,
	}, nil
}

type ValidatedEntityBatchSetReadInput struct {
	EntityIDs []string
	Read      bool
	Actor     TriageActor
}

// ValidateEntityBatchSetReadInput enforces human-only actor, 1..100 entity IDs, and deduplication.
func ValidateEntityBatchSetReadInput(in EntityBatchSetReadInput) (ValidatedEntityBatchSetReadInput, error) {
	if in.Actor != TriageActorHuman {
		return ValidatedEntityBatchSetReadInput{}, InvalidArgument(`batch set_read is restricted to actor "human"`)
	}
	if len(in.EntityIDs) < 1 || len(in.EntityIDs) > MaxEntityBatchSize {
		return ValidatedEntityBatchSetReadInput{}, InvalidArgument(
			fmt.Sprintf("entity_ids must contain between 1 and %d entries", MaxEntityBatchSize),
		)
	}

	deduped := make([]string, 0, len(in.EntityIDs))
	seen := make(map[string]struct{}, len(in.EntityIDs))
	for i, id := range in.EntityIDs {
		if err := requireNonEmptyString(fmt.Sprintf("entity_ids[%d]", i), id); err != nil {
			return ValidatedEntityBatchSetReadInput{}, err
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		deduped = append(deduped, id)
	}

	return ValidatedEntityBatchSetReadInput{
		EntityIDs: deduped,
		Read:      in.Read,
		Actor:     in.Actor,
	}, nil
}

func ValidateEntityKey(key string) error {
	if err := requireNonEmptyString("entity_key", key); err != nil {
		return err
	}
	if len(key) > MaxEntityKeyBytes {
		return InvalidArgument(fmt.Sprintf("entity_key exceeds maximum length of %d bytes", MaxEntityKeyBytes))
	}
	return nil
}

func ValidateEntityLookupKeys(keys []string) error {
	if len(keys) > MaxEntityLookupKeys {
		return InvalidArgument(fmt.Sprintf("entities.lookup accepts at most %d keys", MaxEntityLookupKeys))
	}
	totalBytes := 0
	for i, key := range keys {
		if err := ValidateEntityKey(key); err != nil {
			return InvalidArgument(fmt.Sprintf("keys[%d]: %v", i, err))
		}
		totalBytes += len(key)
		if totalBytes > MaxEntityLookupInputBytes {
			return InvalidArgument(fmt.Sprintf("entities.lookup total input exceeds %d bytes", MaxEntityLookupInputBytes))
		}
	}
	return nil
}

func ValidateEntityBatchExpect(expect *EntityBatchExpect) error {
	if expect == nil {
		return nil
	}
	if expect.Exists == nil && expect.State == nil && expect.Hash == nil && expect.Seq == nil {
		return InvalidArgument("expect must specify at least one condition (exists, state, hash, or seq)")
	}
	if expect.Exists != nil && !*expect.Exists {
		if expect.State != nil || expect.Hash != nil || expect.Seq != nil {
			return InvalidArgument("expect cannot combine exists=false with state, hash, or seq")
		}
	}
	if expect.Seq != nil && *expect.Seq < 0 {
		return InvalidArgument("expect.seq must be a non-negative integer")
	}
	return nil
}

func ValidateEntityBatchEntry(sourceKey string, entry EntityBatchEntry) error {
	if err := requireNonEmptyString("source_key", sourceKey); err != nil {
		return err
	}
	if err := ValidateEntityKey(entry.EntityKey); err != nil {
		return err
	}
	if err := ValidateEntityBatchExpect(entry.Expect); err != nil {
		return err
	}
	if entry.Emit != nil {
		if !entry.Emit.Change.IsValid() {
			return InvalidArgument(`change must be one of "created", "terminal", "revive", "lifecycle_other", or "update"`)
		}
		if entry.Emit.ExternalID != "" {
			if strings.TrimSpace(entry.Emit.ExternalID) == "" {
				return InvalidArgument("emit.external_id must not be whitespace-only")
			}
			if strings.HasPrefix(entry.Emit.ExternalID, ReservedObservationExternalIDPrefix) {
				return InvalidArgument(fmt.Sprintf("emit.external_id must not use reserved prefix %q", ReservedObservationExternalIDPrefix))
			}
		}
		if err := validateMessagePayloadFields(MessageCreateInput{
			SourceID:    sourceKey,
			ExternalID:  entry.Emit.ExternalID,
			Kind:        entry.Emit.Kind,
			Title:       entry.Emit.Title,
			Content:     entry.Emit.Content,
			ContentType: entry.Emit.ContentType,
			OccurredAt:  entry.Emit.OccurredAt,
			OriginalURL: entry.Emit.OriginalURL,
			Metadata:    entry.Emit.Metadata,
		}); err != nil {
			return err
		}
	}
	return nil
}

func ValidateEntityObserveInput(in EntityObserveInput) error {
	if err := requireNonEmptyString("source_key", in.SourceKey); err != nil {
		return err
	}
	if err := ValidateEntityKey(in.EntityKey); err != nil {
		return err
	}
	if in.Emit != nil {
		if !in.Emit.Change.IsValid() {
			return InvalidArgument(`change must be one of "created", "terminal", "revive", "lifecycle_other", or "update"`)
		}
		if err := ValidateMessageCreateInput(MessageCreateInput{
			SourceID:    in.SourceKey,
			ExternalID:  in.Emit.ExternalID,
			Kind:        in.Emit.Kind,
			Title:       in.Emit.Title,
			Content:     in.Emit.Content,
			ContentType: in.Emit.ContentType,
			OccurredAt:  in.Emit.OccurredAt,
			OriginalURL: in.Emit.OriginalURL,
			Metadata:    in.Emit.Metadata,
		}); err != nil {
			return err
		}
	}
	return nil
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
		AfterSeq:         in.AfterSeq,
		Limit:            limit,
		ExcludeSourceIDs: normalizeExcludedSourceKeys(in.ExcludeSourceIDs),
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

type ValidatedTargetConfigCreateInput struct {
	TargetID            string
	PluginInstanceID    string
	DestinationMetaJSON json.RawMessage
	Idempotency         TargetIdempotency
	MaxAttempts         int
}

func ValidateTargetConfigCreateInput(in TargetConfigCreateInput) (ValidatedTargetConfigCreateInput, error) {
	if err := requireNonEmptyString("target_id", in.TargetID); err != nil {
		return ValidatedTargetConfigCreateInput{}, err
	}
	if err := requireNonEmptyString("plugin_instance_id", in.PluginInstanceID); err != nil {
		return ValidatedTargetConfigCreateInput{}, err
	}
	if !in.Idempotency.IsValid() {
		return ValidatedTargetConfigCreateInput{}, InvalidArgument(`idempotency must be "delivery_id" or "unknown"`)
	}
	if in.MaxAttempts < 0 {
		return ValidatedTargetConfigCreateInput{}, InvalidArgument("max_attempts must be a positive integer (>= 1)")
	}

	var maxAttempts int
	if in.Idempotency == TargetIdempotencyUnknown {
		if in.MaxAttempts > 1 {
			return ValidatedTargetConfigCreateInput{}, InvalidArgument(`target with idempotency "unknown" only allows max_attempts to be omitted or 1`)
		}
		maxAttempts = 1
	} else {
		if in.MaxAttempts == 0 {
			maxAttempts = DefaultMaxAttempts
		} else {
			maxAttempts = in.MaxAttempts
		}
	}

	destMeta := json.RawMessage(`{}`)
	if len(in.DestinationMetaJSON) > 0 {
		if err := ValidateJSONObject(in.DestinationMetaJSON); err != nil {
			return ValidatedTargetConfigCreateInput{}, InvalidArgument("destination_meta_json must be a JSON object")
		}
		destMeta = append(json.RawMessage(nil), in.DestinationMetaJSON...)
	}

	return ValidatedTargetConfigCreateInput{
		TargetID:            in.TargetID,
		PluginInstanceID:    in.PluginInstanceID,
		DestinationMetaJSON: destMeta,
		Idempotency:         in.Idempotency,
		MaxAttempts:         maxAttempts,
	}, nil
}

func ValidateTargetConfigUpdateInput(in TargetConfigUpdateInput) error {
	if err := requireNonEmptyString("target_id", in.TargetID); err != nil {
		return err
	}
	if in.InstanceID != "" {
		if err := requireNonEmptyString("instance_id", in.InstanceID); err != nil {
			return err
		}
	}
	if in.ExpectedRevision <= 0 {
		return InvalidArgument("expected_revision must be a positive integer (>= 1)")
	}
	if in.NewRevision != nil && *in.NewRevision <= 0 {
		return InvalidArgument("new_revision must be a positive integer (>= 1)")
	}
	if in.PluginInstanceID != nil {
		if err := requireNonEmptyString("plugin_instance_id", *in.PluginInstanceID); err != nil {
			return err
		}
	}
	if len(in.DestinationMetaJSON) > 0 {
		if err := ValidateJSONObject(in.DestinationMetaJSON); err != nil {
			return InvalidArgument("destination_meta_json must be a JSON object")
		}
	}
	if in.Idempotency != nil && !in.Idempotency.IsValid() {
		return InvalidArgument(`idempotency must be "delivery_id" or "unknown"`)
	}
	if in.MaxAttempts != nil && *in.MaxAttempts < 1 {
		return InvalidArgument("max_attempts must be a positive integer (>= 1)")
	}
	return nil
}

func ValidatePendingDispatchCreateInput(in PendingDispatchCreateInput) error {
	if err := requireNonEmptyString("request_id", in.RequestID); err != nil {
		return err
	}
	if err := requireNonEmptyString("message_id", in.MessageID); err != nil {
		return err
	}
	if err := requireNonEmptyString("target_id", in.TargetID); err != nil {
		return err
	}
	if in.TargetInstanceID != "" {
		if err := requireNonEmptyString("target_instance_id", in.TargetInstanceID); err != nil {
			return err
		}
	}
	return nil
}

func ValidatePendingDispatchListInput(in PendingDispatchListInput) error {
	if in.MessageID != nil {
		if err := requireNonEmptyString("message_id", *in.MessageID); err != nil {
			return err
		}
	}
	if in.TargetID != nil {
		if err := requireNonEmptyString("target_id", *in.TargetID); err != nil {
			return err
		}
	}
	if in.Status != nil && !in.Status.IsValid() {
		return InvalidArgument(`status must be "pending"`)
	}
	return nil
}

func ValidateDeliveryCreateInput(in DeliveryCreateInput) error {
	if err := requireNonEmptyString("message_id", in.MessageID); err != nil {
		return err
	}
	if err := requireNonEmptyString("target_id", in.TargetID); err != nil {
		return err
	}
	if err := requireNonEmptyString("request_id", in.RequestID); err != nil {
		return err
	}
	if in.ExpectedConfigRevision < 0 {
		return InvalidArgument("expected_config_revision must be non-negative")
	}
	return nil
}

func ValidateDeliveryCreateReplacingPendingDispatchInput(in DeliveryCreateReplacingPendingDispatchInput) error {
	if err := requireNonEmptyString("old_request_id", in.OldRequestID); err != nil {
		return err
	}
	if err := requireNonEmptyString("new_request_id", in.NewRequestID); err != nil {
		return err
	}
	if in.OldRequestID == in.NewRequestID {
		return InvalidArgument("new_request_id must differ from old_request_id")
	}
	if err := requireNonEmptyString("message_id", in.MessageID); err != nil {
		return err
	}
	if err := requireNonEmptyString("target_id", in.TargetID); err != nil {
		return err
	}
	if err := requireNonEmptyString("expected_target_instance", in.ExpectedTargetInstance); err != nil {
		return err
	}
	return nil
}

type ValidatedDeliveryListInput struct {
	MessageID   *string
	TargetID    *string
	Status      *DeliveryStatus
	FinalizedBy *FinalizedBy
	Limit       int
	Cursor      *KeysetCursor
	CursorTSUTC string
}

func ValidateDeliveryListInput(in DeliveryListInput) (ValidatedDeliveryListInput, error) {
	limit, err := validateLimit(in.Limit, DefaultDeliveryListLimit)
	if err != nil {
		return ValidatedDeliveryListInput{}, err
	}
	out := ValidatedDeliveryListInput{
		Limit: limit,
	}
	if in.MessageID != nil {
		if err := requireNonEmptyString("message_id", *in.MessageID); err != nil {
			return ValidatedDeliveryListInput{}, err
		}
		out.MessageID = clonePtr(in.MessageID)
	}
	if in.TargetID != nil {
		if err := requireNonEmptyString("target_id", *in.TargetID); err != nil {
			return ValidatedDeliveryListInput{}, err
		}
		out.TargetID = clonePtr(in.TargetID)
	}
	if in.Status != nil {
		if !in.Status.IsValid() {
			return ValidatedDeliveryListInput{}, InvalidArgument(`status must be "pending", "claimed", "delivered", "failed", or "unknown"`)
		}
		out.Status = clonePtr(in.Status)
	}
	if in.FinalizedBy != nil {
		if !in.FinalizedBy.IsValid() {
			return ValidatedDeliveryListInput{}, InvalidArgument(`finalized_by must be "sender", "lease_expired", or "system"`)
		}
		out.FinalizedBy = clonePtr(in.FinalizedBy)
	}
	if in.Cursor != nil {
		cursor, err := DecodeKeysetCursor(CursorKindDelivery, *in.Cursor)
		if err != nil {
			return ValidatedDeliveryListInput{}, err
		}
		cursorTSUTC, err := FormatUpperBoundUTC(cursor.TS)
		if err != nil {
			return ValidatedDeliveryListInput{}, InvalidArgument("cursor is malformed")
		}
		out.Cursor = &cursor
		out.CursorTSUTC = cursorTSUTC
	}
	return out, nil
}

func ValidateDeliveryClaimInput(in DeliveryClaimInput) error {
	if err := requireNonEmptyString("target_id", in.TargetID); err != nil {
		return err
	}
	if in.LeaseTTL < 0 || (in.LeaseTTL > 0 && in.LeaseTTL < time.Millisecond) {
		return InvalidArgument("lease_ttl must be 0 (default) or at least 1ms")
	}
	return nil
}

func ValidateDeliveryAbandonInput(in DeliveryAbandonInput) error {
	if err := requireNonEmptyString("delivery_id", in.DeliveryID); err != nil {
		return err
	}
	if err := requireNonEmptyString("claim_id", in.ClaimID); err != nil {
		return err
	}
	if len(in.ErrorJSON) > 0 {
		if err := ValidateDeliveryErrorJSON(in.ErrorJSON); err != nil {
			return err
		}
	}
	return nil
}

func ValidateDeliveryReportInput(in DeliveryReportInput) error {
	if err := requireNonEmptyString("delivery_id", in.DeliveryID); err != nil {
		return err
	}
	if err := requireNonEmptyString("claim_id", in.ClaimID); err != nil {
		return err
	}

	hasReceipt := len(in.ReceiptJSON) > 0
	hasError := len(in.ErrorJSON) > 0

	switch in.Outcome {
	case DeliveryStatusDelivered:
		if !hasReceipt {
			return InvalidArgument(`outcome "delivered" requires a non-empty JSON object receipt`)
		}
		if err := ValidateNonEmptyJSONObject(in.ReceiptJSON); err != nil {
			return InvalidArgument(`outcome "delivered" requires a non-empty JSON object receipt`)
		}
		if hasError {
			return InvalidArgument(`outcome "delivered" must not include error`)
		}
		return nil
	case DeliveryStatusFailed:
		if !hasError {
			return InvalidArgument(`outcome "failed" requires error`)
		}
		if err := ValidateDeliveryErrorJSON(in.ErrorJSON); err != nil {
			return err
		}
		if hasReceipt {
			return InvalidArgument(`outcome "failed" must not include receipt`)
		}
		return nil
	case DeliveryStatusUnknown:
		if hasReceipt {
			return InvalidArgument(`outcome "unknown" must not include receipt`)
		}
		if hasError {
			if err := ValidateDeliveryErrorJSON(in.ErrorJSON); err != nil {
				return err
			}
		}
		return nil
	default:
		return InvalidArgument(`outcome must be one of "delivered", "failed", or "unknown"`)
	}
}

func normalizeExcludedSourceKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, raw := range keys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}
