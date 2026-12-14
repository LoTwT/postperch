package ui

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	mygoui "github.com/egoist/mygo/ui"
)

type stubKeychain struct{}

func (stubKeychain) Get(string) ([]byte, error) { return nil, secrets.ErrSecretNotFound }
func (stubKeychain) Set(string, []byte) error   { return nil }
func (stubKeychain) Delete(string) error        { return nil }

type stubAutostart struct{}

func (stubAutostart) IsEnabled() (bool, error) { return false, nil }
func (stubAutostart) SetEnabled(bool) error    { return nil }
func (stubAutostart) WasOpenedAtLogin() bool   { return false }

func TestMainViewRendersVersionEmptyStateAndRefreshesOnPostCommitEvent(t *testing.T) {
	ctx := context.Background()
	repoRoot := filepath.Clean(filepath.Join("..", "..", "..", ".."))
	rootVersion, err := buildinfo.ReadRootPackageVersion(repoRoot)
	if err != nil {
		t.Fatalf("ReadRootPackageVersion: %v", err)
	}

	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: rootVersion,
			ShortVersion:   "0.0.1",
			CommitSHA:      "test-sha",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      stubAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Errorf("svc.Close: %v", err)
		}
	})

	tt := mygoui.NewTester(NewMainView(svc), 960, 640)

	// Initial empty state shows app title, product version derived from root package.json, and empty message prompt.
	if !tt.HasText("PostPerch") {
		t.Fatalf("expected PostPerch title, got texts: %v", tt.Texts())
	}
	if !tt.HasText("v" + rootVersion) {
		t.Fatalf("expected version badge v%s, got texts: %v", rootVersion, tt.Texts())
	}
	if !tt.HasText("收件箱暂无消息") {
		t.Fatalf("expected empty inbox prompt, got texts: %v", tt.Texts())
	}

	// Insert a real message into SQLite; post-commit EventBus should push a refresh to the view.
	if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-tech",
		ExternalID:  "post-001",
		Kind:        "article",
		Title:       "Go 1.27 Pure Native Desktop",
		Content:     "Full SQLite integration test body",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	// Process posted UI updates and paint next frame.
	tt.Frame()

	if !tt.HasText("Go 1.27 Pure Native Desktop") {
		t.Fatalf("expected new message title after EventBus refresh, got texts: %v", tt.Texts())
	}
	if !tt.HasText("收件箱 1 条") {
		t.Fatalf("expected updated inbox count, got texts: %v", tt.Texts())
	}
	if tt.HasText("收件箱暂无消息") {
		t.Fatalf("empty state should disappear after message arrives")
	}

	// Verify MyGo reactive graph hygiene (no untracked reads, owned writes, store writes, or static effects).
	if got := tt.Untracked(); len(got) > 0 {
		t.Errorf("unexpected untracked signal reads: %v", got)
	}
	if got := tt.OwnedWrites(); len(got) > 0 {
		t.Errorf("unexpected owned signal writes: %v", got)
	}
	if got := tt.StoreWrites(); len(got) > 0 {
		t.Errorf("unexpected store writes: %v", got)
	}
	if got := tt.StaticEffects(); len(got) > 0 {
		t.Errorf("unexpected static effects: %v", got)
	}
}
