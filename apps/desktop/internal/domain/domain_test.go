package domain_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func TestTimestampFormattingAndRFC3339Bounds(t *testing.T) {
	ts := time.Date(2026, 3, 14, 9, 26, 53, 50_999_999, time.FixedZone("CST", 8*3600))
	formatted := domain.FormatUTC(ts)
	if formatted != "2026-03-14T01:26:53.050Z" {
		t.Fatalf("FormatUTC = %q, want 2026-03-14T01:26:53.050Z", formatted)
	}

	parsedUTC, err := domain.ParseUTC(formatted)
	if err != nil {
		t.Fatalf("ParseUTC failed: %v", err)
	}
	if domain.FormatUTC(parsedUTC) != formatted {
		t.Fatalf("ParseUTC round-trip = %q, want %q", domain.FormatUTC(parsedUTC), formatted)
	}
	if _, err := domain.ParseUTC("2026-03-14T01:26:53Z"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for non-3-digit UTC timestamp, got %v", err)
	}

	// Sub-millisecond lower bound rounds up; exact millisecond does not.
	lowerExact, err := domain.FormatLowerBoundUTC("2026-03-14t09:26:53.123000+08:00")
	if err != nil {
		t.Fatalf("FormatLowerBoundUTC exact failed: %v", err)
	}
	if lowerExact != "2026-03-14T01:26:53.123Z" {
		t.Fatalf("lowerExact = %q, want 2026-03-14T01:26:53.123Z", lowerExact)
	}

	lowerSubMs, err := domain.FormatLowerBoundUTC("2026-03-14T01:26:53.1230000001z")
	if err != nil {
		t.Fatalf("FormatLowerBoundUTC sub-ms failed: %v", err)
	}
	if lowerSubMs != "2026-03-14T01:26:53.124Z" {
		t.Fatalf("lowerSubMs = %q, want 2026-03-14T01:26:53.124Z", lowerSubMs)
	}

	upperSubMs, err := domain.FormatUpperBoundUTC("2026-03-14T01:26:53.123999Z")
	if err != nil {
		t.Fatalf("FormatUpperBoundUTC sub-ms failed: %v", err)
	}
	if upperSubMs != "2026-03-14T01:26:53.123Z" {
		t.Fatalf("upperSubMs = %q, want 2026-03-14T01:26:53.123Z", upperSubMs)
	}

	cmp, err := domain.CompareRFC3339("2026-03-14T01:26:53.1234Z", "2026-03-14T01:26:53.12305Z")
	if err != nil {
		t.Fatalf("CompareRFC3339 failed: %v", err)
	}
	if cmp <= 0 {
		t.Fatalf("CompareRFC3339 = %d, want > 0", cmp)
	}

	invalidTimestamps := []string{
		"2026-02-29T00:00:00Z",      // non-leap year
		"2026-04-31T00:00:00Z",      // invalid day
		"2026-03-14T01:26:53",       // missing timezone
		"2026-03-14 01:26:53Z",      // space separator
		"9999-12-31T23:00:00-02:00", // UTC conversion overflows to year 10000
		"0000-01-01T00:00:00+02:00", // UTC conversion underflows to year -1
	}
	for _, raw := range invalidTimestamps {
		if domain.IsValidRFC3339(raw) {
			t.Fatalf("expected %q to be invalid RFC 3339", raw)
		}
	}

	// R7: sub-millisecond lower-bound carry to year 10000 must be rejected, while exact
	// representable bounds within 0000..9999 succeed.
	if _, err := domain.FormatLowerBoundUTC("9999-12-31T23:59:59.9991Z"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for lower-bound year carry to 10000, got %v", err)
	}
	minBound, err := domain.FormatLowerBoundUTC("0000-01-01T00:00:00.000Z")
	if err != nil || minBound != "0000-01-01T00:00:00.000Z" {
		t.Fatalf("FormatLowerBoundUTC min bound = (%q, %v), want 0000-01-01T00:00:00.000Z", minBound, err)
	}
	maxBound, err := domain.FormatLowerBoundUTC("9999-12-31T23:59:59.999Z")
	if err != nil || maxBound != "9999-12-31T23:59:59.999Z" {
		t.Fatalf("FormatLowerBoundUTC max bound = (%q, %v), want 9999-12-31T23:59:59.999Z", maxBound, err)
	}
	normOccurred, err := domain.NormalizeRFC3339UTC("2026-03-14T09:26:53.123999+08:00")
	if err != nil || normOccurred != "2026-03-14T01:26:53.123Z" {
		t.Fatalf("NormalizeRFC3339UTC = (%q, %v), want 2026-03-14T01:26:53.123Z", normOccurred, err)
	}
}

func TestKeysetCursorRoundTripAndRejection(t *testing.T) {
	encoded := domain.EncodeKeysetCursor(domain.CursorKindMessage, "2026-03-14T01:26:53.000Z", "msg-42")
	decoded, err := domain.DecodeKeysetCursor(domain.CursorKindMessage, encoded)
	if err != nil {
		t.Fatalf("DecodeKeysetCursor failed: %v", err)
	}
	if decoded.TS != "2026-03-14T01:26:53.000Z" || decoded.ID != "msg-42" {
		t.Fatalf("decoded cursor = %+v, want {TS:2026-03-14T01:26:53.000Z ID:msg-42}", decoded)
	}

	if _, err := domain.DecodeKeysetCursor(domain.CursorKindDelivery, encoded); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for mismatched cursor kind, got %v", err)
	}

	badCursors := []string{
		"",
		"   ",
		"not-base64!!!",
		encoded + "===",
		"eyJrIjoibWVzc2FnZSIsInRzIjoiMjAyNi0wMy0xNFQwMToyNjo1My4wMDBaIn0", // missing id
	}
	for _, raw := range badCursors {
		if _, err := domain.DecodeKeysetCursor(domain.CursorKindMessage, raw); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("expected invalid_argument for cursor %q, got %v", raw, err)
		}
	}
}

func TestCanonicalJSONEqual(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{
			name: "big integers above 2^53 are distinct",
			a:    `{"id": 9007199254740992}`,
			b:    `{"id": 9007199254740993}`,
			want: false,
		},
		{
			name: "big integer equals decimal form",
			a:    `{"id": 9007199254740992}`,
			b:    `{"id": 9007199254740992.00}`,
			want: true,
		},
		{
			name: "equivalent numbers and zero sign",
			a:    `{"a": 1, "b": -0.0, "c": 1e1000000000}`,
			b:    `{"c": 10e999999999, "b": 0, "a": 10e-1}`,
			want: true,
		},
		{
			name: "object key order ignored",
			a:    `{"x": 1, "y": {"b": true, "a": "ok"}}`,
			b:    `{"y": {"a": "ok", "b": true}, "x": 1}`,
			want: true,
		},
		{
			name: "array order preserved",
			a:    `[1, 2]`,
			b:    `[2, 1]`,
			want: false,
		},
		{
			name: "missing key differs from explicit null",
			a:    `{"a": 1}`,
			b:    `{"a": 1, "b": null}`,
			want: false,
		},
		{
			name: "number differs from string",
			a:    `{"a": 1}`,
			b:    `{"a": "1"}`,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := domain.CanonicalJSONEqual([]byte(tc.a), []byte(tc.b))
			if err != nil {
				t.Fatalf("CanonicalJSONEqual returned unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("CanonicalJSONEqual(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}

	if _, err := domain.CanonicalJSONEqual([]byte(`{"a":1}{"b":2}`), []byte(`{"a":1}`)); err == nil {
		t.Fatalf("expected error on trailing JSON token")
	}
}

func TestFieldPatchJSONAndValidation(t *testing.T) {
	var omitted domain.MessageTriageInput
	if err := json.Unmarshal([]byte(`{"message_id":"m1","triage_status":"triaged","actor":"human","expected_revision":0}`), &omitted); err != nil {
		t.Fatalf("unmarshal omitted patch failed: %v", err)
	}
	if !omitted.Summary.IsPreserve() || !omitted.Labels.IsPreserve() {
		t.Fatalf("expected omitted summary/labels to be Preserve, got summary=%v labels=%v", omitted.Summary.Op, omitted.Labels.Op)
	}

	var cleared domain.MessageTriageInput
	if err := json.Unmarshal([]byte(`{"message_id":"m1","triage_status":"triaged","actor":"human","expected_revision":0,"summary":null,"labels":null}`), &cleared); err != nil {
		t.Fatalf("unmarshal clear patch failed: %v", err)
	}
	if !cleared.Summary.IsClear() || !cleared.Labels.IsClear() {
		t.Fatalf("expected null summary/labels to be Clear, got summary=%v labels=%v", cleared.Summary.Op, cleared.Labels.Op)
	}

	var set domain.MessageTriageInput
	if err := json.Unmarshal([]byte(`{"message_id":"m1","triage_status":"triaged","actor":"human","expected_revision":0,"summary":"keep","labels":[" a,b ","甲，乙","line1\nline2"," a,b "]}`), &set); err != nil {
		t.Fatalf("unmarshal set patch failed: %v", err)
	}
	validated, err := domain.ValidateMessageTriageInput(set)
	if err != nil {
		t.Fatalf("ValidateMessageTriageInput failed: %v", err)
	}
	if !validated.Labels.IsSet() || len(validated.Labels.Value) != 3 {
		t.Fatalf("expected 3 deduplicated lossless labels, got %+v", validated.Labels)
	}
	if validated.Labels.Value[0] != " a,b " || validated.Labels.Value[1] != "甲，乙" || validated.Labels.Value[2] != "line1\nline2" {
		t.Fatalf("labels mutated: %#v", validated.Labels.Value)
	}

	// R4: both empty string "" and whitespace-only summary must be rejected; only Clear/null clears.
	for _, badSummary := range []string{"", "   "} {
		badInput := domain.MessageTriageInput{
			MessageID:        "m1",
			TriageStatus:     domain.TriageStatusTriaged,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			Summary:          domain.Set(badSummary),
		}
		if _, err := domain.ValidateMessageTriageInput(badInput); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("expected invalid_argument for summary %q, got %v", badSummary, err)
		}
	}

	// R6: Clone must preserve non-nil empty labels slice so JSON encodes [] rather than null.
	for _, initial := range [][]string{{}, nil} {
		cloned := (domain.Message{ID: "m1", Labels: initial}).Clone()
		if cloned.Labels == nil {
			t.Fatalf("Clone() returned nil Labels for input %#v", initial)
		}
		raw, err := json.Marshal(cloned)
		if err != nil {
			t.Fatalf("marshal cloned message: %v", err)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal cloned message JSON: %v", err)
		}
		if string(obj["labels"]) != "[]" {
			t.Fatalf("cloned message labels JSON = %s, want []", string(obj["labels"]))
		}
	}
}

func TestDeepJSONEqualAndAffectedResourceURIs(t *testing.T) {
	eq, err := domain.DeepJSONEqual([]byte(`{"id":9007199254740992,"a":1}`), []byte(`{"a":1,"id":9007199254740992}`))
	if err != nil || !eq {
		t.Fatalf("DeepJSONEqual equivalent big int = (%v, %v), want (true, nil)", eq, err)
	}
	eq, err = domain.DeepJSONEqual([]byte(`{"id":9007199254740992}`), []byte(`{"id":9007199254740993}`))
	if err != nil || eq {
		t.Fatalf("DeepJSONEqual distinct big ints = (%v, %v), want (false, nil)", eq, err)
	}

	if uris := domain.AffectedResourceURIs(nil); len(uris) != 0 {
		t.Fatalf("AffectedResourceURIs(nil) = %v, want empty", uris)
	}

	tgtA := "webhook/a"
	tgtB := "webhook-b"
	uris := domain.AffectedResourceURIs([]domain.DomainEvent{
		{Type: domain.EventMessageReceived},
		{Type: domain.EventMessageTriaged},
		{Type: domain.EventDeliveryPending, TargetID: &tgtA},
		{Type: domain.EventDeliveryPending, TargetID: &tgtA},
		{Type: domain.EventDeliveryClaimed, TargetID: &tgtB},
		{Type: domain.EventDeliveryPending, TargetID: &tgtB},
	})
	want := []string{
		domain.ResourceURIEvents,
		domain.ResourceURIInbox,
		"postperch://targets/webhook%2Fa/pending",
		"postperch://targets/webhook-b/pending",
	}
	if len(uris) != len(want) {
		t.Fatalf("AffectedResourceURIs = %v, want %v", uris, want)
	}
	for i := range want {
		if uris[i] != want[i] {
			t.Fatalf("AffectedResourceURIs[%d] = %q, want %q", i, uris[i], want[i])
		}
	}

	inboxSet := make(map[domain.EventType]bool)
	for _, et := range domain.InboxEventTypes() {
		if !domain.IsInboxEvent(et) {
			t.Fatalf("InboxEventTypes() contains non-inbox event type %q", et)
		}
		inboxSet[et] = true
	}
	allValid := []domain.EventType{
		domain.EventMessageReceived,
		domain.EventMessageReadChanged,
		domain.EventMessageTriaged,
		domain.EventEntityObserved,
		domain.EventEntityTriaged,
		domain.EventEntityResurfaced,
		domain.EventEntityReadChanged,
		domain.EventDeliveryPending,
		domain.EventDeliveryClaimed,
		domain.EventDeliveryDelivered,
		domain.EventDeliveryFailed,
		domain.EventDeliveryUnknown,
	}
	for _, et := range allValid {
		if domain.IsInboxEvent(et) != inboxSet[et] {
			t.Fatalf("InboxEventTypes() mismatch for %q: IsInboxEvent=%v inSet=%v", et, domain.IsInboxEvent(et), inboxSet[et])
		}
	}
}

func TestEvaluateRetryEligibilityMatrix(t *testing.T) {
	nowISO := "2026-04-01T12:00:00.000Z"
	activeTarget := &domain.TargetConfig{
		InstanceID:     "inst-1",
		TargetID:       "tgt-1",
		Idempotency:    domain.TargetIdempotencyDeliveryID,
		MaxAttempts:    3,
		ConfigRevision: 2,
	}
	changedTarget := &domain.TargetConfig{
		InstanceID:     "inst-1",
		TargetID:       "tgt-1",
		Idempotency:    domain.TargetIdempotencyDeliveryID,
		MaxAttempts:    3,
		ConfigRevision: 3,
	}
	deletedTarget := &domain.TargetConfig{
		InstanceID:     "inst-1",
		TargetID:       "tgt-1",
		Idempotency:    domain.TargetIdempotencyDeliveryID,
		MaxAttempts:    3,
		ConfigRevision: 2,
		DeletedAt:      domain.Ptr("2026-04-01T11:59:00.000Z"),
	}

	baseDelivery := domain.Delivery{
		ID:                "del-1",
		MessageID:         "msg-1",
		TargetID:          "tgt-1",
		TargetInstanceID:  "inst-1",
		ConfigRevision:    2,
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		RequestID:         "req-1",
		Status:            domain.DeliveryStatusClaimed,
		AttemptCount:      1,
		MaxAttempts:       3,
		ClaimID:           domain.Ptr("claim-1"),
		LeaseExpiresAt:    domain.Ptr("2026-04-01T11:55:00.000Z"),
	}

	t.Run("config mismatch + !send_attempted -> failed", func(t *testing.T) {
		for _, target := range []*domain.TargetConfig{changedTarget, deletedTarget, nil} {
			s, err := domain.EvaluateRetryEligibility(baseDelivery, target, domain.RetryTriggerPreSendConfigMismatch, nil, nowISO)
			if err != nil {
				t.Fatalf("EvaluateRetryEligibility failed: %v", err)
			}
			if s.Delivery.Status != domain.DeliveryStatusFailed {
				t.Fatalf("status = %q, want failed", s.Delivery.Status)
			}
		}
	})

	t.Run("config mismatch + send_attempted -> unknown", func(t *testing.T) {
		attempted := baseDelivery.Clone()
		attempted.SendAttempted = true
		for _, target := range []*domain.TargetConfig{changedTarget, deletedTarget, nil} {
			s, err := domain.EvaluateRetryEligibility(attempted, target, domain.RetryTriggerLeaseExpired, nil, nowISO)
			if err != nil {
				t.Fatalf("EvaluateRetryEligibility failed: %v", err)
			}
			if s.Delivery.Status != domain.DeliveryStatusUnknown {
				t.Fatalf("status = %q, want unknown", s.Delivery.Status)
			}
			if !s.Delivery.SendAttempted {
				t.Fatalf("send_attempted regressed to false")
			}
		}
	})

	t.Run("matching config + delivery_id + attempts remaining -> pending preserving send_attempted", func(t *testing.T) {
		attempted := baseDelivery.Clone()
		attempted.SendAttempted = true
		s, err := domain.EvaluateRetryEligibility(attempted, activeTarget, domain.RetryTriggerLeaseExpired, nil, nowISO)
		if err != nil {
			t.Fatalf("EvaluateRetryEligibility failed: %v", err)
		}
		if s.Delivery.Status != domain.DeliveryStatusPending || s.PendingReason != domain.PendingReasonLeaseExpired {
			t.Fatalf("unexpected settlement: %+v", s)
		}
		if !s.Delivery.SendAttempted {
			t.Fatalf("send_attempted must remain true across retry")
		}
		if s.Delivery.ClaimID != nil || s.Delivery.LeaseExpiresAt != nil {
			t.Fatalf("pending settlement must clear claim_id and lease_expires_at: %+v", s.Delivery)
		}
	})

	t.Run("matching config + delivery_id + max_attempts reached -> unknown", func(t *testing.T) {
		exhausted := baseDelivery.Clone()
		exhausted.AttemptCount = 3
		s, err := domain.EvaluateRetryEligibility(exhausted, activeTarget, domain.RetryTriggerLeaseExpired, nil, nowISO)
		if err != nil {
			t.Fatalf("EvaluateRetryEligibility failed: %v", err)
		}
		if s.Delivery.Status != domain.DeliveryStatusUnknown || s.Delivery.FinalizedBy == nil || *s.Delivery.FinalizedBy != domain.FinalizedByLeaseExpired {
			t.Fatalf("unexpected exhausted settlement: %+v", s.Delivery)
		}
	})

	t.Run("matching config + unknown idempotency -> unknown", func(t *testing.T) {
		nonIdem := baseDelivery.Clone()
		nonIdem.TargetIdempotency = domain.TargetIdempotencyUnknown
		nonIdem.MaxAttempts = 1
		s, err := domain.EvaluateRetryEligibility(nonIdem, activeTarget, domain.RetryTriggerLeaseExpired, nil, nowISO)
		if err != nil {
			t.Fatalf("EvaluateRetryEligibility failed: %v", err)
		}
		if s.Delivery.Status != domain.DeliveryStatusUnknown || s.Delivery.FinalizedBy == nil || *s.Delivery.FinalizedBy != domain.FinalizedByLeaseExpired {
			t.Fatalf("unexpected non-idempotent settlement: %+v", s.Delivery)
		}
	})
}

func TestValidateEntityListInputKind(t *testing.T) {
	t.Parallel()

	// Valid kinds: omitted, typical plugin kind, exact 128 runes (including multi-byte UTF-8).
	if v, err := domain.ValidateEntityListInput(domain.EntityListInput{}); err != nil || v.Kind != nil {
		t.Fatalf("omitted kind = (%+v, %v), want nil kind and nil err", v.Kind, err)
	}
	validKind := "github.pull_request"
	v, err := domain.ValidateEntityListInput(domain.EntityListInput{Kind: &validKind})
	if err != nil || v.Kind == nil || *v.Kind != validKind {
		t.Fatalf("valid kind = (%+v, %v), want %q", v.Kind, err, validKind)
	}
	// F1: surrounding ASCII spaces are trimmed to match normalized kind values.
	paddedKind := " article "
	vp, err := domain.ValidateEntityListInput(domain.EntityListInput{Kind: &paddedKind})
	if err != nil || vp.Kind == nil || *vp.Kind != "article" {
		t.Fatalf("padded kind = (%+v, %v), want %q", vp.Kind, err, "article")
	}
	if trimmed, err := domain.ValidateEntityKind("  github.issue  "); err != nil || trimmed != "github.issue" {
		t.Fatalf("ValidateEntityKind padded = (%q, %v), want %q", trimmed, err, "github.issue")
	}
	maxLenKind := strings.Repeat("a", domain.MaxEntityKindRunes)
	if _, err := domain.ValidateEntityListInput(domain.EntityListInput{Kind: &maxLenKind}); err != nil {
		t.Fatalf("exact max length kind failed: %v", err)
	}
	maxRuneKind := strings.Repeat("类", domain.MaxEntityKindRunes)
	if _, err := domain.ValidateEntityListInput(domain.EntityListInput{Kind: &maxRuneKind}); err != nil {
		t.Fatalf("exact max rune kind failed: %v", err)
	}

	// Invalid kinds: empty, whitespace-only, NUL, ASCII control chars, >128 runes.
	invalidCases := []struct {
		name string
		kind string
	}{
		{name: "empty", kind: ""},
		{name: "spaces_only", kind: "   "},
		{name: "tabs_newlines_only", kind: "\t\n\r"},
		{name: "contains_nul", kind: "github\x00issue"},
		{name: "contains_newline", kind: "github.issue\n"},
		{name: "contains_tab", kind: "github\tissue"},
		{name: "contains_esc", kind: "github\x1bissue"},
		{name: "contains_del", kind: "github\x7fissue"},
		{name: "exceeds_max_ascii", kind: strings.Repeat("k", domain.MaxEntityKindRunes+1)},
		{name: "exceeds_max_runes", kind: strings.Repeat("类", domain.MaxEntityKindRunes+1)},
	}
	for _, tc := range invalidCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k := tc.kind
			if _, err := domain.ValidateEntityListInput(domain.EntityListInput{Kind: &k}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
				t.Fatalf("ValidateEntityListInput(kind=%q) err = %v, want invalid_argument", tc.kind, err)
			}
		})
	}
}
