package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

const maskedMCPTokenDisplay = "••••••••••••••••••••••••••••••••"

type mcpSettingsController struct {
	svc    *application.AppService
	parent *inboxController
	opts   MainViewOptions

	hostInput   *mygoui.Signal[string]
	portInput   *mygoui.Signal[string]
	tokenShown  *mygoui.Signal[bool]
	tokenValue  *mygoui.Signal[string]
	feedbackMsg *mygoui.Signal[string]
	errorMsg    *mygoui.Signal[string]

	rotateConfirmOpen *mygoui.Signal[bool]
	opInFlight        *mygoui.Signal[bool]
	opRunning         atomic.Bool
}

func newMCPSettingsController(svc *application.AppService, parent *inboxController, opts MainViewOptions) *mcpSettingsController {
	return &mcpSettingsController{
		svc:    svc,
		parent: parent,
		opts:   opts,
	}
}

func (m *mcpSettingsController) init() {
	st := m.svc.MCPStatus()
	initHost := st.Host
	if initHost == "" {
		initHost = mcpserver.DefaultHost
	}
	initPort := "0"
	if st.Port > 0 {
		initPort = strconv.Itoa(st.Port)
	}

	m.hostInput = mygoui.NewSignal(initHost)
	m.portInput = mygoui.NewSignal(initPort)
	m.tokenShown = mygoui.NewSignal(false)
	m.tokenValue = mygoui.NewSignal("")
	m.feedbackMsg = mygoui.NewSignal("")
	m.errorMsg = mygoui.NewSignal("")
	m.rotateConfirmOpen = mygoui.NewSignal(false)
	m.opInFlight = mygoui.NewSignal(false)
}

func (m *mcpSettingsController) HideToken() {
	m.tokenShown.Set(false)
	m.tokenValue.Set("")
}

func (m *mcpSettingsController) ToggleRevealToken() {
	m.errorMsg.Set("")
	if m.tokenShown.Peek() {
		m.HideToken()
		return
	}
	tok, err := m.svc.MCP().Token()
	if err != nil {
		m.errorMsg.Set("读取访问令牌失败，请确认外部 MCP 服务已开启。")
		return
	}
	m.tokenValue.Set(tok)
	m.tokenShown.Set(true)
}

func (m *mcpSettingsController) validateHostAndPort() (string, int, error) {
	host := strings.TrimSpace(m.hostInput.Peek())
	if host == "" {
		host = mcpserver.DefaultHost
	}
	switch strings.ToLower(host) {
	case "127.0.0.1", "localhost", "::1", "[::1]":
		if host == "[::1]" {
			host = "::1"
		}
	default:
		return "", 0, fmt.Errorf("已拦截非本地回环地址「%s」：外部 MCP 仅允许监听 127.0.0.1、localhost 或 ::1，禁止暴露到局域网或 0.0.0.0。", host)
	}

	rawPort := strings.TrimSpace(m.portInput.Peek())
	if rawPort == "" {
		return host, 0, nil
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, fmt.Errorf("端口必须为 0（自动分配）或 1–65535 之间的整数")
	}
	return host, port, nil
}

func (m *mcpSettingsController) Enable() {
	if m.parent == nil || m.parent.closed.Load() || !m.opRunning.CompareAndSwap(false, true) {
		return
	}
	m.errorMsg.Set("")
	m.feedbackMsg.Set("")
	host, port, err := m.validateHostAndPort()
	if err != nil {
		m.opRunning.Store(false)
		m.errorMsg.Set(err.Error())
		return
	}
	m.opInFlight.Set(true)
	prev := m.svc.MCPStatus()
	m.parent.asyncInFlight.Add(1)
	m.parent.bgWG.Add(1)
	go func() {
		defer m.parent.bgWG.Done()
		ctx, cancel := context.WithTimeout(m.parent.bgCtx, 5*time.Second)
		defer cancel()
		st, enableErr := m.svc.EnableMCP(ctx, mcpserver.EnableOptions{
			Host: host,
			Port: port,
		})
		if m.parent.closed.Load() {
			m.opRunning.Store(false)
			m.parent.finishAsyncOp()
			return
		}
		m.parent.uiCtx.Post(func() {
			defer m.parent.finishAsyncOp()
			m.opRunning.Store(false)
			m.opInFlight.Set(false)
			if m.parent.closed.Load() {
				return
			}
			if enableErr != nil {
				m.errorMsg.Set("开启外部 MCP 失败：" + sanitizeUserVisibleSummary(enableErr.Error()))
				return
			}
			m.HideToken()
			m.hostInput.Set(st.Host)
			m.portInput.Set(strconv.Itoa(st.Port))
			if prev.Enabled && prev.Endpoint == st.Endpoint && prev.Host == st.Host && prev.Port == st.Port {
				m.feedbackMsg.Set("外部 MCP 服务已在当前地址运行，现有访问令牌保持不变。")
				return
			}
			m.feedbackMsg.Set("外部 MCP 服务已开启，并生成了全新高熵访问令牌。")
		})
		m.parent.notifyAsyncWake()
	}()
}

func (m *mcpSettingsController) Disable() {
	if m.parent == nil || m.parent.closed.Load() || !m.opRunning.CompareAndSwap(false, true) {
		return
	}
	m.opInFlight.Set(true)
	m.errorMsg.Set("")
	m.feedbackMsg.Set("")
	m.parent.asyncInFlight.Add(1)
	m.parent.bgWG.Add(1)
	go func() {
		defer m.parent.bgWG.Done()
		ctx, cancel := context.WithTimeout(m.parent.bgCtx, 5*time.Second)
		defer cancel()
		err := m.svc.DisableMCP(ctx)
		if m.parent.closed.Load() {
			m.opRunning.Store(false)
			m.parent.finishAsyncOp()
			return
		}
		m.parent.uiCtx.Post(func() {
			defer m.parent.finishAsyncOp()
			m.opRunning.Store(false)
			m.opInFlight.Set(false)
			if m.parent.closed.Load() {
				return
			}
			if err != nil {
				m.errorMsg.Set("关闭外部 MCP 失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			m.HideToken()
			m.feedbackMsg.Set("外部 MCP 服务已关闭，所有实时连接与旧会话均已立即终止。")
		})
		m.parent.notifyAsyncWake()
	}()
}

func (m *mcpSettingsController) ToggleEnabled() {
	if m.opRunning.Load() {
		return
	}
	if m.svc.MCPStatus().Enabled {
		m.Disable()
	} else {
		m.Enable()
	}
}

func (m *mcpSettingsController) RequestRotateToken() {
	if m.opRunning.Load() {
		return
	}
	if !m.svc.MCPStatus().Enabled {
		m.errorMsg.Set("请先开启外部 MCP 服务后再轮换令牌")
		return
	}
	m.rotateConfirmOpen.Set(true)
}

func (m *mcpSettingsController) CancelRotateToken() {
	m.rotateConfirmOpen.Set(false)
}

func (m *mcpSettingsController) ConfirmRotateToken() {
	m.rotateConfirmOpen.Set(false)
	if m.parent == nil || m.parent.closed.Load() || !m.opRunning.CompareAndSwap(false, true) {
		return
	}
	m.opInFlight.Set(true)
	m.errorMsg.Set("")
	m.feedbackMsg.Set("")
	m.parent.asyncInFlight.Add(1)
	m.parent.bgWG.Add(1)
	go func() {
		defer m.parent.bgWG.Done()
		ctx, cancel := context.WithTimeout(m.parent.bgCtx, 5*time.Second)
		defer cancel()
		newTok, err := m.svc.RotateMCPToken(ctx)
		if m.parent.closed.Load() {
			m.opRunning.Store(false)
			m.parent.finishAsyncOp()
			return
		}
		m.parent.uiCtx.Post(func() {
			defer m.parent.finishAsyncOp()
			m.opRunning.Store(false)
			m.opInFlight.Set(false)
			if m.parent.closed.Load() {
				return
			}
			if err != nil {
				m.errorMsg.Set("轮换令牌失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			if m.tokenShown.Peek() {
				m.tokenValue.Set(newTok)
			} else {
				m.tokenValue.Set("")
			}
			m.feedbackMsg.Set("令牌已轮换：所有在途连接与旧会话已立即吊销，请更新外部客户端配置。")
		})
		m.parent.notifyAsyncWake()
	}()
}

// BuildClientConfigJSON formats a ready-to-paste external MCP client JSON configuration
// containing the active local loopback endpoint and current Bearer token.
func (m *mcpSettingsController) BuildClientConfigJSON() (string, error) {
	st := m.svc.MCPStatus()
	if !st.Enabled || st.Endpoint == "" {
		return "", fmt.Errorf("外部 MCP 当前未开启")
	}
	tok, err := m.svc.MCP().Token()
	if err != nil {
		return "", fmt.Errorf("无法读取访问令牌")
	}
	payload := map[string]any{
		"mcpServers": map[string]any{
			"postperch": map[string]any{
				"type": "streamable-http",
				"url":  st.Endpoint,
				"headers": map[string]string{
					"Authorization": "Bearer " + tok,
				},
			},
		},
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (m *mcpSettingsController) CopyClientConfig() {
	m.errorMsg.Set("")
	m.feedbackMsg.Set("")
	cfgJSON, err := m.BuildClientConfigJSON()
	if err != nil {
		m.errorMsg.Set("复制配置失败：" + err.Error())
		return
	}
	if err := m.parent.writeClipboardText(cfgJSON); err != nil {
		m.errorMsg.Set("写入剪贴板失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	m.feedbackMsg.Set("已复制外部 MCP 客户端 JSON 配置至剪贴板。")
}

func renderMCPSettingsWorkspace(ctrl *inboxController) {
	mc := ctrl.mcpSettings
	if mc == nil {
		return
	}

	mygoui.Column().
		Label("mcp-settings-workspace").
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceElevated),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			mygoui.ScrollView().
				Label("mcp-settings-scroll").
				Style(s.Grow(1), s.Height(0), s.Width(s.Fill)).
				Children(func() {
					mygoui.Column().
						Style(s.Width(s.Fill), s.Padding(4, 24, 32, 24), s.Gap(20)).
						Children(func() {
							mygoui.Column().Style(s.Width(s.Fill), s.MaxWidth(720), s.Gap(20)).Children(func() {
								// Header + Master Toggle
								mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(10)).Children(func() {
									mygoui.Column().Style(s.Grow(1), s.Width(0), s.Gap(4)).Children(func() {
										mygoui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
											mygoui.Text("MCP 接入").Style(
												s.FontSize(20),
												s.FontWeight(s.Bold),
												s.TextColor(paperSky.TextPrimary),
											)
											mygoui.Text(func() string {
												if ctrl.mcpStatus.Get().Enabled {
													return "监听中"
												}
												return "已关闭"
											}).Style(
												s.FontSize(12),
												s.FontWeight(s.Semibold),
												s.Padding(2, 8),
												s.Radius(paperSky.RadiusControl),
												s.TextColor(paperSky.TextMuted),
												s.Background(paperSky.SurfaceSubtle),
												s.When(func() bool { return ctrl.mcpStatus.Get().Enabled },
													s.TextColor(paperSky.SuccessFg),
													s.Background(paperSky.SuccessBg),
												),
											)
										})
										mygoui.Text("受控本地回环 HTTP 接入，默认关闭。开启后仅供本机授权 AI Agent 按最小权限访问收件箱。").Style(
											s.Width(s.Fill),
											s.FontSize(13),
											s.TextColor(paperSky.TextSecondary),
										)
									})

									mygoui.Button(func() string {
										if ctrl.mcpStatus.Get().Enabled {
											return "关闭外部 MCP"
										}
										return "开启外部 MCP"
									}).
										Label("mcp-toggle-btn").
										Style(
											primaryActionButtonStyle(),
											s.When(func() bool { return ctrl.mcpStatus.Get().Enabled }, dangerCompactButtonStyle()),
										).
										OnClick(mc.ToggleEnabled)
								})

								// Feedback / Error banners
								mygoui.Show(func() bool { return mc.feedbackMsg.Get() != "" }, func() {
									mygoui.Row().
										Label("mcp-feedback-banner").
										Style(
											s.Width(s.Fill),
											s.Padding(10, 12),
											s.Radius(paperSky.RadiusControl),
											s.Background(paperSky.SuccessBg),
										).
										Children(func() {
											mygoui.Text(func() string { return mc.feedbackMsg.Get() }).Style(
												s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.SuccessFg),
											)
										})
								})
								mygoui.Show(func() bool { return mc.errorMsg.Get() != "" }, func() {
									mygoui.Row().
										Label("mcp-error-banner").
										Style(
											s.Width(s.Fill),
											s.Padding(10, 12),
											s.Radius(paperSky.RadiusControl),
											s.Background(paperSky.DangerBg),
										).
										Children(func() {
											mygoui.Text(func() string { return mc.errorMsg.Get() }).Style(
												s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.DangerFg),
											)
										})
								})

								// Section 1: Loopback Listen Address
								mygoui.Column().
									Style(
										s.Width(s.Fill),
										s.Padding(16),
										s.Gap(12),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.SurfaceCanvas),
									).
									Children(func() {
										mygoui.Text("本地回环监听地址").Style(
											s.FontSize(14),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextPrimary),
										)

										mygoui.Show(func() bool { return ctrl.mcpStatus.Get().Enabled }, func() {
											mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
												mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
													mygoui.Text("当前接入地址").Style(s.Width(108), s.NoShrink(true), s.FontSize(12), s.TextColor(paperSky.TextMuted))
													mygoui.Text(func() string { return ctrl.mcpStatus.Get().Endpoint }).Style(
														s.Grow(1), s.Width(0), s.FontSize(13), s.FontFeatures("tnum"), s.FontWeight(s.Medium), s.TextColor(paperSky.TextPrimary),
													)
												})
												mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
													mygoui.Text("活跃会话 / 订阅").Style(s.Width(108), s.NoShrink(true), s.FontSize(12), s.TextColor(paperSky.TextMuted))
													mygoui.Text(func() string {
														st := ctrl.mcpStatus.Get()
														return fmt.Sprintf("%d 个会话 · %d 项订阅", st.ActiveSessions, st.ActiveSubscriptions)
													}).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(paperSky.TextSecondary))
												})
											})
										})

										mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.End), s.Gap(10)).Children(func() {
											mygoui.Column().Style(s.Grow(1), s.MinWidth(180), s.Gap(4)).Children(func() {
												mygoui.Text("回环主机（仅限 127.0.0.1 / localhost / ::1）").Style(
													s.FontSize(12), s.TextColor(paperSky.TextSecondary),
												)
												ti := mygoui.TextInput(mc.hostInput).Placeholder("127.0.0.1")
												ti.Label("mcp-host-input").Style(textFieldStyle(), s.Width(s.Fill))
											})

											mygoui.Column().Style(s.Width(132), s.Gap(4)).Children(func() {
												mygoui.Text("端口（0 为自动）").Style(
													s.FontSize(12), s.TextColor(paperSky.TextSecondary),
												)
												ti := mygoui.TextInput(mc.portInput).Placeholder("0")
												ti.Label("mcp-port-input").Style(textFieldStyle(), s.Width(s.Fill))
											})

											mygoui.Show(func() bool { return ctrl.mcpStatus.Get().Enabled }, func() {
												mygoui.Button("应用新地址").
													Label("mcp-apply-addr-btn").
													Style(secondaryCompactButtonStyle()).
													OnClick(mc.Enable)
											})
										})
									})

								// Section 2: Bearer Token & One-Click Copy Config (when enabled)
								mygoui.Show(func() bool { return ctrl.mcpStatus.Get().Enabled }, func() {
									mygoui.Column().
										Label("mcp-token-section").
										Style(
											s.Width(s.Fill),
											s.Padding(16),
											s.Gap(12),
											s.Radius(paperSky.RadiusSurface),
											s.Background(paperSky.SurfaceCanvas),
										).
										Children(func() {
											mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
												mygoui.Text("高熵 Bearer 访问令牌").Style(
													s.FontSize(14),
													s.FontWeight(s.Semibold),
													s.TextColor(paperSky.TextPrimary),
												)
												mygoui.Text("默认遮罩保护，绝不写入日志或运行诊断。仅在需要核对时临时显示。").Style(
													s.Width(s.Fill),
													s.FontSize(12),
													s.TextColor(paperSky.TextMuted),
												)
											})

											// Masked / Temporarily Revealed Token Strip
											mygoui.Row().
												Style(
													s.Width(s.Fill),
													s.Align(s.Center),
													s.Padding(10, 12),
													s.Gap(8),
													s.Radius(paperSky.RadiusControl),
													s.Background(paperSky.SurfaceElevated),
													s.BorderWidth(1),
													s.BorderColor(paperSky.BorderSubtle),
												).
												Children(func() {
													mygoui.Text(func() string {
														if mc.tokenShown.Get() && mc.tokenValue.Get() != "" {
															return mc.tokenValue.Get()
														}
														return maskedMCPTokenDisplay
													}).
														Label("mcp-token-display").
														Style(
															s.Grow(1),
															s.Width(0),
															s.FontSize(13),
															s.FontFeatures("tnum"),
															s.TextColor(paperSky.TextPrimary),
														)
												})

											mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(8)).Children(func() {
												mygoui.Button(func() string {
													if mc.tokenShown.Get() {
														return "隐藏令牌"
													}
													return "临时显示"
												}).
													Label("mcp-toggle-token-btn").
													Style(secondaryCompactButtonStyle()).
													OnClick(mc.ToggleRevealToken)

												mygoui.Button("一键复制配置").
													Label("mcp-copy-config-btn").
													Style(primaryCompactButtonStyle()).
													OnClick(mc.CopyClientConfig)

												mygoui.Spacer()

												mygoui.Button("轮换令牌").
													Label("mcp-rotate-token-btn").
													Style(dangerCompactButtonStyle()).
													OnClick(mc.RequestRotateToken)
											})
										})
								})

								// Section 3: External AI Agent Permission Boundary Explanation
								mygoui.Column().
									Label("mcp-boundary-section").
									Style(
										s.Width(s.Fill),
										s.Padding(16),
										s.Gap(10),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.SurfaceCanvas),
									).
									Children(func() {
										mygoui.Row().Style(s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
											mygoui.Text("外部 AI Agent 权限边界").Style(
												s.FontSize(14),
												s.FontWeight(s.Semibold),
												s.TextColor(paperSky.TextPrimary),
											)
											mygoui.Text("最小权限白名单 · 5 工具").Style(
												s.FontSize(12),
												s.TextColor(paperSky.AgentFg),
												s.Background(paperSky.AgentBg),
												s.Padding(2, 8),
												s.Radius(paperSky.RadiusControl),
											)
										})

										renderBoundaryLine("允许", "entity_list — 按分组、已读状态、来源、标签或可选 query 关键词只读分页查询收件箱事项列表。", true)
										renderBoundaryLine("允许", "entity_get — 按事项编号只读查看当前分拣状态、最新快照与有界观测时间线。", true)
										renderBoundaryLine("允许", "entity_triage — 唯一写工具，强制以 Agent 身份提交分拣状态、摘要与标签（expected_revision 乐观锁必填，based_on_seq 观测序号校验可选，严格保护人工决定，绝不可覆盖或绕过人工保护）。", true)
										renderBoundaryLine("允许", "message_get — 按观测快照编号只读查看不可变正文、元数据与有界交付摘要（不改动已读状态）。", true)
										renderBoundaryLine("允许", "event_list — 按增量序号只读拉取事项与交付变更事件（含 pruned_through_seq 与 gap_detected 缺口提示），配合收件箱与事件变更订阅。", true)
										renderBoundaryLine("禁止", "不可创建新消息、不可修改已读状态、不可发起或干预任何外发目标交付。", false)
										renderBoundaryLine("隔离", "强制校验本地回环地址、请求来源与高熵 Bearer 令牌；轮换令牌或关闭服务将立即断开在途实时流并吊销旧会话。", false)
									})
							})
						})
				})
		})
}

func renderBoundaryLine(badge, desc string, allowed bool) {
	fg, bg := paperSky.DangerFg, paperSky.DangerBg
	if allowed {
		fg, bg = paperSky.SuccessFg, paperSky.SuccessBg
	} else if badge == "隔离" {
		fg, bg = paperSky.AgentFg, paperSky.AgentBg
	}
	mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(10)).Children(func() {
		mygoui.Text(badge).Style(
			s.FontSize(12),
			s.FontWeight(s.Semibold),
			s.TextColor(fg),
			s.Background(bg),
			s.Padding(2, 8),
			s.Radius(4),
			s.NoShrink(true),
		)
		mygoui.Text(desc).Style(
			s.Grow(1),
			s.Width(0),
			s.FontSize(13),
			s.TextColor(paperSky.TextSecondary),
		)
	})
}

// renderMCPRotateTokenDialog displays a confirmation modal explaining that token rotation
// immediately terminates active SSE connections and revokes all prior sessions.
func renderMCPRotateTokenDialog(ctrl *inboxController) {
	mc := ctrl.mcpSettings
	if mc == nil {
		return
	}

	mygoui.DialogBase(mc.rotateConfirmOpen, func(backdrop, panel mygoui.Element) {
		backdrop.Style(
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(20),
			s.Background(s.RGBA(22, 22, 21, 0.36)),
		)
		panel.
			Label("mcp-rotate-dialog").
			Style(
				s.Width(460),
				s.MaxWidth(s.Fill),
				s.Padding(20),
				s.Gap(12),
				s.Radius(paperSky.RadiusDialog),
				s.Background(paperSky.SurfaceElevated),
				s.BorderWidth(1),
				s.BorderColor(paperSky.BorderDefault),
				s.Shadow(s.BoxShadow{Y: 12, Blur: 32, Color: s.RGBA(22, 22, 21, 0.16)}),
			)

		mygoui.Text("确认轮换外部 MCP 令牌").Style(
			s.FontSize(18),
			s.FontWeight(s.Bold),
			s.TextColor(paperSky.TextPrimary),
		)
		mygoui.Text("轮换将立即生成全新的高熵访问令牌，同时断开所有在途实时事件连接并吊销全部旧会话。已连接的外部 AI Agent 需要更新令牌后方可重新接入。").Style(
			s.Width(s.Fill),
			s.FontSize(13),
			s.TextColor(paperSky.TextSecondary),
		)
		mygoui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8), s.Padding(6, 0, 0, 0)).Children(func() {
			mygoui.Button("取消").
				Label("取消轮换令牌").
				Style(secondaryCompactButtonStyle()).
				OnClick(mc.CancelRotateToken)
			mygoui.Button("确认轮换").
				Label("确认轮换令牌").
				Style(dangerCompactButtonStyle()).
				OnClick(mc.ConfirmRotateToken)
		})
	})
}
