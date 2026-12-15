package ui

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

const defaultInboxPreviewLimit = 50

type inboxSnapshot struct {
	messages []domain.Message
	hasMore  bool
	errMsg   string
}

var (
	shellPage = s.Of(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Padding(28, 24, 20, 24),
		s.Gap(16),
		s.Background(s.Hex("#f8f8f7")),
	)
	headerRow = s.Of(
		s.Direction(s.Horizontal),
		s.Align(s.Center),
		s.Gap(12),
	)
	appTitleStyle = s.Of(
		s.FontSize(20),
		s.FontWeight(s.Bold),
		s.TextColor(s.Hex("#161615")),
	)
	versionBadgeStyle = s.Of(
		s.FontSize(12),
		s.TextColor(s.Hex("#4e4d4b")),
		s.Background(s.Hex("#eeeeed")),
		s.Padding(4, 8),
		s.Radius(8),
	)
	statusTextStyle = s.Of(
		s.FontSize(12),
		s.TextColor(s.Hex("#646361")),
	)
	mcpBadgeStyle = s.Of(
		s.FontSize(12),
		s.TextColor(s.Hex("#303642")),
		s.Background(s.Hex("#e9ecef")),
		s.Padding(4, 8),
		s.Radius(8),
	)
	errorBoxStyle = s.Of(
		s.Grow(1),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Gap(6),
	)
	errorTextStyle = s.Of(
		s.FontSize(13),
		s.TextColor(s.Hex("#9f2443")),
	)
	listScrollStyle = s.Of(
		s.Grow(1),
		s.Height(0),
		s.Gap(8),
	)
	messageRowStyle = s.Of(
		s.Width(s.Fill),
		s.Padding(12, 14),
		s.Gap(4),
		s.Background(s.Hex("#fdfcfb")),
		s.Radius(10),
	)
	messageTitleStyle = s.Of(
		s.FontSize(14),
		s.FontWeight(s.Medium),
		s.TextColor(s.Hex("#161615")),
	)
	messageMetaStyle = s.Of(
		s.FontSize(12),
		s.TextColor(s.Hex("#646361")),
	)
	emptyBoxStyle = s.Of(
		s.Grow(1),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Gap(6),
	)
	emptyTitleStyle = s.Of(
		s.FontSize(15),
		s.FontWeight(s.Medium),
		s.TextColor(s.Hex("#161615")),
	)
	emptyDescStyle = s.Of(
		s.FontSize(13),
		s.TextColor(s.Hex("#646361")),
	)
)

// NewMainView builds the minimal PR-2a native window view wired directly to AppService's
// SQLite inbox store, root-derived product version, and post-commit ResourceEventBus.
func NewMainView(svc *application.AppService) func() {
	return newMainViewWithHooks(svc, nil, nil)
}

func newMainViewWithHooks(svc *application.AppService, afterSubscribe, afterInitialLoad func()) func() {
	return func() {
		uiCtx := mygoui.Current()
		version := svc.BuildInfo().ProductVersion

		var (
			closed        atomic.Bool
			pendingReload atomic.Bool
			snapshotPtr   atomic.Pointer[mygoui.Signal[inboxSnapshot]]
			mcpStatusPtr  atomic.Pointer[mygoui.Signal[mcpserver.Status]]
		)

		refresh := func() {
			if closed.Load() {
				return
			}
			sig := snapshotPtr.Load()
			if sig == nil {
				return
			}
			sig.Set(loadInboxSnapshot(svc))
		}

		// Subscribe BEFORE executing the initial SQLite query so no post-commit event
		// arriving in the gap between read and subscribe can be lost.
		unsub := svc.EventBus().Subscribe(domain.ResourceURIInbox, func(_ string) {
			if closed.Load() {
				return
			}
			if snapshotPtr.Load() == nil {
				pendingReload.Store(true)
				if snapshotPtr.Load() == nil {
					return
				}
				if !pendingReload.Swap(false) {
					return
				}
			}
			uiCtx.Post(refresh)
		})
		unsubMCP := svc.OnMCPStatusChange(func(next mcpserver.Status) {
			if closed.Load() {
				return
			}
			uiCtx.Post(func() {
				if closed.Load() {
					return
				}
				if sig := mcpStatusPtr.Load(); sig != nil {
					sig.Set(next)
				}
			})
		})
		mygoui.OnCleanup(func() {
			closed.Store(true)
			unsub()
			unsubMCP()
		})

		if afterSubscribe != nil {
			afterSubscribe()
		}
		initialSnap := loadInboxSnapshot(svc)
		if afterInitialLoad != nil {
			afterInitialLoad()
		}

		snapshot := mygoui.NewSignalFunc(initialSnap, inboxSnapshotEqual)
		snapshotPtr.Store(snapshot)
		mcpStatus := mygoui.NewSignalFunc(svc.MCPStatus(), mcpStatusEqual)
		mcpStatusPtr.Store(mcpStatus)
		if pendingReload.Swap(false) {
			uiCtx.Post(refresh)
		}

		mygoui.Column().Style(shellPage).Children(func() {
			mygoui.Row().Style(headerRow).Children(func() {
				mygoui.Text("PostPerch").Style(appTitleStyle)
				mygoui.Text("v" + version).Style(versionBadgeStyle)
				mygoui.Spacer()
				mygoui.Text(func() string {
					return formatMCPStatusBadge(mcpStatus.Get())
				}).Style(mcpBadgeStyle)
				mygoui.Text(func() string {
					return formatInboxStatus(snapshot.Get())
				}).Style(statusTextStyle)
			})

			mygoui.Divider()

			mygoui.Show(
				func() bool { return snapshot.Get().errMsg != "" },
				func() {
					mygoui.Column().Style(errorBoxStyle).Children(func() {
						mygoui.Text(func() string { return snapshot.Get().errMsg }).Style(errorTextStyle)
					})
				},
				func() {
					mygoui.Show(
						func() bool { return len(snapshot.Get().messages) == 0 },
						func() {
							mygoui.Column().Style(emptyBoxStyle).Children(func() {
								mygoui.Text("收件箱暂无消息").Style(emptyTitleStyle)
								mygoui.Text("当前数据库为空，收到新消息后将自动刷新。").Style(emptyDescStyle)
							})
						},
						func() {
							mygoui.ScrollView().Style(listScrollStyle).Children(func() {
								mygoui.For(
									func() []domain.Message { return snapshot.Get().messages },
									func(m domain.Message) string { return m.ID },
									func(m domain.Message) {
										mygoui.Column().Style(messageRowStyle).Children(func() {
											mygoui.Text(m.Title).Style(messageTitleStyle)
											mygoui.Text(formatMessageMeta(m)).Style(messageMetaStyle)
										})
									},
								)
							})
						},
					)
				},
			)
		})
	}
}

func loadInboxSnapshot(svc *application.AppService) inboxSnapshot {
	out, err := svc.ListMessages(context.Background(), domain.MessageListInput{
		Limit: domain.Ptr(defaultInboxPreviewLimit),
	})
	if err != nil {
		return inboxSnapshot{
			errMsg: "读取收件箱失败：" + err.Error(),
		}
	}
	return inboxSnapshot{
		messages: out.Messages,
		hasMore:  out.NextCursor != nil,
	}
}

func formatInboxStatus(snap inboxSnapshot) string {
	if snap.errMsg != "" {
		return "读取失败"
	}
	if snap.hasMore {
		return fmt.Sprintf("已载入最近 %d+ 条", len(snap.messages))
	}
	return fmt.Sprintf("已载入 %d 条", len(snap.messages))
}

func formatMCPStatusBadge(status mcpserver.Status) string {
	if status.Enabled {
		return "外部 MCP：已开启"
	}
	return "外部 MCP：已关闭"
}

func mcpStatusEqual(a, b mcpserver.Status) bool {
	return a.Enabled == b.Enabled && a.Endpoint == b.Endpoint
}

func formatMessageMeta(m domain.Message) string {
	return fmt.Sprintf("%s · %s · %s", m.SourceID, m.TriageStatus, m.ReceivedAt)
}

func inboxSnapshotEqual(a, b inboxSnapshot) bool {
	return a.hasMore == b.hasMore &&
		a.errMsg == b.errMsg &&
		messageSlicesEqual(a.messages, b.messages)
}

func messageSlicesEqual(a, b []domain.Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].Title != b[i].Title ||
			a[i].SourceID != b[i].SourceID ||
			a[i].TriageStatus != b[i].TriageStatus ||
			a[i].ReadStatus != b[i].ReadStatus ||
			a[i].TriageRevision != b[i].TriageRevision ||
			a[i].ReceivedAt != b[i].ReceivedAt {
			return false
		}
	}
	return true
}
