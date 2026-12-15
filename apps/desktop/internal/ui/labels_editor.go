package ui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

// labelInspection describes whitespace and newline properties of a raw label
// so the UI can distinguish real newlines and leading/trailing spaces with
// dedicated styled badges rather than substituting characters like '↵' that
// could be confused with literal characters in the label text.
type labelInspection struct {
	Raw            string
	LeadingSpaces  int
	TrailingSpaces int
	NewlineCount   int
	RuneCount      int
	ByteCount      int
	HasComma       bool
}

func inspectLosslessLabel(raw string) labelInspection {
	info := labelInspection{
		Raw:       raw,
		RuneCount: utf8.RuneCountInString(raw),
		ByteCount: len(raw),
		HasComma:  strings.Contains(raw, ",") || strings.Contains(raw, "，"),
	}
	for _, r := range raw {
		if r == ' ' || r == '\t' {
			info.LeadingSpaces++
		} else {
			break
		}
	}
	runes := []rune(raw)
	for i := len(runes) - 1; i >= 0; i-- {
		if runes[i] == ' ' || runes[i] == '\t' {
			info.TrailingSpaces++
		} else {
			break
		}
	}
	// Count actual line breaks (\r\n counts as 1; standalone \n or \r counts as 1).
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\r' {
			info.NewlineCount++
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i++
			}
		} else if raw[i] == '\n' {
			info.NewlineCount++
		}
	}
	return info
}

func (li labelInspection) HasSpecialFormatting() bool {
	return li.LeadingSpaces > 0 || li.TrailingSpaces > 0 || li.NewlineCount > 0
}

func (li labelInspection) MetaSummary() string {
	parts := []string{fmt.Sprintf("%d 字符", li.RuneCount)}
	if li.LeadingSpaces > 0 {
		parts = append(parts, fmt.Sprintf("前导空格×%d", li.LeadingSpaces))
	}
	if li.TrailingSpaces > 0 {
		parts = append(parts, fmt.Sprintf("尾随空格×%d", li.TrailingSpaces))
	}
	if li.NewlineCount > 0 {
		parts = append(parts, fmt.Sprintf("换行×%d", li.NewlineCount))
	}
	if li.HasComma {
		parts = append(parts, "含逗号")
	}
	return strings.Join(parts, " · ")
}

// labelLines splits raw on actual line breaks without trimming or altering spaces.
func labelLines(raw string) []string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return strings.Split(normalized, "\n")
}

// renderLosslessLabelChip displays a read-only lossless label pill. Real newlines and
// leading/trailing spaces are called out with distinct micro-badges so they can never
// be confused with literal characters such as '↵'.
func renderLosslessLabelChip(raw string, compact bool, onClick func()) {
	info := inspectLosslessLabel(raw)
	chipStyle := s.Of(
		s.Direction(s.Horizontal),
		s.Align(s.Center),
		s.Wrap(true),
		s.Gap(4),
		s.Padding(4, 8),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.SurfaceSubtle),
		s.BorderWidth(1),
		s.BorderColor(paperSky.BorderSubtle),
		s.MaxWidth(s.Fill),
	)
	if onClick != nil {
		chipStyle = s.Of(
			chipStyle,
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.AccentSoft), s.BorderColor(paperSky.AccentPrimary)),
		)
	}

	chip := mygoui.Row().Style(chipStyle)
	if onClick != nil {
		chip.OnClick(onClick)
	}
	chip.Children(func() {
		if info.LeadingSpaces > 0 {
			renderWhitespaceBadge(fmt.Sprintf("前空×%d", info.LeadingSpaces))
		}
		if info.NewlineCount > 0 && !compact {
			mygoui.Column().Style(s.Gap(2), s.MaxWidth(s.Fill)).Children(func() {
				lines := labelLines(raw)
				for idx, line := range lines {
					mygoui.Row().Style(s.Align(s.Center), s.Gap(4), s.MaxWidth(s.Fill)).Children(func() {
						if idx > 0 {
							renderNewlineBadge("换行")
						}
						mygoui.Text(line).PreserveSpaces().Style(
							s.FontSize(12),
							s.TextColor(paperSky.TextPrimary),
						)
					})
				}
			})
		} else {
			display := raw
			if info.NewlineCount > 0 {
				lines := labelLines(raw)
				display = lines[0]
			}
			t := mygoui.Text(display).PreserveSpaces().Style(
				s.FontSize(12),
				s.TextColor(paperSky.TextPrimary),
				s.MaxLines(1),
				s.Ellipsis("…"),
			)
			_ = t
			if info.NewlineCount > 0 {
				renderNewlineBadge(fmt.Sprintf("换行×%d", info.NewlineCount))
			}
		}
		if info.TrailingSpaces > 0 {
			renderWhitespaceBadge(fmt.Sprintf("尾空×%d", info.TrailingSpaces))
		}
	})
}

func renderWhitespaceBadge(label string) {
	mygoui.Text(label).Style(
		s.FontSize(12),
		s.FontFeatures("tnum"),
		s.TextColor(paperSky.WarningFg),
		s.Background(paperSky.WarningBg),
		s.Padding(0, 4),
		s.Radius(4),
		s.NoShrink(true),
	)
}

func renderNewlineBadge(label string) {
	mygoui.Text(label).Style(
		s.FontSize(12),
		s.FontFeatures("tnum"),
		s.TextColor(paperSky.TextAccent),
		s.Background(paperSky.AccentSoft),
		s.Padding(0, 4),
		s.Radius(4),
		s.NoShrink(true),
	)
}

type indexedLabel struct {
	Index int
	Value string
}

// renderLosslessLabelEditor renders the lossless per-label editor (F3).
// It intentionally avoids TokenField, TrimSpace, and comma splitting so labels
// containing ',', '，', '\n', or leading/trailing spaces are preserved byte-for-byte.
func renderLosslessLabelEditor(ctrl *inboxController) {
	mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
		mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			mygoui.Text("标签（无损保留原值）").Style(
				s.FontSize(12),
				s.FontWeight(s.Semibold),
				s.TextColor(paperSky.TextSecondary),
			)
			mygoui.Text(func() string {
				return fmt.Sprintf("%d 个", len(ctrl.editorLabels.Get()))
			}).Style(
				s.FontSize(12),
				s.FontFeatures("tnum"),
				s.TextColor(paperSky.TextMuted),
			)
			mygoui.Spacer()
			mygoui.Show(func() bool { return ctrl.editorLabelsDirty.Get() }, func() {
				mygoui.Text("已修改").Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextAccent),
					s.Background(paperSky.AccentSoft),
					s.Padding(2, 8),
					s.Radius(paperSky.RadiusControl),
				)
			})
		})

		// Add new lossless label (multi-line TextArea so Enter keeps real '\n'; never trims or splits on comma).
		// Placed at the top of the label editor so it stays immediately reachable even with many long labels.
		mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8)).Children(func() {
				ta := mygoui.TextArea(ctrl.newLabelInput).
					Placeholder("输入完整标签（保留空格、逗号与换行）").
					Lines(1, 2).
					OnChange(ctrl.OnNewLabelInputChanged).
					OnSubmit(func() {
						ctrl.AddDraftLabel(ctrl.newLabelInput.Peek())
					})
				ta.Label("新增标签输入").Style(
					s.Grow(1),
					s.Width(0),
					s.MinHeight(36),
					s.Height(36),
					s.FontSize(13),
					s.Padding(6, 10),
					s.Radius(paperSky.RadiusControl),
					s.Background(paperSky.SurfaceElevated),
					s.BorderWidth(1),
					s.BorderColor(paperSky.BorderDefault),
					s.TextColor(paperSky.TextPrimary),
				)

				mygoui.Button("添加标签").
					Style(
						s.NoShrink(true),
						s.FontSize(12),
						s.FontWeight(s.Medium),
						s.Padding(6, 12),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SurfaceSubtle),
						s.TextColor(paperSky.TextPrimary),
						s.BorderWidth(1),
						s.BorderColor(paperSky.BorderDefault),
						s.Hover(s.Background(paperSky.SurfaceHover)),
					).
					OnClick(func() {
						ctrl.AddDraftLabel(ctrl.newLabelInput.Peek())
					})
			})

			mygoui.Show(func() bool { return ctrl.labelError.Get() != "" }, func() {
				mygoui.Text(func() string { return ctrl.labelError.Get() }).Style(
					s.FontSize(12),
					s.TextColor(paperSky.DangerFg),
					s.Background(paperSky.DangerBg),
					s.Padding(4, 8),
					s.Radius(paperSky.RadiusControl),
				)
			})
		})

		// Orphaned inline label recovery card (R2): shown when the server removed the label
		// being edited while NewLabelInput may independently hold another draft.
		mygoui.Show(func() bool { return ctrl.editingLabelOrphaned.Get() }, func() {
			mygoui.Column().
				Label("orphaned-label-recovery").
				Style(
					s.Width(s.Fill),
					s.Padding(8, 12),
					s.Gap(6),
					s.Radius(paperSky.RadiusSurface),
					s.Background(paperSky.WarningBg),
					s.BorderWidth(1),
					s.BorderColor(paperSky.BorderDefault),
				).
				Children(func() {
					mygoui.Text(func() string {
						return "原标签已在后台被移除，已保留你的修改（原值：" + ctrl.orphanedLabelOrig.Get() + "）"
					}).PreserveSpaces().Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.WarningFg),
					)
					orphanArea := mygoui.TextArea(ctrl.orphanedLabelText).
						Lines(1, 3).
						OnChange(ctrl.OnOrphanedLabelTextChanged).
						OnSubmit(func() {
							ctrl.SaveOrphanedLabelAsNew()
						})
					orphanArea.Label("待恢复标签编辑").Style(
						s.Width(s.Fill),
						s.MinHeight(36),
						s.Height(36),
						s.FontSize(13),
						s.Padding(6, 10),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SurfaceElevated),
						s.BorderWidth(1),
						s.BorderColor(paperSky.BorderStrong),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
						mygoui.Button("放弃修改").
							Style(secondaryCompactButtonStyle()).
							OnClick(ctrl.DiscardOrphanedLabelEdit)
						mygoui.Button("另存为新标签").
							Style(primaryCompactButtonStyle()).
							OnClick(func() {
								ctrl.SaveOrphanedLabelAsNew()
							})
					})
				})
		})

		// Existing labels list (one row per exact label, safe wrapping at 900px width)
		mygoui.Show(
			func() bool { return len(ctrl.editorLabels.Get()) == 0 },
			func() {
				mygoui.Text("暂无标签").Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
				)
			},
			func() {
				mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
					mygoui.For(
						func() []indexedLabel {
							raw := ctrl.editorLabels.Get()
							out := make([]indexedLabel, len(raw))
							for i, v := range raw {
								out[i] = indexedLabel{Index: i, Value: v}
							}
							return out
						},
						func(item indexedLabel) string {
							return fmt.Sprintf("%d:%s", item.Index, item.Value)
						},
						func(item indexedLabel) {
							renderEditableLabelRow(ctrl, item.Index, item.Value)
						},
					)
				})
			},
		)
	})
}

func renderEditableLabelRow(ctrl *inboxController, idx int, raw string) {
	info := inspectLosslessLabel(raw)
	isEditing := func() bool { return ctrl.editingLabelIndex.Get() == idx }

	mygoui.Column().Style(
		s.Width(s.Fill),
		s.Padding(8, 12),
		s.Gap(8),
		s.Radius(paperSky.RadiusSurface),
		s.Background(paperSky.SurfaceCanvas),
		s.BorderWidth(1),
		s.BorderColor(paperSky.BorderSubtle),
	).Children(func() {
		mygoui.Show(
			isEditing,
			func() {
				// Inline raw-value editor for exact inspection & lossless modification
				mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
					mygoui.Text(func() string {
						live := inspectLosslessLabel(ctrl.editingLabelText.Get())
						return "编辑标签原值 · " + live.MetaSummary()
					}).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)
					editArea := mygoui.TextArea(ctrl.editingLabelText).
						Lines(1, 4).
						OnChange(ctrl.OnEditingLabelTextChanged).
						OnSubmit(func() {
							ctrl.SaveEditLabel(idx, ctrl.editingLabelText.Peek())
						})
					editArea.Label(fmt.Sprintf("编辑标签-%d", idx)).Style(
						s.Width(s.Fill),
						s.FontSize(13),
						s.Padding(8, 10),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SurfaceElevated),
						s.BorderWidth(1),
						s.BorderColor(paperSky.BorderStrong),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Justify(s.End)).Children(func() {
						mygoui.Button("取消").
							Style(secondaryCompactButtonStyle()).
							OnClick(ctrl.CancelEditLabel)
						mygoui.Button("保存标签").
							Style(primaryCompactButtonStyle()).
							OnClick(func() {
								ctrl.SaveEditLabel(idx, ctrl.editingLabelText.Peek())
							})
					})
				})
			},
			func() {
				// Display row: wraps cleanly even for 200-char unbroken labels at 900px width
				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8)).Children(func() {
					mygoui.Column().Style(s.Grow(1), s.Width(0), s.Gap(4)).Children(func() {
						if info.NewlineCount > 0 {
							lines := labelLines(raw)
							for lineIdx, line := range lines {
								mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(4)).Children(func() {
									if lineIdx == 0 && info.LeadingSpaces > 0 {
										renderWhitespaceBadge(fmt.Sprintf("前空×%d", info.LeadingSpaces))
									}
									if lineIdx > 0 {
										renderNewlineBadge("换行")
									}
									mygoui.Text(line).PreserveSpaces().Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(13),
										s.TextColor(paperSky.TextPrimary),
									)
									if lineIdx == len(lines)-1 && info.TrailingSpaces > 0 {
										renderWhitespaceBadge(fmt.Sprintf("尾空×%d", info.TrailingSpaces))
									}
								})
							}
						} else {
							mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Wrap(true), s.Gap(4)).Children(func() {
								if info.LeadingSpaces > 0 {
									renderWhitespaceBadge(fmt.Sprintf("前空×%d", info.LeadingSpaces))
								}
								mygoui.Text(raw).PreserveSpaces().Style(
									s.Grow(1),
									s.Width(0),
									s.FontSize(13),
									s.TextColor(paperSky.TextPrimary),
								)
								if info.TrailingSpaces > 0 {
									renderWhitespaceBadge(fmt.Sprintf("尾空×%d", info.TrailingSpaces))
								}
							})
						}

						if info.HasSpecialFormatting() || info.HasComma || info.RuneCount > 40 {
							mygoui.Text(info.MetaSummary()).Style(
								s.FontSize(12),
								s.FontFeatures("tnum"),
								s.TextColor(paperSky.TextMuted),
							)
						}
					})

					mygoui.Row().Style(s.NoShrink(true), s.Gap(4)).Children(func() {
						mygoui.Button("编辑").
							Label(fmt.Sprintf("编辑标签 %d", idx)).
							Style(subtleTinyButtonStyle()).
							OnClick(func() { ctrl.StartEditLabel(idx) })
						mygoui.Button("删除").
							Label(fmt.Sprintf("删除标签 %d", idx)).
							Style(dangerTinyButtonStyle()).
							OnClick(func() { ctrl.RemoveDraftLabel(idx) })
					})
				})
			},
		)
	})
}

func primaryCompactButtonStyle() s.Attr {
	return s.Of(
		s.NoShrink(true),
		s.FontSize(12),
		s.FontWeight(s.Medium),
		s.Padding(6, 12),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.AccentPrimary),
		s.TextColor(paperSky.AccentContrast),
		s.Hover(s.Background(paperSky.AccentHover)),
		s.Pressed(s.Background(paperSky.AccentPressed)),
	)
}

func secondaryCompactButtonStyle() s.Attr {
	return s.Of(
		s.NoShrink(true),
		s.FontSize(12),
		s.FontWeight(s.Medium),
		s.Padding(6, 12),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.SurfaceElevated),
		s.TextColor(paperSky.TextPrimary),
		s.BorderWidth(1),
		s.BorderColor(paperSky.BorderDefault),
		s.Hover(s.Background(paperSky.SurfaceSubtle)),
	)
}

func subtleTinyButtonStyle() s.Attr {
	return s.Of(
		s.NoShrink(true),
		s.FontSize(12),
		s.Padding(4, 8),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.SurfaceSubtle),
		s.TextColor(paperSky.TextSecondary),
		s.Hover(s.Background(paperSky.SurfaceHover), s.TextColor(paperSky.TextPrimary)),
	)
}

func dangerTinyButtonStyle() s.Attr {
	return s.Of(
		s.NoShrink(true),
		s.FontSize(12),
		s.Padding(4, 8),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.DangerBg),
		s.TextColor(paperSky.DangerFg),
		s.Hover(s.Background(paperSky.DangerFg), s.TextColor(paperSky.AccentContrast)),
	)
}
