package nativeui

const (
	trayWidth        = 220
	trayHeight       = 316
	trayInset        = 12
	trayContentWidth = trayWidth - 2*trayInset
	trayServiceY     = 58
	trayCloudY       = 106
	trayStatusHeight = 44
	trayHeadingX     = 61
	trayHeadingWidth = trayWidth - trayInset - trayHeadingX
)

type TrayActions struct {
	Open, Services, Update, Logs, Cloud, Quit, Uninstall int
}

type TrayCardState struct {
	LocalTitle, CloudTitle                                     string
	Version, Service, Cloud, Notice, CloudAction               string
	ServiceColor, CloudColor, NoticeColor                      uint32
	ServiceAction, ServiceIcon, UpdateAction, UpdateBadge      string
	CanOpen, CanControl, CanUpdate, CanOpenCloud, CanUninstall bool
}

// TrayCard keeps the layout and its controls shared by the launcher and local previews.
type TrayCard struct {
	*Window
	version, notice                                          Control
	open, cloudLink, services, update, logs, quit, uninstall Control
	firstDivider                                             Control
	extraHeight                                              int
	lastState                                                TrayCardState
	rendered                                                 bool
}

const (
	trayRowHeight     = 28
	trayServicesY     = 164
	trayUpdateY       = 192
	trayLogsY         = 220
	trayFirstDividerY = 156
	trayUninstallY    = 248
	trayQuitY         = 276
)

func NewTrayCard(title, className, iconPath, openText, logsText, quitText, uninstallText string, ids TrayActions) (*TrayCard, error) {
	w, err := NewTrayFlyout(title, className, iconPath, trayWidth, trayHeight)
	if err != nil {
		return nil, err
	}
	card := &TrayCard{Window: w}
	w.ManagerIcon(16, 14, 32)
	w.ManagerLabel(title, trayHeadingX, 12, trayHeadingWidth, 24, 18, true, Ink, White)
	card.version = w.ManagerLabel("", trayHeadingX, 35, trayHeadingWidth, 17, 11, false, Muted, White)
	card.open = w.TrayButton(openText, ids.Open, TrayStatus, TrayIconLocal, trayInset, trayServiceY, trayContentWidth, trayStatusHeight)
	card.cloudLink = w.TrayButton("", ids.Cloud, TrayStatus, TrayIconCloud, trayInset, trayCloudY, trayContentWidth, trayStatusHeight)
	card.notice = w.ManagerLabel("", trayInset, 153, trayContentWidth, 36, 11, false, Muted, White)
	card.services = w.TrayButton("", ids.Services, TrayAction, TrayIconStart, trayInset, trayServicesY, trayContentWidth, trayRowHeight)
	card.update = w.TrayButton("", ids.Update, TrayAction, TrayIconRefresh, trayInset, trayUpdateY, trayContentWidth, trayRowHeight)
	card.logs = w.TrayButton(logsText, ids.Logs, TrayAction, TrayIconFolder, trayInset, trayLogsY, trayContentWidth, trayRowHeight)
	card.firstDivider = w.trayDivider(trayFirstDividerY)
	card.uninstall = w.TrayButton(uninstallText, ids.Uninstall, TrayAction, TrayIconTrash, trayInset, trayUninstallY, trayContentWidth, trayRowHeight)
	card.quit = w.TrayButton(quitText, ids.Quit, TrayAction, TrayIconPower, trayInset, trayQuitY, trayContentWidth, trayRowHeight)
	w.OnTick = w.RefreshTrayHover
	return card, nil
}

func (w *Window) trayDivider(y int) Control {
	c := w.Label("", trayInset, y, trayContentWidth, 1)
	w.theme.styles[c.Handle] = controlStyle{background: Border}
	return c
}

func (c *TrayCard) Render(s TrayCardState) {
	if c.rendered && c.lastState == s {
		return
	}
	c.lastState, c.rendered = s, true
	c.version.SetText(s.Version)
	c.SetTrayStatusButton(c.open, s.LocalTitle, s.Service, s.ServiceColor)
	c.SetTrayStatusButton(c.cloudLink, s.CloudTitle, s.Cloud, s.CloudColor)
	c.open.Enable(s.CanOpen)
	c.cloudLink.Enable(s.CanOpenCloud)
	c.notice.SetText(s.Notice)
	c.Tint(c.notice, s.NoticeColor)
	extraHeight := 0
	if s.Notice != "" {
		extraHeight = 38
	}
	c.notice.Visible(extraHeight != 0)
	if extraHeight != c.extraHeight {
		c.extraHeight = extraHeight
		c.SizeTray(trayWidth, trayHeight+extraHeight)
		for _, row := range []struct {
			control   Control
			y, height int
		}{
			{c.services, trayServicesY, trayRowHeight},
			{c.update, trayUpdateY, trayRowHeight}, {c.logs, trayLogsY, trayRowHeight},
			{c.firstDivider, trayFirstDividerY, 1},
			{c.quit, trayQuitY, trayRowHeight},
			{c.uninstall, trayUninstallY, trayRowHeight},
		} {
			c.PlaceTrayControl(row.control, trayInset, row.y+extraHeight, trayContentWidth, row.height)
		}
	}
	c.services.SetText(s.ServiceAction)
	c.SetTrayIcon(c.services, s.ServiceIcon)
	c.services.Enable(s.CanControl)
	c.update.SetText(s.UpdateAction)
	c.SetTrayBadge(c.update, s.UpdateBadge)
	c.update.Enable(s.CanUpdate)
	c.uninstall.Enable(s.CanUninstall)
}
