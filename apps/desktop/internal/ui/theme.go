package ui

import (
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

// PaperSkyTokens defines the standalone Paper · Sky light-only design tokens
// specified in docs/specs/desktop.md §6.1. It never depends on MyGo's default LightTheme
// and contains zero purple hues anywhere in the palette.
type PaperSkyTokens struct {
	SurfaceCanvas   s.Color
	SurfacePanel    s.Color
	SurfaceElevated s.Color
	SurfaceSubtle   s.Color
	SurfaceHover    s.Color
	SurfacePressed  s.Color

	TextPrimary   s.Color
	TextSecondary s.Color
	TextMuted     s.Color

	BorderSubtle  s.Color
	BorderDefault s.Color
	BorderStrong  s.Color

	AccentPrimary  s.Color
	AccentHover    s.Color
	AccentPressed  s.Color
	AccentContrast s.Color
	AccentSoft     s.Color
	TextAccent     s.Color

	AgentBg s.Color
	AgentFg s.Color

	SuccessFg s.Color
	SuccessBg s.Color
	WarningFg s.Color
	WarningBg s.Color
	DangerFg  s.Color
	DangerBg  s.Color

	SelectionBg s.Color
	FocusRing   s.Color
	Scrollbar   s.Color

	SpaceUnit     float32
	FontSizeMin   float32
	FontSizeBody  float32
	LineHeight    float32
	RadiusControl float32
	RadiusSurface float32
	RadiusDialog  float32
}

// DefaultPaperSkyTokens returns the canonical Paper · Sky token set.
func DefaultPaperSkyTokens() PaperSkyTokens {
	return PaperSkyTokens{
		SurfaceCanvas:   s.Hex("#f8f8f7"),
		SurfacePanel:    s.Hex("#f3f2f1"),
		SurfaceElevated: s.Hex("#fdfcfb"),
		SurfaceSubtle:   s.Hex("#eeeeed"),
		SurfaceHover:    s.Hex("#e7e6e4"),
		SurfacePressed:  s.Hex("#dfdedb"),

		TextPrimary:   s.Hex("#161615"),
		TextSecondary: s.Hex("#4e4d4b"),
		TextMuted:     s.Hex("#646361"),

		BorderSubtle:  s.RGBA(22, 22, 21, 0.10),
		BorderDefault: s.RGBA(22, 22, 21, 0.16),
		BorderStrong:  s.Hex("#85837f"),

		AccentPrimary:  s.Hex("#1d65bd"),
		AccentHover:    s.Hex("#19519a"),
		AccentPressed:  s.Hex("#14427d"),
		AccentContrast: s.Hex("#fdfcfb"),
		AccentSoft:     s.Hex("#ddecff"),
		TextAccent:     s.Hex("#19519a"),

		AgentBg: s.Hex("#e9ecef"),
		AgentFg: s.Hex("#303642"),

		SuccessFg: s.Hex("#16764f"),
		SuccessBg: s.Hex("#edfdf4"),
		WarningFg: s.Hex("#a76107"),
		WarningBg: s.Hex("#fff8e8"),
		DangerFg:  s.Hex("#9f2443"),
		DangerBg:  s.Hex("#fff0f3"),

		SelectionBg: s.RGBA(29, 101, 189, 0.22),
		FocusRing:   s.RGBA(29, 101, 189, 0.50),
		Scrollbar:   s.RGBA(22, 22, 21, 0.24),

		SpaceUnit:     4,
		FontSizeMin:   12,
		FontSizeBody:  14,
		LineHeight:    24,
		RadiusControl: 8,
		RadiusSurface: 10,
		RadiusDialog:  16,
	}
}

var paperSky = DefaultPaperSkyTokens()

// NewPaperSkyTheme constructs a standalone *mygoui.Theme directly from PaperSkyTokens
// without inheriting or mutating MyGo's default LightTheme.
func NewPaperSkyTheme() *mygoui.Theme {
	t := DefaultPaperSkyTokens()
	return &mygoui.Theme{
		Dark:            false,
		Background:      t.SurfaceCanvas,
		Surface:         t.SurfaceElevated,
		SurfaceHover:    t.SurfaceHover,
		SurfacePressed:  t.SurfacePressed,
		Border:          t.BorderDefault,
		BorderStrong:    t.BorderStrong,
		Text:            t.TextPrimary,
		TextMuted:       t.TextMuted,
		Accent:          t.AccentPrimary,
		AccentHover:     t.AccentHover,
		AccentPressed:   t.AccentPressed,
		AccentText:      t.AccentContrast,
		InactiveAccent:  t.TextMuted,
		Danger:          t.DangerFg,
		Warning:         t.WarningFg,
		Success:         t.SuccessFg,
		Selection:       t.SelectionBg,
		Focus:           t.FocusRing,
		FocusRingWidth:  2,
		FocusRingOffset: 1,
		Scrollbar:       t.Scrollbar,
		ScrollbarWidth:  6,
		Inverse:         t.TextPrimary,
		InverseText:     t.SurfaceElevated,
		Radius:          t.RadiusControl,
		FontSize:        t.FontSizeBody,
		Spacing:         t.SpaceUnit,
	}
}
