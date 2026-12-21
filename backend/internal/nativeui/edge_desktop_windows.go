package nativeui

import (
	"embed"
	"unsafe"
)

//go:embed assets/edge-tray/*.png
var edgeTrayArtwork embed.FS

const edgeHeader TrayButtonKind = 3

const (
	edgeTrayWidth    = 240
	edgeTrayHeight   = 227
	edgeTrayInset    = 8
	edgeTrayRow      = 36
	edgeMenuTop      = 110
	edgeSubmenuWidth = 240
	edgeSubmenuGap   = 8
	edgeLockIcon     = "\ue72e" // Segoe MDL2 Assets
	edgeHealthy      = 0x52921a
	edgeWarning      = 0x3e98b5
	TrayAmber        = 0x0786cf
)

type EdgeTrayActions struct {
	Open, Restart, Settings, Connect, AccessPassword, Update, Quit int
}

type EdgeTrayState struct {
	Status                                string
	Color                                 uint32
	ShowRestart, CanRestart, CanOpen      bool
	CanQuit, CanAccessPassword            bool
	Cloud, Connection, Workspace, Version string
	CloudColor                            uint32
	CloudBound, CloudConnected            bool
	Checking, CanConnect, CanUpdate       bool
}

type EdgeTray struct {
	*Window
	status, cloud, restart, open, settings, quit Control
	submenu                                      *Window
	connection, accessPassword, divider, update  Control
	lastState                                    EdgeTrayState
	language                                     string
}

func NewEdgeTray(title, className, iconPath, language string, ids EdgeTrayActions) (*EdgeTray, error) {
	const smallRoundedCorners = 3
	w, err := newTrayFlyout(title, className, iconPath, edgeTrayWidth, edgeTrayHeight, smallRoundedCorners)
	if err != nil {
		return nil, err
	}
	t := func(key string) string { return Text(language, key) }
	const content = edgeTrayWidth - 2*edgeTrayInset
	w.ManagerIcon(16, 19, 24)
	w.ManagerLabel(title, 53, 21, 87, 23, 17, true, BISInk, White)
	status := w.edgeStatusLabel(edgeHeader, 138, 19, 86, 24)
	w.theme.styles[status.Handle].tray.subtitleFont = w.trayFont(11, windowsUIFont)
	cloud := w.TrayButton("", ids.Connect, TrayStatus, "", 17, 61, edgeTrayWidth-34, 30)
	w.Style(cloud, 12, false, BISInk, White)
	w.theme.styles[cloud.Handle].tray.flat = true
	restart := w.flatTrayButton(t("tray_restart"), ids.Restart, "restart", edgeTrayInset, edgeMenuTop+edgeTrayRow, content, edgeTrayRow)
	w.Tint(restart, edgeWarning)
	restart.Visible(false)
	divider := w.Label("", 13, 103, edgeTrayWidth-26, 1)
	w.theme.styles[divider.Handle] = controlStyle{background: BISBorder}
	open := w.flatTrayButton(t("open_platform"), ids.Open, "monitor", edgeTrayInset, edgeMenuTop, content, edgeTrayRow)
	settings := w.flatTrayButton(t("tray_settings"), ids.Settings, "settings", edgeTrayInset, edgeMenuTop+edgeTrayRow, content, edgeTrayRow)
	w.SetTrayBadge(settings, "chevron")
	quit := w.flatTrayButton(t("tray_quit"), ids.Quit, "power", edgeTrayInset, edgeMenuTop+2*edgeTrayRow, content, edgeTrayRow)
	submenu, err := newTrayFlyout(title, className+"-submenu", iconPath, edgeSubmenuWidth, 121+edgeTrayRow, smallRoundedCorners)
	if err != nil {
		w.Destroy()
		return nil, err
	}
	connection := submenu.flatTrayButton(t("settings_connect_cloud"), ids.Connect, "unplug", 8, 8, edgeSubmenuWidth-16, 44)
	accessPassword := submenu.flatTrayButton(t("tray_access_password"), ids.AccessPassword, edgeLockIcon, 8, 52, edgeSubmenuWidth-16, edgeTrayRow)
	line := submenu.Label("", 16, 57+edgeTrayRow, edgeSubmenuWidth-32, 1)
	submenu.theme.styles[line.Handle] = controlStyle{background: BISBorder}
	update := submenu.flatTrayButton(t("tray_update"), ids.Update, "refresh", 8, 62+edgeTrayRow, edgeSubmenuWidth-16, 51)
	for _, control := range []Control{connection, accessPassword, update} {
		submenu.Style(control, 12, false, BISInk, White)
		submenu.theme.styles[control.Handle].tray.subtitleFont = submenu.trayFont(11, windowsUIFont)
	}
	c := &EdgeTray{Window: w, status: status, cloud: cloud, restart: restart, open: open, settings: settings, quit: quit,
		submenu: submenu, connection: connection, accessPassword: accessPassword, divider: line, update: update, language: language}
	w.OnDeactivate, submenu.OnDeactivate = nil, nil
	w.OnClose, submenu.OnClose = c.Hide, c.Hide
	w.OnContextMenu = func() {
		w.RefreshTrayHover()
		if w.theme.styles[settings.Handle].tray.hover {
			c.ShowSettings()
		}
	}
	submenu.OnCommand = func(id int) {
		c.Hide()
		if w.OnCommand != nil {
			w.OnCommand(id)
		}
	}
	submenu.OnTick = submenu.RefreshTrayHover
	w.OnTick = func() {
		w.RefreshTrayHover()
		if !w.Visible() {
			c.hideSettings()
			return
		}
		active, _, _ := user32.NewProc("GetForegroundWindow").Call()
		if active != w.Handle && active != submenu.Handle {
			c.Hide()
			return
		}
		if w.theme.styles[settings.Handle].tray.hover {
			c.ShowSettings()
		} else {
			for handle, style := range w.theme.styles {
				if handle != settings.Handle && style.tray != nil && style.tray.hover {
					c.hideSettings()
					break
				}
			}
		}
	}
	return c, nil
}

func (c *EdgeTray) Render(s EdgeTrayState) {
	if c.lastState == s {
		return
	}
	c.lastState = s
	c.status.SetText(s.Status)
	c.Tint(c.status, edgeStatusColor(s.Color))
	statusStyle := c.theme.styles[c.status.Handle].tray
	switch s.Color {
	case TrayGreen:
		statusStyle.icon = "ready-dot"
		if s.CloudConnected {
			statusStyle.icon = "active-dot"
		}
	case TrayAmber:
		statusStyle.icon = "issue-dot"
	default:
		statusStyle.icon = ""
	}
	invalidateTrayControl(c.status.Handle)
	c.cloud.SetText(s.Cloud)
	c.cloud.Enable(s.CanConnect)
	cloudText := BISInk
	if !s.CloudBound && s.CloudColor == Muted {
		cloudText = BISMuted
	}
	c.Tint(c.cloud, cloudText)
	cloudStyle := c.theme.styles[c.cloud.Handle].tray
	cloudStyle.statusColor = edgeStatusColor(s.CloudColor)
	cloudStyle.icon = "network-idle"
	if s.CloudConnected {
		cloudStyle.icon = "network-online"
	}
	invalidateTrayControl(c.cloud.Handle)
	extra := 0
	if s.ShowRestart {
		extra = edgeTrayRow
	}
	c.SizeTray(edgeTrayWidth, edgeTrayHeight+extra)
	c.PlaceTrayControl(c.settings, edgeTrayInset, edgeMenuTop+edgeTrayRow+extra, edgeTrayWidth-2*edgeTrayInset, edgeTrayRow)
	c.PlaceTrayControl(c.quit, edgeTrayInset, edgeMenuTop+2*edgeTrayRow+extra, edgeTrayWidth-2*edgeTrayInset, edgeTrayRow)
	c.restart.Visible(s.ShowRestart)
	c.restart.Enable(s.CanRestart)
	c.open.Enable(s.CanOpen)
	c.quit.Enable(s.CanQuit)
	c.submenu.SetTrayStatusButton(c.connection, s.Connection, s.Workspace, s.CloudColor)
	connectionIcon := "unplug"
	if s.CloudBound {
		connectionIcon = "plug"
	}
	c.submenu.SetTrayIcon(c.connection, connectionIcon)
	connectionHeight := 44
	if s.Workspace != "" {
		connectionHeight = 50
	}
	sideVisible := c.submenu.Visible()
	settingsHeight := connectionHeight + edgeTrayRow
	c.submenu.SizeTray(edgeSubmenuWidth, settingsHeight+77)
	c.submenu.PlaceTrayControl(c.connection, 8, 8, edgeSubmenuWidth-16, connectionHeight)
	c.submenu.PlaceTrayControl(c.accessPassword, 8, connectionHeight+8, edgeSubmenuWidth-16, edgeTrayRow)
	c.submenu.PlaceTrayControl(c.divider, 16, settingsHeight+13, edgeSubmenuWidth-32, 1)
	c.submenu.PlaceTrayControl(c.update, 8, settingsHeight+18, edgeSubmenuWidth-16, 51)
	if sideVisible {
		c.submenu.Hide()
		c.ShowSettings()
	}
	c.connection.Enable(s.CanConnect)
	c.accessPassword.Enable(s.CanAccessPassword)
	update := Text(c.language, "tray_update")
	if s.Checking {
		update = Text(c.language, "tray_checking")
	}
	c.submenu.SetTrayStatusButton(c.update, update, s.Version, Muted)
	c.update.Enable(s.CanUpdate)
}

func (c *EdgeTray) Hide()    { c.hideSettings(); c.Window.Hide() }
func (c *EdgeTray) Destroy() { c.submenu.Destroy(); c.Window.Destroy() }

func (c *EdgeTray) hideSettings() {
	c.submenu.Hide()
	if style := c.theme.styles[c.settings.Handle].tray; style.emphasized {
		style.emphasized = false
		invalidateTrayControl(c.settings.Handle)
	}
}

func (c *EdgeTray) ShowSettings() {
	if c.submenu.Visible() {
		return
	}
	var bounds rect
	user32.NewProc("GetWindowRect").Call(c.Handle, uintptr(unsafe.Pointer(&bounds)))
	x := bounds.Right + int32(c.px(edgeSubmenuGap))
	monitor, _, _ := user32.NewProc("MonitorFromWindow").Call(c.Handle, 2)
	info := struct {
		Size          uint32
		Monitor, Work rect
		Flags         uint32
	}{}
	info.Size = uint32(unsafe.Sizeof(info))
	user32.NewProc("GetMonitorInfoW").Call(monitor, uintptr(unsafe.Pointer(&info)))
	var sideBounds rect
	user32.NewProc("GetWindowRect").Call(c.submenu.Handle, uintptr(unsafe.Pointer(&sideBounds)))
	width, height := sideBounds.Right-sideBounds.Left, sideBounds.Bottom-sideBounds.Top
	if x+width > info.Work.Right {
		x = bounds.Left - width - int32(c.px(edgeSubmenuGap))
	}
	x = max(info.Work.Left, min(x, info.Work.Right-width))
	var settingsBounds rect
	user32.NewProc("GetWindowRect").Call(c.settings.Handle, uintptr(unsafe.Pointer(&settingsBounds)))
	anchor := settingsBounds.Top + int32(c.px(12))
	y := max(info.Work.Top, min(anchor, info.Work.Bottom-height))
	user32.NewProc("SetWindowPos").Call(c.submenu.Handle, 0, uintptr(x), uintptr(y), 0, 0, 0x51)
	c.theme.styles[c.settings.Handle].tray.emphasized = true
	invalidateTrayControl(c.settings.Handle)
}

func edgeStatusColor(color uint32) uint32 {
	switch color {
	case TrayGreen:
		return edgeHealthy
	case TrayAmber:
		return edgeWarning
	default:
		return color
	}
}

func (w *Window) flatTrayButton(text string, id int, icon string, x, y, width, height int) Control {
	control := w.TrayButton(text, id, TrayAction, icon, x, y, width, height)
	w.Tint(control, BISInk)
	w.theme.styles[control.Handle].tray.flat = true
	return control
}

func (w *Window) edgeStatusLabel(kind TrayButtonKind, x, y, width, height int) Control {
	const ownerDrawStatic = 0xd
	control := w.child("STATIC", "", ownerDrawStatic, 0, x, y, width, height)
	w.Style(control, 12, false, BISInk, White)
	style := w.theme.styles[control.Handle]
	style.button = true
	style.tray = &trayButtonStyle{kind: kind, flat: true}
	w.theme.styles[control.Handle] = style
	return control
}

func (w *Window) edgeArtwork(dc uintptr, name string, x, y int32, width, height int) {
	if name == "" {
		return
	}
	if w.theme.artwork == nil {
		w.theme.artwork = make(map[string]uintptr)
	}
	icon, ok := w.theme.artwork[name]
	if !ok {
		if png, err := edgeTrayArtwork.ReadFile("assets/edge-tray/" + name + ".png"); err == nil && len(png) > 0 {
			icon = w.lifecycleIcon(png, 0)
		}
		w.theme.artwork[name] = icon
	}
	if icon != 0 {
		user32.NewProc("DrawIconEx").Call(dc, uintptr(x), uintptr(y), icon, w.px(width), w.px(height), 0, 0, 3)
	}
}

func (w *Window) drawEdgeHeaderStatus(d *drawItem, s controlStyle, text string) {
	bounds := d.Bounds
	font := s.font
	if s.foreground == edgeWarning {
		font = s.tray.subtitleFont
	}
	var measured rect
	old, _, _ := gdi32.NewProc("SelectObject").Call(d.DC, font)
	user32.NewProc("DrawTextW").Call(d.DC, uintptr(unsafe.Pointer(textPointer(text))), ^uintptr(0), uintptr(unsafe.Pointer(&measured)), 0xc20)
	gdi32.NewProc("SelectObject").Call(d.DC, old)
	gap := int32(w.px(12))
	bounds.Left = max(bounds.Left+gap, bounds.Right-measured.Right)
	side := 5
	if s.tray.icon == "ready-dot" {
		side = 6
	}
	w.edgeArtwork(d.DC, s.tray.icon, bounds.Left-int32(w.px(side+6)), (bounds.Top+bounds.Bottom-int32(w.px(side)))/2, side, side)
	w.trayText(d.DC, bounds, font, s.foreground, text, 0x8002)
}

func (w *Window) drawFlatTrayButton(d *drawItem, s controlStyle, disabled bool) {
	button := s.tray
	bounds := d.Bounds
	user32.NewProc("FillRect").Call(d.DC, uintptr(unsafe.Pointer(&bounds)), w.brush(White))
	text := (Control{Handle: d.Window}).Text()
	if button.kind == TrayStatus {
		w.drawEdgeCloudStatus(d, s, text)
		return
	}
	if button.kind == edgeHeader {
		w.drawEdgeHeaderStatus(d, s, text)
		return
	}
	color := s.foreground
	switch {
	case disabled:
		color = 0x8c847b
	case button.emphasized || button.hover || d.State&1 != 0 || d.State&0x10 != 0 && d.State&0x200 == 0:
		w.trayShape(d.DC, bounds, BISSurface, 6)
	}
	if button.icon == "" {
		w.trayText(d.DC, bounds, s.font, color, text, 2)
		return
	}
	iconInset, labelInset := 10, 36
	if button.subtitleFont != 0 {
		iconInset, labelInset = 6, 32
	}
	iconLeft := bounds.Left + int32(w.px(iconInset))
	if button.icon == edgeLockIcon {
		iconBounds := bounds
		iconBounds.Left, iconBounds.Right = iconLeft, iconLeft+int32(w.px(16))
		w.trayText(d.DC, iconBounds, button.iconFont, color, button.icon, 1)
	} else {
		w.edgeArtwork(d.DC, button.icon, iconLeft, (bounds.Top+bounds.Bottom-int32(w.px(16)))/2, 16, 16)
	}
	bounds.Left += int32(w.px(labelInset))
	bounds.Right -= int32(w.px(7))
	if button.badge != "" {
		arrow := bounds
		arrow.Left = arrow.Right - int32(w.px(20))
		w.edgeArtwork(d.DC, button.badge, arrow.Right-int32(w.px(14)), (arrow.Top+arrow.Bottom-int32(w.px(14)))/2, 14, 14)
		bounds.Right = arrow.Left
	}
	if button.title != "" {
		if button.subtitle == "" {
			w.trayText(d.DC, bounds, s.font, color, button.title, 0x8000)
			return
		}
		top := bounds
		middle := (bounds.Top + bounds.Bottom) / 2
		top.Top, top.Bottom = middle-int32(w.px(15)), middle+int32(w.px(2))
		w.trayText(d.DC, top, s.font, color, button.title, 0x8000)
		bottom := bounds
		bottom.Top, bottom.Bottom = middle+int32(w.px(2)), middle+int32(w.px(16))
		w.trayText(d.DC, bottom, button.subtitleFont, BISMuted, button.subtitle, 0x8000)
		return
	}
	w.trayText(d.DC, bounds, s.font, color, text, 0x8000)
}

func (w *Window) drawEdgeCloudStatus(d *drawItem, s controlStyle, text string) {
	bounds := d.Bounds
	w.trayShape(d.DC, bounds, BISBorder, 8)
	inset := int32(w.px(1))
	w.trayShape(d.DC, rect{bounds.Left + inset, bounds.Top + inset, bounds.Right - inset, bounds.Bottom - inset}, BISSurface, 6)
	center := (bounds.Top + bounds.Bottom) / 2
	dotSlot := 14
	if s.tray.icon != "network-idle" {
		dotSlot = 16
	}
	if s.tray.statusColor == edgeWarning {
		dotX, radius := bounds.Left+int32(w.px(17)), int32(w.px(3))
		w.trayShape(d.DC, rect{dotX - radius, center - radius, dotX + radius, center + radius}, edgeWarning, 6)
	} else {
		w.edgeArtwork(d.DC, s.tray.icon, bounds.Left+int32(w.px(10)), center-int32(w.px(9)), dotSlot, 18)
	}
	bounds.Left += int32(w.px(18 + dotSlot))
	bounds.Right -= int32(w.px(10))
	w.trayText(d.DC, bounds, s.font, s.foreground, text, 0x8000)
}
