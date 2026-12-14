package ui

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

const defaultInboxPreviewLimit = 50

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
	errorTextStyle = s.Of(
		s.FontSize(12),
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
	return func() {
		uiCtx := mygoui.Current()
		version := svc.BuildInfo().ProductVersion

		initialMsgs, initialErr := loadInboxMessages(svc)
		messages := mygoui.NewSignalFunc(initialMsgs, messageSlicesEqual)
		loadErr := mygoui.NewSignal(initialErr)

		var closed atomic.Bool
		refresh := func() {
			if closed.Load() {
				return
			}
			msgs, errMsg := loadInboxMessages(svc)
			messages.Set(msgs)
			loadErr.Set(errMsg)
		}

		unsub := svc.EventBus().Subscribe(domain.ResourceURIInbox, func(_ string) {
			if closed.Load() {
				return
			}
			uiCtx.Post(refresh)
		})
		mygoui.OnCleanup(func() {
			closed.Store(true)
			unsub()
		})

		mygoui.Column().Style(shellPage).Children(func() {
			mygoui.Row().Style(headerRow).Children(func() {
				mygoui.Text("PostPerch").Style(appTitleStyle)
				mygoui.Text("v" + version).Style(versionBadgeStyle)
				mygoui.Spacer()
				mygoui.Text(func() string {
					return fmt.Sprintf("收件箱 %d 条", len(messages.Get()))
				}).Style(statusTextStyle)
			})

			mygoui.Divider()

			mygoui.Show(func() bool { return loadErr.Get() != "" }, func() {
				mygoui.Text(func() string { return loadErr.Get() }).Style(errorTextStyle)
			})

			mygoui.Show(
				func() bool { return len(messages.Get()) == 0 },
				func() {
					mygoui.Column().Style(emptyBoxStyle).Children(func() {
						mygoui.Text("收件箱暂无消息").Style(emptyTitleStyle)
						mygoui.Text("当前数据库为空，收到新消息后将自动刷新。").Style(emptyDescStyle)
					})
				},
				func() {
					mygoui.ScrollView().Style(listScrollStyle).Children(func() {
						mygoui.For(messages.Get, func(m domain.Message) string { return m.ID }, func(m domain.Message) {
							mygoui.Column().Style(messageRowStyle).Children(func() {
								mygoui.Text(m.Title).Style(messageTitleStyle)
								mygoui.Text(formatMessageMeta(m)).Style(messageMetaStyle)
							})
						})
					})
				},
			)
		})
	}
}

func loadInboxMessages(svc *application.AppService) ([]domain.Message, string) {
	out, err := svc.ListMessages(context.Background(), domain.MessageListInput{
		Limit: domain.Ptr(defaultInboxPreviewLimit),
	})
	if err != nil {
		return nil, "读取收件箱失败：" + err.Error()
	}
	return out.Messages, ""
}

func formatMessageMeta(m domain.Message) string {
	return fmt.Sprintf("%s · %s · %s", m.SourceID, m.TriageStatus, m.ReceivedAt)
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
