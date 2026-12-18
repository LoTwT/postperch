package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func seedKindFilterTestSource(t *testing.T, st *SQLiteStore, sourceKey, pluginID, displayName string) {
	t.Helper()
	if _, err := st.PluginInstanceCreate(context.Background(), domain.PluginInstance{
		InstanceID:           sourceKey,
		PluginID:             pluginID,
		Kind:                 domain.PluginKindSource,
		DisplayName:          displayName,
		ArtifactPath:         "/p/" + sourceKey + ".ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"` + pluginID + `","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(%s): %v", sourceKey, err)
	}
}

func TestEntityListKindFilterOrthogonalAndPagination(t *testing.T) {
	st := openTestStore(t, Options{})
	ctx := context.Background()
	seedKindFilterTestSource(t, st, "src-gh", "postperch.github-source", "GitHub Source")
	seedKindFilterTestSource(t, st, "src-rss", "postperch.rss-source", "RSS Source")

	seed := []struct {
		source string
		key    string
		kind   string
		title  string
		read   bool
		triage domain.TriageStatus
		actor  domain.TriageActor
		labels []string
	}{
		{source: "src-gh", key: "gh:i1", kind: "github.issue", title: "Proxy issue one", read: false, triage: domain.TriageStatusUntriaged, labels: []string{"net"}},
		{source: "src-gh", key: "gh:p1", kind: "github.pull_request", title: "Proxy PR one", read: false, triage: domain.TriageStatusUntriaged, labels: []string{"net"}},
		{source: "src-gh", key: "gh:p2", kind: "github.pull_request", title: "Proxy PR two", read: true, triage: domain.TriageStatusUntriaged, labels: []string{"net"}},
		{source: "src-gh", key: "gh:p3", kind: "github.pull_request", title: "Proxy PR three", read: false, triage: domain.TriageStatusTriaged, actor: domain.TriageActorAgent, labels: []string{"net"}},
		{source: "src-gh", key: "gh:p4", kind: "github.pull_request", title: "Proxy PR four", read: false, triage: domain.TriageStatusUntriaged, labels: []string{"net"}},
		{source: "src-gh", key: "gh:r1", kind: "github.release", title: "Proxy Release v1", read: false, triage: domain.TriageStatusUntriaged, labels: []string{"net"}},
		{source: "src-rss", key: "rss:1", kind: "rss.item", title: "Proxy RSS item", read: false, triage: domain.TriageStatusUntriaged, labels: []string{"net"}},
	}

	for i, s := range seed {
		out, err := st.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     s.source,
			EntityKey:     s.key,
			ObservedState: "open",
			ObservedHash:  fmt.Sprintf("h-%d", i),
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("ext-%d", i),
				Change:      domain.ObservationChangeCreated,
				Kind:        s.kind,
				Title:       s.title,
				Content:     "content for " + s.title,
				ContentType: domain.ContentTypePlain,
			},
		})
		if err != nil {
			t.Fatalf("EntityObserve(%s): %v", s.key, err)
		}
		if s.read {
			if _, err := st.EntitySetRead(ctx, domain.EntitySetReadInput{EntityID: out.Entity.ID, Read: true}); err != nil {
				t.Fatalf("EntitySetRead(%s): %v", s.key, err)
			}
		}
		if len(s.labels) > 0 || s.triage != domain.TriageStatusUntriaged {
			actor := s.actor
			if actor == "" {
				actor = domain.TriageActorHuman
			}
			if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
				EntityID:         out.Entity.ID,
				TriageStatus:     s.triage,
				Actor:            actor,
				ExpectedRevision: out.Entity.TriageRevision,
				Labels:           domain.Set(s.labels),
			}); err != nil {
				t.Fatalf("EntityTriage(%s): %v", s.key, err)
			}
		}
	}

	// 1. Orthogonal combination: SourceKey + Kind + ReadStatus + TriageStatus + Label + Query + Cursor pagination.
	p1, err := st.EntityList(ctx, domain.EntityListInput{
		SourceKey:    domain.Ptr("src-gh"),
		Kind:         domain.Ptr("github.pull_request"),
		ReadStatus:   domain.Ptr(domain.ReadStatusUnread),
		TriageStatus: domain.Ptr(domain.TriageStatusUntriaged),
		Label:        domain.Ptr("net"),
		Query:        "Proxy",
		Limit:        domain.Ptr(1),
	})
	if err != nil {
		t.Fatalf("EntityList p1: %v", err)
	}
	if len(p1.Entities) != 1 || p1.Entities[0].HeadKind != "github.pull_request" || p1.NextCursor == nil {
		t.Fatalf("unexpected p1: %+v", p1)
	}

	p2, err := st.EntityList(ctx, domain.EntityListInput{
		SourceKey:    domain.Ptr("src-gh"),
		Kind:         domain.Ptr("github.pull_request"),
		ReadStatus:   domain.Ptr(domain.ReadStatusUnread),
		TriageStatus: domain.Ptr(domain.TriageStatusUntriaged),
		Label:        domain.Ptr("net"),
		Query:        "Proxy",
		Limit:        domain.Ptr(1),
		Cursor:       p1.NextCursor,
	})
	if err != nil {
		t.Fatalf("EntityList p2: %v", err)
	}
	if len(p2.Entities) != 1 || p2.Entities[0].HeadKind != "github.pull_request" || p2.Entities[0].ID == p1.Entities[0].ID || p2.NextCursor != nil {
		t.Fatalf("unexpected p2: %+v", p2)
	}
	gotKeys := []string{p1.Entities[0].EntityKey, p2.Entities[0].EntityKey}
	slices.Sort(gotKeys)
	if !slices.Equal(gotKeys, []string{"gh:p1", "gh:p4"}) {
		t.Fatalf("paginated entity keys = %v, want [gh:p1 gh:p4]", gotKeys)
	}

	// 2. Orthogonal combination with TriagedBy, plus F1 trimmed kind matching (" github.pull_request ").
	agentPRs, err := st.EntityList(ctx, domain.EntityListInput{
		SourceKey:    domain.Ptr("src-gh"),
		Kind:         domain.Ptr(" github.pull_request "),
		TriageStatus: domain.Ptr(domain.TriageStatusTriaged),
		TriagedBy:    domain.Ptr(domain.TriageActorAgent),
	})
	if err != nil {
		t.Fatalf("EntityList agent PRs: %v", err)
	}
	if len(agentPRs.Entities) != 1 || agentPRs.Entities[0].EntityKey != "gh:p3" {
		t.Fatalf("agent PRs = %+v, want [gh:p3]", agentPRs.Entities)
	}

	// 3. Updating an entity's head message kind reflects immediately in EntityList(Kind) & EntityListKindsBySource.
	if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-gh",
		EntityKey:     "gh:i1",
		ObservedState: "open",
		ObservedHash:  "h-converted",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "ext-converted",
			Change:      domain.ObservationChangeUpdate,
			Kind:        "github.discussion",
			Title:       "Converted discussion",
			Content:     "converted",
			ContentType: domain.ContentTypePlain,
		},
	}); err != nil {
		t.Fatalf("EntityObserve head kind change: %v", err)
	}
	kindsGH, err := st.EntityListKindsBySource(ctx, "src-gh")
	if err != nil {
		t.Fatalf("EntityListKindsBySource(src-gh): %v", err)
	}
	wantGH := []string{"github.discussion", "github.pull_request", "github.release"}
	if !slices.Equal(kindsGH, wantGH) {
		t.Fatalf("EntityListKindsBySource(src-gh) = %v, want %v", kindsGH, wantGH)
	}
}

func TestEntityListKindsBySourceValidationIsolationAndNonBlockingReadPath(t *testing.T) {
	st := openTestStore(t, Options{})
	ctx := context.Background()

	// 1. Blank/whitespace sourceKey rejected with invalid_argument.
	for _, bad := range []string{"", "   ", "\t\n"} {
		if _, err := st.EntityListKindsBySource(ctx, bad); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("EntityListKindsBySource(%q) err = %v, want invalid_argument", bad, err)
		}
	}

	// 2. Empty source returns empty non-nil slice.
	emptyKinds, err := st.EntityListKindsBySource(ctx, "src-none")
	if err != nil {
		t.Fatalf("EntityListKindsBySource(src-none): %v", err)
	}
	if emptyKinds == nil || len(emptyKinds) != 0 {
		t.Fatalf("EntityListKindsBySource(src-none) = %#v, want []string{}", emptyKinds)
	}

	// 3. Seed multiple sources with duplicate kinds in unsorted insertion order.
	seedKindFilterTestSource(t, st, "src-a", "postperch.github-source", "GitHub A")
	seedKindFilterTestSource(t, st, "src-b", "postperch.rss-source", "RSS B")
	entries := []struct {
		src  string
		key  string
		kind string
	}{
		{src: "src-a", key: "k1", kind: "github.release"},
		{src: "src-a", key: "k2", kind: "github.issue"},
		{src: "src-a", key: "k3", kind: "github.pull_request"},
		{src: "src-a", key: "k4", kind: "github.issue"}, // duplicate
		{src: "src-b", key: "k5", kind: "rss.item"},
		{src: "src-b", key: "k6", kind: "rss.item"},
	}
	for i, e := range entries {
		if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     e.src,
			EntityKey:     e.key,
			ObservedState: "open",
			ObservedHash:  fmt.Sprintf("h-%d", i),
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("ext-%d", i),
				Change:      domain.ObservationChangeCreated,
				Kind:        e.kind,
				Title:       "Title " + e.key,
				Content:     "Body " + e.key,
				ContentType: domain.ContentTypePlain,
			},
		}); err != nil {
			t.Fatalf("EntityObserve(%s): %v", e.key, err)
		}
	}

	kindsA, err := st.EntityListKindsBySource(ctx, "src-a")
	if err != nil {
		t.Fatalf("EntityListKindsBySource(src-a): %v", err)
	}
	if !slices.Equal(kindsA, []string{"github.issue", "github.pull_request", "github.release"}) {
		t.Fatalf("src-a kinds = %v, want sorted deduplicated GitHub kinds", kindsA)
	}

	kindsB, err := st.EntityListKindsBySource(ctx, "src-b")
	if err != nil {
		t.Fatalf("EntityListKindsBySource(src-b): %v", err)
	}
	if !slices.Equal(kindsB, []string{"rss.item"}) {
		t.Fatalf("src-b kinds = %v, want [rss.item]", kindsB)
	}

	// 4. Pure read-only path must NOT acquire writeMu or block while BEGIN IMMEDIATE holds writeMu.
	txHeld := make(chan struct{})
	releaseTx := make(chan struct{})
	writerErr := make(chan error, 1)
	go func() {
		writerErr <- st.withImmediateTx(ctx, func(txCtx context.Context, wtx *writeTx) error {
			if _, err := wtx.conn.ExecContext(txCtx, "UPDATE messages SET title = 'InFlight' WHERE source_id = 'src-a'"); err != nil {
				return err
			}
			close(txHeld)
			<-releaseTx
			return nil
		})
	}()

	select {
	case <-txHeld:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for writer tx to hold writeMu")
	}

	const readers = 4
	readErrs := make(chan error, readers)
	for range readers {
		go func() {
			got, err := st.EntityListKindsBySource(ctx, "src-a")
			if err != nil {
				readErrs <- err
				return
			}
			if !slices.Equal(got, []string{"github.issue", "github.pull_request", "github.release"}) {
				readErrs <- fmt.Errorf("unexpected kinds under writeMu: %v", got)
				return
			}
			readErrs <- nil
		}()
	}

	deadline := time.After(2 * time.Second)
	for i := range readers {
		select {
		case err := <-readErrs:
			if err != nil {
				close(releaseTx)
				t.Fatalf("concurrent reader %d failed: %v", i, err)
			}
		case <-deadline:
			close(releaseTx)
			t.Fatalf("EntityListKindsBySource reader %d blocked while writeMu/BEGIN IMMEDIATE was held", i)
		}
	}

	close(releaseTx)
	select {
	case err := <-writerErr:
		if err != nil {
			t.Fatalf("writer tx failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for writer tx to release")
	}
}
