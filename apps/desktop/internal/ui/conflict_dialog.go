package ui

import (
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

// renderTriageConflictDialog displays the atomic CAS triage_conflict comparison modal.
// Users compare server-latest state against their preserved local draft and choose either:
//   - "放弃草稿并加载最新" (discard local draft & adopt server snapshot)
//   - "确认以我的草稿覆盖" (re-submit via CAS against the displayed ServerLatest.TriageRevision)
func renderTriageConflictDialog(ctrl *inboxController) {
	mygoui.DialogBase(ctrl.conflictOpen, func(backdrop, panel mygoui.Element) {
		backdrop.Style(
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(24),
			s.Background(s.RGBA(22, 22, 21, 0.36)),
		)
		panel.Style(
			s.Width(640),
			s.MaxWidth(s.Fill),
			s.MaxHeight(s.Percent(88)),
			s.Padding(24),
			s.Gap(16),
			s.Radius(paperSky.RadiusDialog),
			s.Background(paperSky.SurfaceElevated),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderDefault),
			s.Shadow(s.BoxShadow{Y: 12, Blur: 32, Color: s.RGBA(22, 22, 21, 0.16)}),
		)

		mygoui.DynamicOn(
			func() string {
				cs := ctrl.conflictState.Get()
				if cs == nil {
					return ""
				}
				return fmt.Sprintf("%s#%d#%d#%d", cs.EntityID, cs.ServerLatest.TriageRevision, cs.ServerLatest.ObservationSeq, cs.ConflictCount)
			},
			func(_ string) {
				cs := ctrl.conflictState.Peek()
				if cs == nil {
					return
				}

				// Modal header
				mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
					mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						mygoui.Text("分拣冲突确认").Style(
							s.FontSize(18),
							s.FontWeight(s.Bold),
							s.TextColor(paperSky.TextPrimary),
						)
						mygoui.Text(fmt.Sprintf("服务端版本 #%d", cs.ServerLatest.TriageRevision)).Style(
							s.FontSize(12),
							s.FontFeatures("tnum"),
							s.TextColor(paperSky.WarningFg),
							s.Background(paperSky.WarningBg),
							s.Padding(2, 8),
							s.Radius(paperSky.RadiusControl),
						)
						if cs.ServerLatest.ObservationSeq > 0 {
							mygoui.Text(fmt.Sprintf("观测 #%d", cs.ServerLatest.ObservationSeq)).Style(
								s.FontSize(12),
								s.FontFeatures("tnum"),
								s.TextColor(paperSky.TextSecondary),
								s.Background(paperSky.SurfaceSubtle),
								s.Padding(2, 8),
								s.Radius(paperSky.RadiusControl),
							)
						}
					})
					mygoui.Text(cs.EntityTitle).Style(
						s.FontSize(13),
						s.TextColor(paperSky.TextSecondary),
						s.MaxLines(1),
						s.Ellipsis("…"),
					)
				})

				// Hint / re-conflict warning banner
				bannerBg := paperSky.WarningBg
				bannerFg := paperSky.WarningFg
				if cs.ConflictCount > 1 {
					bannerBg = paperSky.DangerBg
					bannerFg = paperSky.DangerFg
				}
				mygoui.Row().Style(
					s.Width(s.Fill),
					s.Padding(10, 12),
					s.Radius(paperSky.RadiusSurface),
					s.Background(bannerBg),
				).Children(func() {
					mygoui.Text(cs.ErrorHint).Style(
						s.Grow(1),
						s.Width(0),
						s.FontSize(13),
						s.TextColor(bannerFg),
					)
				})

				// Side-by-side comparison inside a scroll container for long summaries/labels
				mygoui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(360)).Children(func() {
					mygoui.Row().Style(s.Width(s.Fill), s.Gap(16), s.Align(s.Stretch)).Children(func() {
						// Column 1: Server Latest
						renderConflictColumn(
							"服务端最新状态",
							formatTriageStatusLabel(cs.ServerLatest.TriageStatus),
							cs.ServerLatest.TriagedBy,
							cs.ServerLatest.TriagedAt,
							stringPtrValue(cs.ServerLatest.Summary),
							cs.ServerLatest.Labels,
							false,
						)
						// Column 2: Local Draft
						humanActor := domain.TriageActorHuman
						localSummary := cs.LocalSummary
						if !cs.LocalSummaryChanged {
							if cs.ServerLatest.Summary != nil {
								localSummary = *cs.ServerLatest.Summary + "（保持服务端原值）"
							} else {
								localSummary = "（未修改，保持服务端原值）"
							}
						}
						localLabels := cs.LocalLabels
						if !cs.LocalLabelsChanged {
							localLabels = cs.ServerLatest.Labels
						}
						renderConflictColumn(
							"你的本地草稿",
							formatTriageStatusLabel(cs.LocalStatus),
							&humanActor,
							nil,
							localSummary,
							localLabels,
							true,
						)
					})
				})

				// Footer action buttons
				mygoui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
					mygoui.Button("放弃草稿并加载最新").
						Style(
							s.FontSize(13),
							s.FontWeight(s.Medium),
							s.Padding(8, 16),
							s.Radius(paperSky.RadiusControl),
							s.Background(paperSky.SurfaceElevated),
							s.TextColor(paperSky.TextPrimary),
							s.BorderWidth(1),
							s.BorderColor(paperSky.BorderDefault),
							s.Hover(s.Background(paperSky.SurfaceSubtle)),
						).
						OnClick(ctrl.ResolveConflictDiscard)

					mygoui.Button("确认以我的草稿覆盖").
						Style(
							s.FontSize(13),
							s.FontWeight(s.Medium),
							s.Padding(8, 16),
							s.Radius(paperSky.RadiusControl),
							s.Background(paperSky.AccentPrimary),
							s.TextColor(paperSky.AccentContrast),
							s.Hover(s.Background(paperSky.AccentHover)),
							s.Pressed(s.Background(paperSky.AccentPressed)),
						).
						OnClick(ctrl.ResolveConflictOverwrite)
				})
			},
		)
	})
}

func renderConflictColumn(
	heading string,
	statusLabel string,
	actor *domain.TriageActor,
	triagedAt *string,
	summary string,
	labels []string,
	isLocal bool,
) {
	bg := paperSky.SurfaceCanvas
	if isLocal {
		bg = paperSky.SurfaceElevated
	}
	borderColor := paperSky.BorderSubtle
	if isLocal {
		borderColor = paperSky.AccentPrimary
	}

	mygoui.Column().Style(
		s.Grow(1),
		s.Width(0),
		s.Padding(12, 16),
		s.Gap(12),
		s.Radius(paperSky.RadiusSurface),
		s.Background(bg),
		s.BorderWidth(1),
		s.BorderColor(borderColor),
	).Children(func() {
		mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			mygoui.Text(heading).Style(
				s.FontSize(13),
				s.FontWeight(s.Semibold),
				s.TextColor(paperSky.TextPrimary),
			)
			mygoui.Spacer()
			renderActorBadge(actor)
		})

		mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			mygoui.Text("分拣状态").Style(s.FontSize(12), s.TextColor(paperSky.TextMuted))
			mygoui.Text(statusLabel).Style(
				s.FontSize(13),
				s.FontWeight(s.Medium),
				s.TextColor(paperSky.TextPrimary),
			)
			if triagedAt != nil && *triagedAt != "" {
				mygoui.Text("更新于 "+formatDetailedTimestamp(*triagedAt)).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
				)
			}
		})

		mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			mygoui.Text("摘要").Style(s.FontSize(12), s.TextColor(paperSky.TextMuted))
			if summary == "" {
				mygoui.Text("（无摘要）").Style(s.FontSize(13), s.TextColor(paperSky.TextMuted))
			} else {
				mygoui.Text(summary).PreserveSpaces().Style(
					s.Width(s.Fill),
					s.FontSize(13),
					s.TextColor(paperSky.TextPrimary),
				)
			}
		})

		mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			mygoui.Text("标签").Style(s.FontSize(12), s.TextColor(paperSky.TextMuted))
			if len(labels) == 0 {
				mygoui.Text("（无标签）").Style(s.FontSize(12), s.TextColor(paperSky.TextMuted))
			} else {
				mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(4)).Children(func() {
					for _, lbl := range labels {
						renderLosslessLabelChip(lbl, true, nil)
					}
				})
			}
		})
	})
}

func renderActorBadge(actor *domain.TriageActor) {
	if actor == nil {
		mygoui.Text("未分拣").Style(
			s.FontSize(12),
			s.TextColor(paperSky.TextMuted),
			s.Background(paperSky.SurfaceSubtle),
			s.Padding(2, 8),
			s.Radius(paperSky.RadiusControl),
			s.NoShrink(true),
		)
		return
	}
	if *actor == domain.TriageActorAgent {
		mygoui.Text("Agent").Style(
			s.FontSize(12),
			s.FontWeight(s.Medium),
			s.TextColor(paperSky.AgentFg),
			s.Background(paperSky.AgentBg),
			s.Padding(2, 8),
			s.Radius(paperSky.RadiusControl),
			s.NoShrink(true),
		)
		return
	}
	if *actor == domain.TriageActorSystem {
		mygoui.Text("系统").Style(
			s.FontSize(12),
			s.FontWeight(s.Medium),
			s.TextColor(paperSky.TextMuted),
			s.Background(paperSky.SurfaceSubtle),
			s.Padding(2, 8),
			s.Radius(paperSky.RadiusControl),
			s.NoShrink(true),
		)
		return
	}
	mygoui.Text("人工").Style(
		s.FontSize(12),
		s.FontWeight(s.Medium),
		s.TextColor(paperSky.TextAccent),
		s.Background(paperSky.AccentSoft),
		s.Padding(2, 8),
		s.Radius(paperSky.RadiusControl),
		s.NoShrink(true),
	)
}
