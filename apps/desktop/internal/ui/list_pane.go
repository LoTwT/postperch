package ui

import (
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

func renderEntityListPane(ctrl *inboxController) {
	mygoui.Column().
		Label("list-pane").
		Style(
			s.Width(func() s.Length {
				w := computeThreePaneWidths(ctrl.uiCtx.Size().Get().Width)
				return s.Px(w.List)
			}),
			s.NoShrink(true),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceCanvas),
			s.Overflow(s.Clip),
		).
		Children(func() {
			// Fused titlebar drag strip
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			// List header: Group title + honest loaded count
			mygoui.Column().
				Style(
					s.Width(s.Fill),
					s.Padding(0, 16, 12, 16),
					s.Gap(8),
					s.NoShrink(true),
				).
				Children(func() {
					mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						mygoui.Text(func() string {
							return groupSpecByID(ctrl.activeGroup.Get()).Title
						}).Style(
							s.FontSize(18),
							s.FontWeight(s.Bold),
							s.TextColor(paperSky.TextPrimary),
						)
						mygoui.Spacer()
						mygoui.Text(func() string {
							return formatLoadedStatus(ctrl.listState.Get())
						}).Style(
							s.FontSize(12),
							s.FontFeatures("tnum"),
							s.TextColor(paperSky.TextMuted),
						)
					})

					// Overlay filter toolbar: "仅未读" + "标签筛选"
					mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(8)).Children(func() {
						unreadActive := func() bool { return ctrl.unreadOnly.Get() }
						mygoui.Button("仅未读").
							Label("仅未读筛选").
							Style(
								s.FontSize(12),
								s.FontWeight(s.Medium),
								s.Padding(4, 10),
								s.Radius(paperSky.RadiusControl),
								s.Background(paperSky.SurfaceElevated),
								s.TextColor(paperSky.TextSecondary),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderDefault),
								s.Hover(s.Background(paperSky.SurfaceSubtle)),
								s.When(unreadActive,
									s.Background(paperSky.AccentSoft),
									s.TextColor(paperSky.TextAccent),
									s.BorderColor(paperSky.AccentPrimary),
								),
							).
							OnClick(ctrl.ToggleUnreadOnly)

						labelActive := func() bool { return ctrl.labelFilter.Get() != "" }
						mygoui.Button(func() string {
							if lbl := ctrl.labelFilter.Get(); lbl != "" {
								return "标签：" + truncateForPill(lbl, 14)
							}
							return "按标签筛选"
						}).
							Label("标签筛选开关").
							Style(
								s.FontSize(12),
								s.FontWeight(s.Medium),
								s.Padding(4, 10),
								s.Radius(paperSky.RadiusControl),
								s.Background(paperSky.SurfaceElevated),
								s.TextColor(paperSky.TextSecondary),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderDefault),
								s.Hover(s.Background(paperSky.SurfaceSubtle)),
								s.When(labelActive,
									s.Background(paperSky.AccentSoft),
									s.TextColor(paperSky.TextAccent),
									s.BorderColor(paperSky.AccentPrimary),
								),
							).
							OnClick(func() {
								ctrl.showLabelFilterUI.Set(!ctrl.showLabelFilterUI.Peek())
							})

						mygoui.Show(
							func() bool {
								return ctrl.unreadOnly.Get() || ctrl.sourceFilter.Get() != "" || ctrl.labelFilter.Get() != ""
							},
							func() {
								mygoui.Button("清除筛选").
									Style(subtleTinyButtonStyle()).
									OnClick(ctrl.ClearAllOverlayFilters)
							},
						)
					})

					// Active source filter chip using readable sources.display_name (never raw UUID)
					mygoui.Show(func() bool { return ctrl.sourceFilter.Get() != "" }, func() {
						mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(4)).Children(func() {
							mygoui.Text(func() string {
								name, tomb := ctrl.resolveSourceDisplayReactive(ctrl.sourceFilter.Get(), "")
								if tomb {
									return "来源：" + name + "（已卸载）"
								}
								return "来源：" + name
							}).Style(
								s.FontSize(12),
								s.TextColor(paperSky.TextAccent),
								s.Background(paperSky.AccentSoft),
								s.Padding(2, 8),
								s.Radius(paperSky.RadiusControl),
								s.MaxLines(1),
								s.Ellipsis("…"),
							)
						})
					})

					// Expandable exact label filter input + bounded scrollable quick known-label chips (R3)
					mygoui.Show(func() bool { return ctrl.showLabelFilterUI.Get() }, func() {
						mygoui.Column().
							Label("label-filter-panel").
							Style(
								s.Width(s.Fill),
								s.MaxHeight(140),
								s.Padding(8, 10),
								s.Gap(8),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.SurfaceElevated),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderSubtle),
								s.Overflow(s.Clip),
							).
							Children(func() {
								mygoui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center), s.NoShrink(true)).Children(func() {
									ti := mygoui.TextInput(ctrl.labelFilterInput).
										Placeholder("精确匹配标签原值").
										OnSubmit(func() {
											ctrl.ApplyLabelFilter(ctrl.labelFilterInput.Peek())
										})
									ti.Label("标签筛选输入").Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(12),
										s.Padding(6, 8),
										s.Radius(paperSky.RadiusControl),
										s.Background(paperSky.SurfaceElevated),
										s.BorderWidth(1),
										s.BorderColor(paperSky.BorderDefault),
									)
									mygoui.Button("应用").
										Style(primaryCompactButtonStyle()).
										OnClick(func() {
											ctrl.ApplyLabelFilter(ctrl.labelFilterInput.Peek())
										})
								})
								mygoui.Show(func() bool { return len(ctrl.knownLabels.Get()) > 0 }, func() {
									mygoui.ScrollView().
										Label("label-filter-chips-scroll").
										Style(
											s.Width(s.Fill),
											s.MaxHeight(84),
										).
										Children(func() {
											mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(4)).Children(func() {
												mygoui.For(
													func() []string { return ctrl.knownLabels.Get() },
													func(l string) string { return l },
													func(l string) {
														lbl := l
														renderLosslessLabelChip(lbl, true, func() {
															ctrl.ApplyLabelFilter(lbl)
														})
													},
												)
											})
										})
								})
							})
					})
				})

			renderSubtleHorizontalRule()

			// List Body: Error / Empty / Scrollable Entity List + Keyset "Load More"
			mygoui.Show(
				func() bool { return ctrl.listState.Get().errMsg != "" },
				func() {
					mygoui.Column().Style(
						s.Grow(1),
						s.Width(s.Fill),
						s.Align(s.Center),
						s.Justify(s.Center),
						s.Padding(20),
						s.Gap(8),
					).Children(func() {
						mygoui.Text(func() string { return ctrl.listState.Get().errMsg }).Style(
							s.FontSize(13),
							s.TextColor(paperSky.DangerFg),
							s.TextAlign(s.Center),
						)
						mygoui.Button("重试").
							Style(secondaryCompactButtonStyle()).
							OnClick(ctrl.reloadListResetPagination)
					})
				},
				func() {
					mygoui.Show(
						func() bool { return len(ctrl.listState.Get().entities) == 0 },
						func() {
							renderListEmptyState(ctrl)
						},
						func() {
							mygoui.ScrollView().
								Label("message-list-scroll").
								Style(
									s.Grow(1),
									s.Height(0),
									s.Width(s.Fill),
									s.Padding(8),
								).
								Children(func() {
									mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
										mygoui.For(
											func() []domain.EntityListItem { return ctrl.listState.Get().entities },
											func(item domain.EntityListItem) string {
												return fmt.Sprintf(
													"%s|%s|%d|%s|%s|%d|%s|%s|%s",
													item.ID,
													item.HeadMessageID,
													item.ObservationSeq,
													item.ReadStatus,
													item.TriageStatus,
													item.TriageRevision,
													item.ObservedState,
													item.LastActivityAt,
													stringPtrValue(item.Summary),
												)
											},
											func(item domain.EntityListItem) {
												renderEntityRow(ctrl, item)
											},
										)

										mygoui.Show(
											func() bool { return ctrl.listState.Get().nextCursor != nil },
											func() {
												mygoui.Row().
													Style(s.Width(s.Fill), s.Justify(s.Center), s.Padding(8, 0)).
													Children(func() {
														mygoui.Button("加载更多").
															Label("加载更多消息").
															Style(secondaryCompactButtonStyle()).
															OnClick(ctrl.LoadMore)
													})
											},
										)
									})
								})
						},
					)
				},
			)
		})
}

func renderListEmptyState(ctrl *inboxController) {
	hasOverlayFilter := func() bool {
		return ctrl.unreadOnly.Get() || ctrl.sourceFilter.Get() != "" || ctrl.labelFilter.Get() != ""
	}
	needsSourceOnboarding := func() bool {
		return !hasOverlayFilter() && ctrl.sourcePluginCount.Get() == 0
	}
	mygoui.Column().
		Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(20),
			s.Gap(10),
		).
		Children(func() {
			mygoui.Text("收件箱暂无消息").Style(
				s.FontSize(15),
				s.FontWeight(s.Semibold),
				s.TextColor(paperSky.TextPrimary),
			)
			mygoui.Text(func() string {
				if hasOverlayFilter() {
					return "当前筛选条件下没有匹配的消息。"
				}
				if ctrl.sourcePluginCount.Get() == 0 {
					return "尚未安装来源插件，前往插件管理导入并授权本地来源插件后，新消息将自动同步到这里。"
				}
				return "当前分组下暂无消息，新消息到达后将自动刷新。"
			}).Style(
				s.FontSize(12),
				s.TextColor(paperSky.TextMuted),
				s.TextAlign(s.Center),
			)
			mygoui.Show(hasOverlayFilter, func() {
				mygoui.Button("清除筛选").
					Style(secondaryCompactButtonStyle()).
					OnClick(ctrl.ClearAllOverlayFilters)
			})
			mygoui.Show(needsSourceOnboarding, func() {
				mygoui.Button("前往插件管理").
					Label("empty-goto-plugins-btn").
					Style(primaryCompactButtonStyle()).
					OnClick(func() {
						ctrl.NavigateToSection(SectionPlugins)
					})
			})
		})
}

// renderEntityRow draws a flat Paper · Sky entity card with zero left colored vertical stripe.
// Selected rows use rounded AccentSoft (#ddecff); unread items show a crisp Sky dot (#1d65bd).
func renderEntityRow(ctrl *inboxController, item domain.EntityListItem) {
	entityID := item.ID
	headMsgID := item.HeadMessageID
	isSelected := func() bool { return ctrl.selectedEntityID.Get() == entityID }
	triagedUpstreamEnded := item.TriageStatus == domain.TriageStatusTriaged && isTerminalObservedState(item.ObservedState)
	obsStateLabel := formatObservedStateLabel(item.ObservedState)

	mygoui.Column().
		Label("entity-row-"+entityID).
		Style(
			s.Width(s.Fill),
			s.Padding(10, 12),
			s.Gap(5),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceSubtle)),
			s.When(isSelected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			ctrl.SelectEntity(entityID)
		}).
		Children(func() {
			// Top line: unread dot + head title (also carries msg-row-<headMsgID> for ergonomic click lookup)
			mygoui.Row().
				Label("msg-row-"+headMsgID).
				Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).
				Children(func() {
					if item.ReadStatus == domain.ReadStatusUnread {
						mygoui.Box().Style(
							s.Width(8),
							s.Height(8),
							s.Radius(4),
							s.Background(paperSky.AccentPrimary),
							s.NoShrink(true),
						)
					}
					titleWeight := s.Medium
					if item.ReadStatus == domain.ReadStatusUnread {
						titleWeight = s.Semibold
					}
					mygoui.Text(item.HeadTitle).Style(
						s.Grow(1),
						s.Width(0),
						s.FontSize(14),
						s.FontWeight(titleWeight),
						s.TextColor(paperSky.TextPrimary),
						s.MaxLines(1),
						s.Ellipsis("…"),
						s.When(isSelected, s.TextColor(paperSky.TextAccent)),
					)
				})

			// Optional summary preview (1 line)
			if item.Summary != nil && *item.Summary != "" {
				mygoui.Text(*item.Summary).Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextSecondary),
					s.MaxLines(1),
					s.Ellipsis("…"),
				)
			}

			// Compact status & observation badges row
			mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(4)).Children(func() {
				// Triage status badge
				renderEntityTriageBadge(item.TriageStatus)

				// Actor badge (Ink for Agent, subtle for system)
				if item.TriagedBy != nil && *item.TriagedBy == domain.TriageActorAgent {
					mygoui.Text("Agent").Style(
						s.FontSize(12),
						s.TextColor(paperSky.AgentFg),
						s.Background(paperSky.AgentBg),
						s.Padding(0, 6),
						s.Radius(4),
						s.NoShrink(true),
					)
				} else if item.TriagedBy != nil && *item.TriagedBy == domain.TriageActorSystem {
					mygoui.Text("系统").Style(
						s.FontSize(12),
						s.TextColor(paperSky.TextMuted),
						s.Background(paperSky.SurfaceSubtle),
						s.Padding(0, 6),
						s.Radius(4),
						s.NoShrink(true),
					)
				}

				// Upstream observed_state badge + explicit "上游已结束" highlight for triaged entities
				if triagedUpstreamEnded {
					mygoui.Text("上游已结束").Style(
						s.FontSize(12),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.WarningFg),
						s.Background(paperSky.WarningBg),
						s.Padding(0, 6),
						s.Radius(4),
						s.NoShrink(true),
					)
				}
				if obsStateLabel != "" {
					renderObservedStateBadge(item.ObservedState, obsStateLabel)
				}

				// Compact observation count badge when observation_seq > 1
				if item.ObservationSeq > 1 {
					mygoui.Text(fmt.Sprintf("%d 条观测", item.ObservationSeq)).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextAccent),
						s.Background(paperSky.AccentSoft),
						s.Padding(0, 6),
						s.Radius(4),
						s.NoShrink(true),
					)
				}
			})

			// Metadata bottom line: readable sources.display_name + tombstoned hint + localized last_activity_at
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				mygoui.Text(func() string {
					name, _ := ctrl.resolveSourceDisplayReactive(item.SourceKey, item.SourceDisplayName)
					return name
				}).Style(
					s.Grow(1),
					s.Width(0),
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
					s.MaxLines(1),
					s.Ellipsis("…"),
				)
				mygoui.Show(
					func() bool {
						_, tomb := ctrl.resolveSourceDisplayReactive(item.SourceKey, item.SourceDisplayName)
						return tomb
					},
					func() {
						mygoui.Text("已卸载").Style(
							s.FontSize(12),
							s.TextColor(paperSky.TextMuted),
							s.Background(paperSky.SurfaceSubtle),
							s.Padding(0, 5),
							s.Radius(4),
							s.NoShrink(true),
						)
					},
				)
				mygoui.Text(formatCompactTimestamp(item.LastActivityAt)).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
					s.NoShrink(true),
				)
			})
		})
}

func renderEntityTriageBadge(st domain.TriageStatus) {
	fg := paperSky.TextSecondary
	bg := paperSky.SurfaceSubtle
	if st == domain.TriageStatusTriaged {
		fg = paperSky.TextAccent
		bg = paperSky.AccentSoft
	}
	mygoui.Text(formatTriageStatusLabel(st)).Style(
		s.FontSize(12),
		s.TextColor(fg),
		s.Background(bg),
		s.Padding(0, 6),
		s.Radius(4),
		s.NoShrink(true),
	)
}

func renderObservedStateBadge(rawState, label string) {
	fg := paperSky.TextSecondary
	bg := paperSky.SurfaceSubtle
	if isTerminalObservedState(rawState) {
		fg = paperSky.AgentFg
		bg = paperSky.AgentBg
	} else if rawState == "open" || rawState == "published" {
		fg = paperSky.SuccessFg
		bg = paperSky.SuccessBg
	}
	mygoui.Text(label).Style(
		s.FontSize(12),
		s.TextColor(fg),
		s.Background(bg),
		s.Padding(0, 6),
		s.Radius(4),
		s.NoShrink(true),
	)
}
