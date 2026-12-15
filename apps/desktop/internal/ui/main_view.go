package ui

import (
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

type threePaneWidths struct {
	Nav    float32
	List   float32
	Detail float32
}

// computeThreePaneWidths enforces self-controlled minimum widths for the three-pane inbox
// layout (docs/specs/desktop.md §6.2):
//   - At 900px narrow window: nav=216, list=312, two 1px dividers=2, detail=370 (>= 350)
//   - At 1280px default window: nav=224, list=352, two 1px dividers=2, detail=702
//   - Guarantees zero horizontal overflow, zero overlap, and zero pane collapse.
func computeThreePaneWidths(windowWidth float32) threePaneWidths {
	const (
		minNav    float32 = 216
		maxNav    float32 = 224
		minList   float32 = 312
		maxList   float32 = 352
		dividers  float32 = 2
		minDetail float32 = 350
	)
	if windowWidth <= 0 {
		windowWidth = defaultWindowWidth
	}

	// Smoothly scale nav [216..224] and list [312..352] between 900px and 1160px.
	t := (windowWidth - 900) / (1160 - 900)
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	nav := roundTo4(minNav + (maxNav-minNav)*t)
	list := roundTo4(minList + (maxList-minList)*t)
	detail := windowWidth - nav - list - dividers

	// Safety clamp if a caller constructs a sub-900px viewport in a test.
	if detail < minDetail {
		deficit := minDetail - detail
		listRoom := list - 260
		if listRoom > 0 {
			take := deficit
			if take > listRoom {
				take = listRoom
			}
			list -= take
			deficit -= take
		}
		if deficit > 0 {
			navRoom := nav - 192
			if navRoom > 0 {
				take := deficit
				if take > navRoom {
					take = navRoom
				}
				nav -= take
			}
		}
		detail = windowWidth - nav - list - dividers
		if detail < 0 {
			detail = 0
		}
	}

	return threePaneWidths{
		Nav:    nav,
		List:   list,
		Detail: detail,
	}
}

func roundTo4(v float32) float32 {
	return float32(int((v+2)/4) * 4)
}

func titleBarBandHeight(uiCtx *mygoui.Context) float32 {
	tb := uiCtx.TitleBar().Get()
	h := tb.Height
	if tb.Bottom > h {
		h = tb.Bottom
	}
	if h < 36 {
		return 36
	}
	return h
}

// NewMainView builds the Paper · Sky PostPerch Desktop native main view wired directly
// to AppService's SQLite inbox store, plugin registry, and post-commit ResourceEventBus.
func NewMainView(svc *application.AppService) func() {
	return NewMainViewWithOptions(svc, MainViewOptions{})
}

// NewMainViewWithOptions builds the Desktop main view with customizable options
// (injectable external URL opener, pagination size, and PR-4b / PR-4c section slots).
func NewMainViewWithOptions(svc *application.AppService, opts MainViewOptions) func() {
	return func() {
		uiCtx := mygoui.Current()
		uiCtx.SetTheme(NewPaperSkyTheme())

		ctrl := newInboxController(svc, uiCtx, opts)
		ctrl.init()

		registerGlobalShortcuts(uiCtx, ctrl)

		mygoui.Row().
			Label("desktop-shell").
			Style(
				s.Width(s.Fill),
				s.Height(s.Fill),
				s.Background(paperSky.SurfaceCanvas),
				s.Overflow(s.Clip),
			).
			Children(func() {
				// Pane 1: Left Navigation Rail (SurfacePanel #f3f2f1)
				renderSidebar(ctrl)

				// 1px vertical subtle divider
				renderSubtleVerticalRule()

				// Right workspace: Inbox (Middle List + Detail) or Extension/Placeholder Section
				mygoui.DynamicOn(
					func() ShellSection { return ctrl.activeSection.Get() },
					func(sec ShellSection) {
						switch sec {
						case SectionInbox:
							renderInboxWorkspace(ctrl)
						case SectionDeliveries:
							if ctrl.opts.DeliveriesView != nil {
								ctrl.opts.DeliveriesView(ctrl.shellContext())
							} else {
								renderDeliveriesWorkspace(ctrl)
							}
						case SectionPlugins:
							if ctrl.opts.PluginsView != nil {
								ctrl.opts.PluginsView(ctrl.shellContext())
							} else {
								renderPluginsPlaceholder(ctrl)
							}
						case SectionMCP:
							if ctrl.opts.MCPSettingsView != nil {
								ctrl.opts.MCPSettingsView(ctrl.shellContext())
							} else {
								renderMCPPlaceholder(ctrl)
							}
						case SectionGeneral:
							if ctrl.opts.GeneralSettingsView != nil {
								ctrl.opts.GeneralSettingsView(ctrl.shellContext())
							} else {
								renderSectionPlaceholder(
									ctrl,
									"通用设置",
									"登录自启、菜单栏常驻与数据目录设置界面将在后续设置模块接入。",
								)
							}
						case SectionDiagnostics:
							if ctrl.opts.DiagnosticsView != nil {
								ctrl.opts.DiagnosticsView(ctrl.shellContext())
							} else {
								renderSectionPlaceholder(
									ctrl,
									"运行诊断",
									"核心运行态与脱敏插件执行诊断视图将在后续设置模块接入。",
								)
							}
						default:
							renderInboxWorkspace(ctrl)
						}
					},
				)
			})

		// Atomic CAS triage_conflict comparison modal
		renderTriageConflictDialog(ctrl)

		// Terminal unknown delivery secondary checkbox confirmation modal
		renderUnknownResendDialog(ctrl)
	}
}

func newMainViewWithHooks(svc *application.AppService, afterSubscribe, afterInitialLoad func()) func() {
	return NewMainViewWithOptions(svc, MainViewOptions{
		afterSubscribe:   afterSubscribe,
		afterInitialLoad: afterInitialLoad,
	})
}

// registerGlobalShortcuts installs single-key and navigation shortcuts strictly guarded
// by FocusTakesText() (F2) so text inputs and Chinese IME composition are never intercepted.
func registerGlobalShortcuts(uiCtx *mygoui.Context, ctrl *inboxController) {
	canFire := func() bool {
		if uiCtx.FocusTakesText() {
			return false
		}
		if ctrl.conflictOpen.Peek() {
			return false
		}
		if ctrl.deliveries != nil && ctrl.deliveries.unknownConfirmOpen.Peek() {
			return false
		}
		return ctrl.activeSection.Peek() == SectionInbox
	}

	mygoui.Shortcut(0, mygoui.KeyJ, func() {
		if canFire() {
			ctrl.SelectAdjacentMessage(1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyDown, func() {
		if canFire() {
			ctrl.SelectAdjacentMessage(1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyK, func() {
		if canFire() {
			ctrl.SelectAdjacentMessage(-1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyUp, func() {
		if canFire() {
			ctrl.SelectAdjacentMessage(-1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyM, func() {
		if canFire() {
			ctrl.ToggleSelectedRead()
		}
	})
	mygoui.Shortcut(0, mygoui.KeyE, func() {
		if canFire() {
			ctrl.FocusTriageEditor()
		}
	})
	mygoui.Shortcut(0, mygoui.Key1, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusTriaged)
		}
	})
	mygoui.Shortcut(0, mygoui.Key2, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusArchived)
		}
	})
	mygoui.Shortcut(0, mygoui.Key3, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusDismissed)
		}
	})
	mygoui.Shortcut(0, mygoui.Key0, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusUntriaged)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyEscape, func() {
		if uiCtx.FocusTakesText() || ctrl.conflictOpen.Peek() {
			return
		}
		if ctrl.deliveries != nil && ctrl.deliveries.unknownConfirmOpen.Peek() {
			ctrl.deliveries.CancelUnknownResend()
			return
		}
		if ctrl.showLabelFilterUI.Peek() {
			ctrl.showLabelFilterUI.Set(false)
			return
		}
		if ctrl.editingLabelIndex.Peek() >= 0 {
			ctrl.CancelEditLabel()
		}
	})
}

func renderSidebar(ctrl *inboxController) {
	version := ctrl.svc.BuildInfo().ProductVersion

	mygoui.Column().
		Label("nav-pane").
		Style(
			s.Width(func() s.Length {
				w := computeThreePaneWidths(ctrl.uiCtx.Size().Get().Width)
				return s.Px(w.Nav)
			}),
			s.NoShrink(true),
			s.Height(s.Fill),
			s.Background(paperSky.SurfacePanel),
			s.Overflow(s.Clip),
		).
		Children(func() {
			// Traffic-light safe area + window drag region (TitleBarHiddenInset)
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			// Brand header
			mygoui.Row().
				Style(
					s.Width(s.Fill),
					s.Align(s.Center),
					s.Padding(0, 16, 16, 16),
					s.Gap(8),
					s.NoShrink(true),
				).
				Children(func() {
					mygoui.Text("PostPerch").Style(
						s.FontSize(18),
						s.FontWeight(s.Bold),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Text("v"+version).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
						s.Background(paperSky.SurfaceSubtle),
						s.Padding(2, 6),
						s.Radius(paperSky.RadiusControl),
					)
				})

			// Scrollable navigation groups separated by 24px whitespace (no decorative horizontal lines)
			mygoui.ScrollView().
				Style(
					s.Grow(1),
					s.Height(0),
					s.Width(s.Fill),
					s.Padding(0, 12, 16, 12),
				).
				Children(func() {
					mygoui.Column().Style(s.Width(s.Fill), s.Gap(24)).Children(func() {
						// Group 1: Inbox 5 Groups
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
							mygoui.Text("收件箱").Style(navSectionHeadingStyle())
							for _, spec := range inboxGroupSpecs {
								g := spec
								isSelected := func() bool {
									return ctrl.activeSection.Get() == SectionInbox && ctrl.activeGroup.Get() == g.ID
								}
								renderNavItem(g.Title, g.ID == GroupAgentDismissed, isSelected, func() {
									ctrl.SelectGroup(g.ID)
								})
							}
						})

						// Group 2: Quick Source Filters
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
							mygoui.Text("快捷来源").Style(navSectionHeadingStyle())
							renderNavItem(
								"全部来源",
								false,
								func() bool {
									return ctrl.activeSection.Get() == SectionInbox && ctrl.sourceFilter.Get() == ""
								},
								func() { ctrl.SetSourceFilter("") },
							)
							mygoui.For(
								func() []sourceOption { return ctrl.sourceOptions.Get() },
								func(opt sourceOption) string { return opt.ID },
								func(opt sourceOption) {
									srcID := opt.ID
									renderNavItem(
										opt.DisplayName,
										false,
										func() bool {
											return ctrl.activeSection.Get() == SectionInbox && ctrl.sourceFilter.Get() == srcID
										},
										func() { ctrl.SetSourceFilter(srcID) },
									)
								},
							)
						})

						// Group 3: Deliveries & Settings (clean extension entries for PR-4b & PR-4c)
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
							mygoui.Text("工作区与设置").Style(navSectionHeadingStyle())
							renderDeliveriesNavItem(ctrl)
							renderSectionNavItem(ctrl, "插件管理", SectionPlugins)
							renderSectionNavItem(ctrl, "MCP 接入", SectionMCP)
							renderSectionNavItem(ctrl, "通用设置", SectionGeneral)
							renderSectionNavItem(ctrl, "运行诊断", SectionDiagnostics)
						})
					})
				})

			// Footer status strip: reactive external MCP badge (zero credentials exposed)
			renderSubtleHorizontalRule()
			mygoui.Row().
				Style(
					s.Width(s.Fill),
					s.Padding(12, 16),
					s.NoShrink(true),
				).
				Children(func() {
					mygoui.Text(func() string {
						return formatMCPStatusBadge(ctrl.mcpStatus.Get())
					}).Style(
						s.FontSize(12),
						s.TextColor(paperSky.AgentFg),
						s.Background(paperSky.AgentBg),
						s.Padding(4, 8),
						s.Radius(paperSky.RadiusControl),
						s.MaxLines(1),
						s.Ellipsis("…"),
					)
				})
		})
}

func renderNavItem(label string, isAgentGroup bool, selected func() bool, onClick func()) {
	mygoui.Row().
		Label("nav-"+label).
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Padding(8, 12),
			s.Gap(8),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceHover)),
			s.When(selected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(onClick).
		Children(func() {
			mygoui.Text(label).Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(13),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
				s.When(selected, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Semibold)),
			)
			if isAgentGroup {
				mygoui.Text("查漏").Style(
					s.FontSize(12),
					s.TextColor(paperSky.AgentFg),
					s.Background(paperSky.AgentBg),
					s.Padding(0, 6),
					s.Radius(paperSky.RadiusControl),
					s.NoShrink(true),
				)
			}
		})
}

func renderSectionNavItem(ctrl *inboxController, label string, sec ShellSection) {
	renderNavItem(
		label,
		false,
		func() bool { return ctrl.activeSection.Get() == sec },
		func() { ctrl.activeSection.Set(sec) },
	)
}

func renderDeliveriesNavItem(ctrl *inboxController) {
	selected := func() bool { return ctrl.activeSection.Get() == SectionDeliveries }
	mygoui.Row().
		Label("nav-交付记录").
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Padding(8, 12),
			s.Gap(8),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceHover)),
			s.When(selected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			ctrl.activeSection.Set(SectionDeliveries)
			if ctrl.deliveries != nil {
				ctrl.deliveries.ReconcilePendingDispatches()
			}
		}).
		Children(func() {
			mygoui.Text("交付记录").Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(13),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
				s.When(selected, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Semibold)),
			)
			mygoui.Show(
				func() bool {
					return ctrl.deliveries != nil && len(ctrl.deliveries.unresolvedPending.Get()) > 0
				},
				func() {
					mygoui.Text("未决").Style(
						s.FontSize(12),
						s.TextColor(paperSky.WarningFg),
						s.Background(paperSky.WarningBg),
						s.Padding(0, 6),
						s.Radius(paperSky.RadiusControl),
						s.NoShrink(true),
					)
				},
			)
		})
}

func navSectionHeadingStyle() s.Attr {
	return s.Of(
		s.FontSize(12),
		s.FontWeight(s.Semibold),
		s.TextColor(paperSky.TextMuted),
		s.Padding(0, 12, 4, 12),
	)
}

func renderInboxWorkspace(ctrl *inboxController) {
	mygoui.Row().
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Overflow(s.Clip),
		).
		Children(func() {
			renderMessageListPane(ctrl)
			renderSubtleVerticalRule()
			renderDetailPane(ctrl)
		})
}

func renderMessageListPane(ctrl *inboxController) {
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

					// Active source filter chip when set
					mygoui.Show(func() bool { return ctrl.sourceFilter.Get() != "" }, func() {
						mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(4)).Children(func() {
							mygoui.Text(func() string { return "来源：" + ctrl.sourceFilter.Get() }).Style(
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

			// List Body: Error / Empty / Scrollable Message List + Keyset "Load More"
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
						func() bool { return len(ctrl.listState.Get().messages) == 0 },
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
											func() []domain.Message { return ctrl.listState.Get().messages },
											func(m domain.Message) string { return m.ID },
											func(m domain.Message) {
												renderMessageRow(ctrl, m)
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
	mygoui.Column().
		Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(20),
			s.Gap(8),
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
				if ctrl.pluginCount.Get() == 0 {
					return "尚未安装来源插件，导入并授权插件后新消息将自动显示在这里。"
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
		})
}

// renderMessageRow draws a flat Paper · Sky list row with zero left colored vertical stripe.
// Selected rows use rounded AccentSoft (#ddecff); unread items show a crisp Sky dot (#1d65bd).
func renderMessageRow(ctrl *inboxController, m domain.Message) {
	msgID := m.ID
	isSelected := func() bool { return ctrl.selectedID.Get() == msgID }

	mygoui.Column().
		Label("msg-row-"+msgID).
		Style(
			s.Width(s.Fill),
			s.Padding(10, 12),
			s.Gap(4),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceSubtle)),
			s.When(isSelected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			ctrl.SelectMessage(msgID)
		}).
		Children(func() {
			// Top line: unread dot + title
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				if m.ReadStatus == domain.ReadStatusUnread {
					mygoui.Box().Style(
						s.Width(8),
						s.Height(8),
						s.Radius(4),
						s.Background(paperSky.AccentPrimary),
						s.NoShrink(true),
					)
				}
				titleWeight := s.Medium
				if m.ReadStatus == domain.ReadStatusUnread {
					titleWeight = s.Semibold
				}
				mygoui.Text(m.Title).Style(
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
			if m.Summary != nil && *m.Summary != "" {
				mygoui.Text(*m.Summary).Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextSecondary),
					s.MaxLines(1),
					s.Ellipsis("…"),
				)
			}

			// Metadata line: source + actor pill (Ink for Agent) + tabular timestamp
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				mygoui.Text(m.SourceID).Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
					s.MaxLines(1),
					s.Ellipsis("…"),
				)
				if m.TriagedBy != nil && *m.TriagedBy == domain.TriageActorAgent {
					mygoui.Text("Agent").Style(
						s.FontSize(12),
						s.TextColor(paperSky.AgentFg),
						s.Background(paperSky.AgentBg),
						s.Padding(0, 6),
						s.Radius(4),
						s.NoShrink(true),
					)
				}
				mygoui.Spacer()
				mygoui.Text(formatCompactTimestamp(m.ReceivedAt)).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
					s.NoShrink(true),
				)
			})
		})
}

func renderPluginsPlaceholder(ctrl *inboxController) {
	renderSectionPlaceholderDynamic(
		ctrl,
		"插件管理",
		func() string {
			n := ctrl.pluginCount.Get()
			if n == 0 {
				return "当前已安装 0 个插件。完整的本地单文件插件导入、静态权限审查、配置与凭据管理界面将在后续设置与插件管理阶段接入。"
			}
			return fmt.Sprintf("当前已安装 %d 个插件实例。完整的插件配置、启停与状态诊断界面将在后续设置与插件管理阶段接入。", n)
		},
	)
}

func renderMCPPlaceholder(ctrl *inboxController) {
	renderSectionPlaceholderDynamic(
		ctrl,
		"MCP 接入",
		func() string {
			st := ctrl.mcpStatus.Get()
			if st.Enabled {
				return "外部 MCP 服务当前已开启。完整的开关控制、令牌轮换与客户端配置复制界面将在后续设置阶段接入。"
			}
			return "外部 MCP 服务默认处于关闭状态。完整的本地回环开关、高熵令牌管理与权限边界说明界面将在后续设置阶段接入。"
		},
	)
}

func renderSectionPlaceholder(ctrl *inboxController, title, desc string) {
	renderSectionPlaceholderDynamic(ctrl, title, func() string { return desc })
}

func renderSectionPlaceholderDynamic(ctrl *inboxController, title string, desc func() string) {
	mygoui.Column().
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceElevated),
		).
		Children(func() {
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)
			mygoui.Column().
				Style(
					s.Grow(1),
					s.Width(s.Fill),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.Padding(32),
					s.Gap(12),
				).
				Children(func() {
					mygoui.Text(title).Style(
						s.FontSize(20),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Text(desc).Style(
						s.FontSize(14),
						s.TextColor(paperSky.TextSecondary),
						s.MaxWidth(460),
						s.TextAlign(s.Center),
					)
					mygoui.Button("返回收件箱").
						Style(secondaryCompactButtonStyle()).
						OnClick(func() {
							ctrl.activeSection.Set(SectionInbox)
						})
				})
		})
}

func renderSubtleVerticalRule() {
	mygoui.Box().Style(
		s.Width(1),
		s.Height(s.Fill),
		s.Background(paperSky.BorderSubtle),
		s.NoShrink(true),
	)
}

func formatCompactTimestamp(utc string) string {
	// Format "2026-12-15T15:20:49.000Z" -> "12-15 15:20" for crisp scannable list rows.
	if len(utc) >= 16 && utc[10] == 'T' {
		return utc[5:10] + " " + utc[11:16]
	}
	return utc
}

func truncateForPill(raw string, maxRunes int) string {
	oneLine := strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " ")
	runes := []rune(oneLine)
	if len(runes) <= maxRunes {
		return oneLine
	}
	return string(runes[:maxRunes]) + "…"
}
