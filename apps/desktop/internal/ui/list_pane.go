package ui

import (
	"fmt"
	"strings"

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

					// Full-text search box (200ms debounce, Enter immediate, one-click clear)
					mygoui.Row().
						Label("inbox-search-bar").
						Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).
						Children(func() {
							searchTI := mygoui.TextInput(ctrl.searchInput).
								Placeholder("搜索标题、正文、摘要或标签…").
								OnChange(ctrl.OnSearchInputChanged).
								OnSubmit(ctrl.SubmitSearchQuery)
							searchTI.Label("inbox-search-input").Style(
								s.Grow(1),
								s.Width(0),
								s.FontSize(12),
								s.Padding(5, 8),
								s.Radius(paperSky.RadiusControl),
								s.Background(paperSky.SurfaceElevated),
								s.TextColor(paperSky.TextPrimary),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderDefault),
								s.When(func() bool { return ctrl.activeSearchQuery.Get() != "" },
									s.BorderColor(paperSky.AccentPrimary),
								),
							)
							mygoui.Show(
								func() bool {
									return ctrl.searchInput.Get() != "" || ctrl.activeSearchQuery.Get() != ""
								},
								func() {
									mygoui.Button("清空").
										Label("inbox-search-clear-btn").
										Style(subtleTinyButtonStyle(), s.NoShrink(true)).
										OnClick(ctrl.ClearSearchQuery)
								},
							)
						})

					// Overlay filter toolbar: "仅未读" + "按标签筛选" + "批量"
					mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(6)).Children(func() {
						unreadActive := func() bool { return ctrl.unreadOnly.Get() }
						mygoui.Button("仅未读").
							Label("仅未读筛选").
							Style(
								s.FontSize(12),
								s.FontWeight(s.Medium),
								s.Padding(4, 9),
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
								return "标签：" + truncateForPill(lbl, 12)
							}
							return "按标签筛选"
						}).
							Label("标签筛选开关").
							Style(
								s.FontSize(12),
								s.FontWeight(s.Medium),
								s.Padding(4, 9),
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
							OnClick(ctrl.ToggleLabelFilterUI)

						batchActive := func() bool { return ctrl.batchMode.Get() }
						mygoui.Button(func() string {
							if ctrl.batchMode.Get() {
								return "退出批量"
							}
							return "批量"
						}).
							Label("batch-mode-toggle-btn").
							Style(
								s.FontSize(12),
								s.FontWeight(s.Medium),
								s.Padding(4, 9),
								s.Radius(paperSky.RadiusControl),
								s.Background(paperSky.SurfaceElevated),
								s.TextColor(paperSky.TextSecondary),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderDefault),
								s.Hover(s.Background(paperSky.SurfaceSubtle)),
								s.When(batchActive,
									s.Background(paperSky.AccentSoft),
									s.TextColor(paperSky.TextAccent),
									s.BorderColor(paperSky.AccentPrimary),
								),
							).
							OnClick(ctrl.ToggleBatchMode)

						mygoui.Show(
							func() bool {
								return ctrl.unreadOnly.Get() ||
									ctrl.sourceFilter.Get() != "" ||
									ctrl.kindFilter.Get() != "" ||
									ctrl.labelFilter.Get() != "" ||
									ctrl.activeSearchQuery.Get() != ""
							},
							func() {
								mygoui.Button("清除筛选").
									Style(subtleTinyButtonStyle()).
									OnClick(ctrl.ClearAllOverlayFilters)
							},
						)
					})

					// Human-only multi-select batch toolbar (mutually exclusive with label filter panel)
					mygoui.Show(func() bool { return ctrl.batchMode.Get() }, func() {
						renderBatchActionBar(ctrl)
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

					// Source-scoped kind quick filter bar (visible only when a source is active and
					// either >=2 distinct kinds exist or a kind filter is currently selected).
					mygoui.Show(
						func() bool {
							if ctrl.sourceFilter.Get() == "" {
								return false
							}
							return len(ctrl.availableKinds.Get()) >= 2 || ctrl.kindFilter.Get() != ""
						},
						func() {
							renderKindFilterBar(ctrl)
						},
					)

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

func renderBatchActionBar(ctrl *inboxController) {
	isSubmitting := func() bool { return ctrl.batchSubmitting.Get() }
	batchBlocked := func() bool { return ctrl.isBatchSelectionBlocked() }
	hasSelection := func() bool { return len(ctrl.batchSelected.Get()) > 0 }
	actionDisabled := func() bool { return batchBlocked() || !hasSelection() }

	mygoui.Column().
		Label("batch-action-bar").
		Style(
			s.Width(s.Fill),
			s.Padding(8, 10),
			s.Gap(6),
			s.Radius(paperSky.RadiusSurface),
			s.Background(paperSky.SurfaceElevated),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderDefault),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				mygoui.Text(func() string {
					return fmt.Sprintf("已选 %d 项", len(ctrl.batchSelected.Get()))
				}).
					Label("batch-selected-count").
					Style(
						s.FontSize(12),
						s.FontWeight(s.Semibold),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextPrimary),
					)
				mygoui.Spacer()
				mygoui.Button("全选").
					Label("batch-select-all-btn").
					Disabled(batchBlocked).
					Style(subtleTinyButtonStyle()).
					OnClick(ctrl.BatchSelectAllLoaded)
				mygoui.Show(hasSelection, func() {
					mygoui.Button("取消选择").
						Label("batch-clear-selection-btn").
						Disabled(isSubmitting).
						Style(subtleTinyButtonStyle()).
						OnClick(ctrl.BatchClearSelection)
				})
			})

			mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(4)).Children(func() {
				renderBatchCompactBtn("跟进中", "batch-triage-triaged-btn", actionDisabled, func() {
					ctrl.BatchTriage(domain.TriageStatusTriaged)
				})
				renderBatchCompactBtn("归档", "batch-triage-archived-btn", actionDisabled, func() {
					ctrl.BatchTriage(domain.TriageStatusArchived)
				})
				renderBatchCompactBtn("忽略", "batch-triage-dismissed-btn", actionDisabled, func() {
					ctrl.BatchTriage(domain.TriageStatusDismissed)
				})
				renderBatchCompactBtn("待分拣", "batch-triage-untriaged-btn", actionDisabled, func() {
					ctrl.BatchTriage(domain.TriageStatusUntriaged)
				})
				renderBatchCompactBtn("标已读", "batch-mark-read-btn", actionDisabled, func() {
					ctrl.BatchSetRead(true)
				})
				renderBatchCompactBtn("标未读", "batch-mark-unread-btn", actionDisabled, func() {
					ctrl.BatchSetRead(false)
				})
			})

			mygoui.Show(func() bool { return strings.TrimSpace(ctrl.batchNotice.Get()) != "" }, func() {
				mygoui.Text(func() string { return ctrl.batchNotice.Get() }).
					Label("batch-notice-text").
					Style(
						s.Width(s.Fill),
						s.FontSize(11),
						s.TextColor(paperSky.WarningFg),
					)
			})
			mygoui.Show(func() bool { return strings.TrimSpace(ctrl.batchFeedback.Get()) != "" }, func() {
				mygoui.Text(func() string { return ctrl.batchFeedback.Get() }).
					Label("batch-feedback-text").
					Style(
						s.Width(s.Fill),
						s.FontSize(11),
						s.TextColor(paperSky.SuccessFg),
					)
			})
			mygoui.Show(func() bool { return strings.TrimSpace(ctrl.batchError.Get()) != "" }, func() {
				mygoui.Text(func() string { return ctrl.batchError.Get() }).
					Label("batch-error-text").
					Style(
						s.Width(s.Fill),
						s.FontSize(11),
						s.TextColor(paperSky.DangerFg),
					)
			})
		})
}

func renderBatchCompactBtn(title, label string, disabled func() bool, onClick func()) {
	mygoui.Button(title).
		Label(label).
		Disabled(disabled).
		Style(
			s.FontSize(11),
			s.FontWeight(s.Medium),
			s.Padding(3, 7),
			s.Radius(paperSky.RadiusControl),
			s.Background(paperSky.SurfaceCanvas),
			s.TextColor(paperSky.TextPrimary),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderDefault),
			s.Hover(s.Background(paperSky.AccentSoft), s.BorderColor(paperSky.AccentPrimary), s.TextColor(paperSky.TextAccent)),
			s.When(disabled,
				s.Background(paperSky.SurfaceSubtle),
				s.TextColor(paperSky.TextMuted),
				s.BorderColor(paperSky.BorderSubtle),
			),
		).
		OnClick(onClick)
}

func renderListEmptyState(ctrl *inboxController) {
	hasOverlayFilter := func() bool {
		return ctrl.unreadOnly.Get() ||
			ctrl.sourceFilter.Get() != "" ||
			ctrl.kindFilter.Get() != "" ||
			ctrl.labelFilter.Get() != "" ||
			ctrl.activeSearchQuery.Get() != ""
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
			mygoui.Text(func() string {
				if ctrl.activeSearchQuery.Get() != "" {
					return "未找到匹配事项"
				}
				return "收件箱暂无消息"
			}).Style(
				s.FontSize(15),
				s.FontWeight(s.Semibold),
				s.TextColor(paperSky.TextPrimary),
			)
			mygoui.Text(func() string {
				if q := ctrl.activeSearchQuery.Get(); q != "" {
					return fmt.Sprintf("当前分组与搜索词「%s」下没有匹配的事项。", truncateForPill(q, 24))
				}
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
// Batch selection state is read reactively without placing it in mygoui.For keys.
func renderEntityRow(ctrl *inboxController, item domain.EntityListItem) {
	entityID := item.ID
	headMsgID := item.HeadMessageID
	itemRevision := item.TriageRevision
	isSelected := func() bool { return ctrl.selectedEntityID.Get() == entityID }
	isBatchChecked := func() bool {
		if !ctrl.batchMode.Get() {
			return false
		}
		_, ok := ctrl.batchSelected.Get()[entityID]
		return ok
	}
	triagedUpstreamEnded := item.TriageStatus == domain.TriageStatusTriaged && isTerminalObservedState(item.ObservedState)
	obsStateLabel := formatObservedStateLabel(item.ObservedState)

	mygoui.Row().
		Style(
			s.Width(s.Fill),
			s.Align(s.Start),
			s.Padding(10, 12),
			s.Gap(8),
			s.Radius(paperSky.RadiusSurface),
			s.Hover(s.Background(paperSky.SurfaceSubtle)),
			s.When(isBatchChecked, s.Background(paperSky.AccentSoft)),
			s.When(isSelected, s.Background(paperSky.AccentSoft)),
		).
		Children(func() {
			// Batch checkbox slot (only rendered in batch mode; separate click target from row body)
			mygoui.Show(func() bool { return ctrl.batchMode.Get() }, func() {
				mygoui.Button(func() string {
					if isBatchChecked() {
						return "✓"
					}
					return ""
				}).
					Label("batch-check-"+entityID).
					Disabled(func() bool { return ctrl.isBatchSelectionBlocked() }).
					Style(
						s.Width(18),
						s.Height(18),
						s.Padding(0),
						s.NoShrink(true),
						s.Radius(4),
						s.FontSize(11),
						s.FontWeight(s.Bold),
						s.TextAlign(s.Center),
						s.Background(paperSky.SurfaceElevated),
						s.TextColor(paperSky.SurfaceElevated),
						s.BorderWidth(1),
						s.BorderColor(paperSky.BorderDefault),
						s.Cursor(s.CursorPointer),
						s.When(isBatchChecked,
							s.Background(paperSky.AccentPrimary),
							s.BorderColor(paperSky.AccentPrimary),
							s.TextColor(paperSky.SurfaceElevated),
						),
					).
					OnClick(func() {
						ctrl.ToggleBatchSelectEntity(entityID, itemRevision)
					})
			})

			mygoui.Column().
				Label("entity-row-"+entityID).
				Style(
					s.Grow(1),
					s.Width(0),
					s.Gap(5),
					s.Cursor(s.CursorPointer),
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
		})
}

func renderKindFilterBar(ctrl *inboxController) {
	allActive := func() bool { return ctrl.kindFilter.Get() == "" }
	mygoui.Row().
		Label("kind-filter-bar").
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Gap(6),
			s.Overflow(s.ScrollX),
			s.NoShrink(true),
		).
		ScrollbarAxes(true, false).
		Children(func() {
			mygoui.Button("全部").
				Label("kind-filter-all").
				Style(kindFilterPillStyle(allActive)).
				OnClick(func() {
					ctrl.SetKindFilter("")
				})

			mygoui.For(
				func() []kindFilterOption {
					return ctrl.effectiveKindFilterOptionsReactive()
				},
				func(opt kindFilterOption) string {
					return opt.Kind + "\x00" + opt.Label
				},
				func(opt kindFilterOption) {
					kindKey := opt.Kind
					isActive := func() bool { return ctrl.kindFilter.Get() == kindKey }
					mygoui.Button(opt.Label).
						Label("kind-filter-" + kindKey).
						Style(kindFilterPillStyle(isActive)).
						OnClick(func() {
							ctrl.SetKindFilter(kindKey)
						})
				},
			)
		})
}

func kindFilterPillStyle(active func() bool) s.Attr {
	return s.Of(
		s.FontSize(12),
		s.FontWeight(s.Medium),
		s.Padding(3, 9),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.SurfaceElevated),
		s.TextColor(paperSky.TextSecondary),
		s.BorderWidth(1),
		s.BorderColor(paperSky.BorderDefault),
		s.NoShrink(true),
		s.MaxLines(1),
		s.Hover(s.Background(paperSky.SurfaceSubtle)),
		s.When(active,
			s.Background(paperSky.AccentSoft),
			s.TextColor(paperSky.TextAccent),
			s.BorderColor(paperSky.AccentPrimary),
		),
	)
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
