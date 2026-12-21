import Cocoa

let fm = FileManager.default
let defaults = UserDefaults.standard
let edgeBundleID = "cn.tier0.edge.native"
let setupBundleID = "cn.tier0.edge.native.setup"

struct AvailableUpdate: Decodable {
    let version: String
    let revision: UInt32
    let source: String
}

struct DesktopResult: Decodable {
    let url: URL?
    let connected: Bool
    let configured: Bool?
    let phase: String?
    let reason: String?
    let message: String?
    let workspaceName: String?
    let nodeId: String?
    let nodeName: String?
    let fleetNodeUrl: URL?
    let reused: Bool?
}

enum UpdateCheckAction {
    case background, confirm
}

// 与 native-launcher 的 --install-update 退出状态保持一致。
let updateTargetChangedExitCode = 3
let updateCanceledExitCode = 5

private let trayInk = NSColor(srgbRed:21/255,green:26/255,blue:25/255,alpha:1)
private let trayMuted = NSColor(srgbRed:0.35,green:0.38,blue:0.42,alpha:1)
private let trayGreen = NSColor(srgbRed:26/255,green:146/255,blue:82/255,alpha:1)
private let trayAmber = NSColor(srgbRed:181/255,green:152/255,blue:62/255,alpha:1)
private let trayGrayDot = NSColor(srgbRed:0.55,green:0.58,blue:0.60,alpha:1)
private let trayLime = NSColor(srgbRed:0.81,green:0.95,blue:0.41,alpha:1)
private let trayWidth: CGFloat = 240
private let trayHeight: CGFloat = 227
private let trayInset: CGFloat = 8
private let trayRowHeight: CGFloat = 36
private let trayMenuTop: CGFloat = 110
private let traySubmenuWidth: CGFloat = 240
private let traySubmenuGap: CGFloat = 8

// NSButton still handles keyboard, accessibility, and activation. The tray
// draws the entire row so the icon, label and badge share one hit target.
final class TrayButton: NSButton {
    var symbol = "" { didSet { needsDisplay = true } }
    var artwork: NSImage? { didSet { needsDisplay = true } }
    var chevron: NSImage?
    var submenu = false
    var primary = false
    var subtitle = "" { didSet { needsDisplay = true } }
    var subtitleColor = trayMuted { didSet { needsDisplay = true } }
    var cloudStatusDot: NSColor? { didSet { needsDisplay = true } }
    var disclosure = false
    var expanded = false { didSet { if oldValue != expanded { needsDisplay = true } } }
    var actionColor = trayInk
    var onHover: (() -> Void)?
    private var hover = false
    private var tracking: NSTrackingArea?

    override func resetCursorRects() {
        super.resetCursorRects()
        if isEnabled { addCursorRect(bounds,cursor:.pointingHand) }
    }

    override var isEnabled: Bool {
        didSet { window?.invalidateCursorRects(for:self) }
    }

    override func updateTrackingAreas() {
        if let tracking { removeTrackingArea(tracking) }
        let area = NSTrackingArea(rect:.zero, options:[.activeAlways, .mouseEnteredAndExited, .inVisibleRect], owner:self)
        addTrackingArea(area)
        tracking = area
        super.updateTrackingAreas()
    }

    override func mouseEntered(with event:NSEvent) { hover = true; needsDisplay = true; onHover?() }
    override func mouseExited(with event:NSEvent) { hover = false; needsDisplay = true }
    override func rightMouseDown(with event:NSEvent) {
        if disclosure && isEnabled { onHover?() }
        else { super.rightMouseDown(with:event) }
    }

    override func draw(_ dirtyRect:NSRect) {
        let active = isEnabled && (hover || isHighlighted || window?.firstResponder === self)
        let textColor = isEnabled ? actionColor : trayMuted
        if let dot = cloudStatusDot {
            let strip = NSBezierPath(roundedRect:bounds.insetBy(dx:0.5,dy:0.5),xRadius:4,yRadius:4)
            NSColor(white:0.97,alpha:1).setFill()
            strip.fill()
            NSColor(white:0.91,alpha:1).setStroke()
            strip.stroke()
            dot.setFill()
            NSBezierPath(ovalIn:NSRect(x:14,y:bounds.midY-3.25,width:6.5,height:6.5)).fill()
            drawText(title,from:33,to:bounds.width-8,size:12,weight:.medium,color:trayInk)
            return
        }
        if primary {
            let fill = isEnabled ? (active ? trayLime.blended(withFraction:0.08,of:.black) ?? trayLime : trayLime) : NSColor(white:0.94,alpha:1)
            fill.setFill()
            NSBezierPath(roundedRect:bounds,xRadius:8,yRadius:8).fill()
        } else if active || expanded {
            bisSurface.setFill()
            NSBezierPath(roundedRect:bounds,xRadius:3,yRadius:3).fill()
        }
        if symbol.isEmpty && artwork == nil {
            drawText(title,from:0,to:bounds.width-2,size:13,weight:.medium,color:textColor,rightAligned:true)
            return
        }
        let iconSize: CGFloat = 16
        let iconX: CGFloat = primary ? bounds.width-iconSize-11 : submenu ? 6 : 10
        let labelX: CGFloat = submenu ? 32 : 36
        let textRight: CGFloat = primary ? iconX-5 : bounds.width-(disclosure ? 23 : 8)
        drawText(title,from:primary ? 12 : labelX,to:textRight,size:primary ? 15 : submenu ? 12 : 13,
                 weight:primary ? .semibold : .regular,color:textColor,
                 centerY:subtitle.isEmpty ? nil : bounds.midY+(isFlipped ? -7 : 7))
        if !subtitle.isEmpty {
            drawText(subtitle,from:labelX,to:textRight,size:11,weight:.regular,color:subtitleColor,centerY:bounds.midY+(isFlipped ? 9 : -9))
        }
        if disclosure, let chevron {
            chevron.draw(in:NSRect(x:bounds.width-24,y:bounds.midY-7,width:14,height:14),
                         from:.zero,operation:.sourceOver,fraction:1,respectFlipped:true,hints:nil)
        }
        let iconRect = NSRect(x:iconX,y:(bounds.height-iconSize)/2,width:iconSize,height:iconSize)
        if let artwork {
            artwork.draw(in:iconRect,from:.zero,operation:.sourceOver,fraction:isEnabled ? 1 : 0.55,respectFlipped:true,hints:nil)
        } else if let image = NSImage(systemSymbolName:symbol,accessibilityDescription:nil),
           let tinted = image.withSymbolConfiguration(.init(pointSize:iconSize,weight:.regular).applying(.init(paletteColors:[textColor]))) {
            tinted.draw(in:iconRect)
        }
    }

    private func drawText(_ text:String, from x:CGFloat, to right:CGFloat, size:CGFloat,
                          weight:NSFont.Weight, color:NSColor, rightAligned:Bool = false, centerY:CGFloat? = nil) {
        let paragraph = NSMutableParagraphStyle()
        paragraph.lineBreakMode = .byTruncatingTail
        paragraph.alignment = rightAligned ? .right : .left
        let font = NSFont.systemFont(ofSize:size,weight:weight)
        let lineHeight = ceil(font.ascender-font.descender+font.leading)
        let attributes: [NSAttributedString.Key:Any] = [
            .font:font, .foregroundColor:color, .paragraphStyle:paragraph
        ]
        (text as NSString).draw(in:NSRect(x:x,y:(centerY ?? bounds.midY)-lineHeight/2,width:max(0,right-x),height:lineHeight),withAttributes:attributes)
    }
}

private final class TraySurface: NSView {
    override var isFlipped: Bool { true }
}

private final class TrayHeaderStatus: NSView {
    var text = ""
    var dot: NSImage?
    var dotSize: CGFloat = 5
    var textColor = trayMuted
    var compact = false

    override func draw(_ dirtyRect:NSRect) {
        let font = NSFont.systemFont(ofSize:compact ? 11 : 12)
        let paragraph = NSMutableParagraphStyle()
        paragraph.alignment = .right
        paragraph.lineBreakMode = .byTruncatingTail
        let attributes:[NSAttributedString.Key:Any] = [.font:font,.foregroundColor:textColor,.paragraphStyle:paragraph]
        let string = text as NSString
        let width = min(bounds.width-(dot == nil ? 0 : 12),ceil(string.size(withAttributes:[.font:font]).width)+1)
        let x = bounds.maxX-width
        let height = ceil(font.ascender-font.descender+font.leading)
        string.draw(in:NSRect(x:x,y:bounds.midY-height/2,width:width,height:height),withAttributes:attributes)
        dot?.draw(in:NSRect(x:x-dotSize-6,y:bounds.midY-dotSize/2,width:dotSize,height:dotSize),
                  from:.zero,operation:.sourceOver,fraction:1,respectFlipped:true,hints:nil)
    }
}

private final class TrayPanel: NSPanel {
    var onDismiss: (() -> Void)?
    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { false }

    init(width:CGFloat, height:CGFloat) {
        super.init(contentRect:NSRect(x:0,y:0,width:width,height:height),
                   styleMask:[.borderless,.nonactivatingPanel],backing:.buffered,defer:false)
        isReleasedWhenClosed = false
        isFloatingPanel = true
        hidesOnDeactivate = false
        level = .popUpMenu
        backgroundColor = .clear
        isOpaque = false
        hasShadow = true
        appearance = NSAppearance(named:.aqua)
        let surface = TraySurface(frame:NSRect(x:0,y:0,width:width,height:height))
        surface.wantsLayer = true
        surface.layer?.backgroundColor = NSColor.white.cgColor
        surface.layer?.borderColor = NSColor(white:235/255,alpha:1).cgColor
        surface.layer?.borderWidth = 1
        surface.layer?.cornerRadius = 4
        contentView = surface
    }

    func place(_ view:NSView, x:CGFloat, y:CGFloat, width:CGFloat, height:CGFloat) {
        view.frame = NSRect(x:x,y:y,width:width,height:height)
        if view.superview !== contentView { contentView?.addSubview(view) }
    }

    override func cancelOperation(_ sender:Any?) { onDismiss?() }

    override func resignKey() {
        super.resignKey()
        DispatchQueue.main.async { [weak self] in
            guard let self, self.isVisible else { return }
            let group = self.parent ?? self
            if !group.isKeyWindow && !(group.childWindows?.contains(where: { $0.isKeyWindow }) ?? false) {
                self.onDismiss?()
            }
        }
    }
}

private let bisInk = NSColor(srgbRed:21/255,green:26/255,blue:25/255,alpha:1)
private let bisMuted = NSColor(white:135/255,alpha:1)
private let bisBorder = NSColor(white:235/255,alpha:1)
private let bisSurface = NSColor(white:249/255,alpha:1)
private let bisLime = NSColor(srgbRed:203/255,green:243/255,blue:104/255,alpha:1)
private let bisRed = NSColor(srgbRed:221/255,green:54/255,blue:54/255,alpha:1)

private final class LifecycleButton: NSButton {
    var fill = NSColor.white
    override func draw(_ dirtyRect:NSRect) {
        let background = isEnabled ? fill : bisSurface
        let outline = NSBezierPath(roundedRect:bounds.insetBy(dx:0.5,dy:0.5),xRadius:4,yRadius:4)
        (isHighlighted ? background.blended(withFraction:0.08,of:.black) ?? background : background).setFill()
        outline.fill()
        if !isEnabled || fill == .white {
            bisBorder.setStroke()
            outline.stroke()
        }
        let foreground = !isEnabled ? bisMuted : fill == bisRed ? NSColor.white : bisInk
        let text = NSAttributedString(string:title,attributes:[.font:NSFont.systemFont(ofSize:14,weight:.medium),.foregroundColor:foreground])
        let size = text.size()
        text.draw(at:NSPoint(x:(bounds.width-size.width)/2,y:(bounds.height-size.height)/2))
    }
}

private final class LifecyclePanel: NSPanel {
    private var accepting = false
    private let bodyHeight:CGFloat
    private let bodyWidth:CGFloat
    var onEscape: (() -> Void)?

    init(title:String,height:CGFloat,width:CGFloat = 680,borderless:Bool = false) {
        bodyHeight = height
        bodyWidth = width
        let style:NSWindow.StyleMask = borderless ? .borderless : [.titled,.miniaturizable,.closable]
        super.init(contentRect:NSRect(x:0,y:0,width:width,height:height),styleMask:style,backing:.buffered,defer:false)
        self.title = title
        isReleasedWhenClosed = false
        appearance = NSAppearance(named:.aqua)
        backgroundColor = .white
        if borderless {
            isOpaque = false
            backgroundColor = .clear
            hasShadow = true
            let body = NSView(frame:NSRect(x:0,y:0,width:width,height:height))
            body.wantsLayer = true
            body.layer?.backgroundColor = NSColor.white.cgColor
            body.layer?.cornerRadius = 8
            body.layer?.masksToBounds = true
            contentView = body
        }
    }

    override var canBecomeKey:Bool { true }

    override func keyDown(with event:NSEvent) {
        if event.keyCode == 53, let onEscape {
            onEscape()
            return
        }
        super.keyDown(with:event)
    }

    func position(_ view:NSView, x:CGFloat, y:CGFloat, width:CGFloat, height:CGFloat) {
        view.frame = NSRect(x:x,y:bodyHeight-y-height,width:width,height:height)
        contentView?.addSubview(view)
    }

    @discardableResult
    func label(_ text:String, _ x:CGFloat, _ y:CGFloat, _ width:CGFloat, _ height:CGFloat,
               size:CGFloat = 15, weight:NSFont.Weight = .regular, color:NSColor = bisInk,
               alignment:NSTextAlignment = .left) -> NSTextField {
        let field = NSTextField(labelWithString:text)
        field.font = .systemFont(ofSize:size,weight:weight)
        field.textColor = color
        field.alignment = alignment
        field.lineBreakMode = .byTruncatingMiddle
        position(field,x:x,y:y,width:width,height:height)
        return field
    }

    func heading(_ text:String, _ detail:String, y:CGFloat = 40) {
        label(text,40,y,600,38,size:28,weight:.medium)
        label(detail,40,y+44,600,24,color:bisMuted)
    }

    @discardableResult
    func surface(_ x:CGFloat, _ y:CGFloat, _ width:CGFloat, _ height:CGFloat, color:NSColor, radius:CGFloat = 0) -> NSView {
        let view = NSView()
        view.wantsLayer = true
        view.layer?.backgroundColor = color.cgColor
        view.layer?.cornerRadius = radius
        position(view,x:x,y:y,width:width,height:height)
        return view
    }

    func divider(_ y:CGFloat) { surface(40,y,600,1,color:bisBorder) }

    @discardableResult
    func button(_ title:String, x:CGFloat, y:CGFloat, width:CGFloat, fill:NSColor,
                target:AnyObject?, action:Selector?) -> NSButton {
        let button = LifecycleButton(title:title,target:target,action:action)
        button.isBordered = false
        button.fill = fill
        position(button,x:x,y:y,width:width,height:40)
        return button
    }

    func modal(_ action:String, y:CGFloat, width:CGFloat = 106, danger:Bool = false, cancel:String? = nil) -> Bool {
        let rightInset:CGFloat = bodyWidth == 520 ? 32 : 40
        let primaryX = bodyWidth-rightInset-width
        let primary = button(action,x:primaryX,y:y,width:width,fill:danger ? bisRed : bisLime,target:self,action:#selector(accept))
        if !danger { primary.keyEquivalent = "\r" }
        if let cancel {
            button(cancel,x:primaryX-108,y:y,width:100,fill:.white,target:self,action:#selector(close)).keyEquivalent = "\u{1b}"
        }
        center()
        NSApp.activate(ignoringOtherApps:true)
        NSApp.runModal(for:self)
        orderOut(nil)
        return accepting
    }

    @objc private func accept() {
        accepting = true
        NSApp.stopModal()
    }

    override func close() {
        if NSApp.modalWindow === self { NSApp.stopModal() }
        super.close()
    }

    func versionCard(x:CGFloat, label title:String, version:String, revision:UInt32, target:Bool) {
        let card = surface(x,132,273,130,color:target ? bisSurface : .white,radius:4)
        card.layer?.borderColor = bisBorder.cgColor
        card.layer?.borderWidth = 1
        label(title,x+21,153,231,24,size:14,color:bisMuted)
        label("v\(version)",x+21,189,231,28,size:22,weight:.medium)
        label("revision \(revision)",x+21,219,231,24,size:14,weight:target ? .medium : .regular,color:target ? bisInk : bisMuted)
    }

    func icon(_ name:String, x:CGFloat, y:CGFloat, size:CGFloat) {
        guard let url = Bundle.main.url(forResource:"bis-"+name,withExtension:"png"),
              let image = NSImage(contentsOf:url) else { return }
        let view = NSImageView(image:image)
        position(view,x:x,y:y,width:size,height:size)
    }
}

final class Controller: NSObject, NSApplicationDelegate, NSPopoverDelegate {
    var root: URL!
    var isDiskImageSetup: Bool { Bundle.main.bundleIdentifier == setupBundleID }
    var runtime: URL {
        if isDiskImageSetup {
            return Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/Tier0 Edge.app/Contents/Resources/runtime")
        }
        return Bundle.main.resourceURL!.appendingPathComponent("runtime")
    }
    var item: NSStatusItem!
    private var trayPanel: TrayPanel!
    private var settingsPanel: TrayPanel!
    private var trayMouseMonitor: Any?
    private var trayLocalMonitor: Any?
    let setupPopover = NSPopover()
    let setupHint = NSTextField(wrappingLabelWithString: "")
    var setupCountdown: Timer?
    lazy var setupAuthorize = TrayButton(title:localized("Authorize","去授权"),target:self,action:#selector(authorizeFromSetup))
    private let serviceLabel = TrayHeaderStatus()
    private var cloudStrip: TrayButton!
    private var platformLink: TrayButton!
    private var restartButton: TrayButton!
    private var quitButton: TrayButton!
    private var settingsButton: TrayButton!
    private var connectionButton: TrayButton!
    private var accessPasswordButton: TrayButton!
    private var updateButton: TrayButton!
    private var restoreButton: TrayButton!
    private let trayDivider = NSBox()
    private let settingsDivider = NSBox()
    private var trayArtwork: [String:NSImage] = [:]
    var cloudResult: DesktopResult?
    private var cloudStatusUnavailable = false
    private var progressWindow: LifecyclePanel?
    private var progressTitle: NSTextField?
    private var progressDetail: NSTextField?
    private var progressStage: NSTextField?
    private var progressPercent: NSTextField?
    private var progressFill: NSView?
    private var progressPosition = 0
    private var startupUpgrade = false
    private var updateDownload: Process?
    private var waitingForDownloadCancel = false
    var stopping = false
    var child: Process?
    var timer: Timer?
    var quitting = false
    var maintenance = false
    var availableUpdate: AvailableUpdate?
    var checkingUpdate = false
    var queuedUpdateCheck: UpdateCheckAction?
    var lastUpdateCheck = Date.distantPast
    private var restartRequestedAt: Date?
    var quittingAt: Date?
    var didShowFailure = false
    var reading = false
    var language = "en"
    var translations: [String:String] = [:]
    var currentPhase = "starting"
    var canOpen = false
    var offerCloud = false
    var desktopBusy = false
    var statusBusy = false
    var desktopGeneration = 0
    var lastCloudStatus = Date.distantPast

    func t(_ key:String)->String { translations[key] ?? key }
    func localized(_ en: String, _ zh: String) -> String { language == "zh-CN" ? zh : en }
    func loadTranslations(_ language:String) throws -> [String:String] {
        let process=Process(),pipe=Pipe()
        process.executableURL=runtime.appendingPathComponent("native-launcher")
        process.arguments=["--ui-text","--language",language]
        process.standardOutput=pipe;process.standardError=FileHandle.nullDevice
        try process.run()
        let data=pipe.fileHandleForReading.readDataToEndOfFile();process.waitUntilExit()
        guard process.terminationStatus==0,
              let result=(try? JSONSerialization.jsonObject(with:data)) as? [String:String],
              result["service_manager"] != nil else {
            throw NSError(domain:"Tier0",code:1,userInfo:[NSLocalizedDescriptionKey:"Unable to load service manager language. Reinstall the application and retry."])
        }
        return result
    }
    func createTray() {
        item = NSStatusBar.system.statusItem(withLength:NSStatusItem.squareLength)
        let resources = Bundle.main.resourceURL!
        let trayAssets = resources.appendingPathComponent("edge-tray")
        for name in ["monitor","restart","settings","chevron","power","unplug","plug","refresh","connecting",
                     "ready-dot","active-dot","issue-dot","network-idle","network-connecting","network-online"] {
            trayArtwork[name] = NSImage(contentsOf:trayAssets.appendingPathComponent(name+".png"))
        }
        let icon = NSImage(contentsOf:resources.appendingPathComponent("Tier0Edge.icns"))
            ?? NSImage(contentsOf:resources.appendingPathComponent("favicon.ico"))
        let statusIcon = icon?.copy() as? NSImage
        statusIcon?.size = NSSize(width:18,height:18)
        item.button?.image = statusIcon
        if statusIcon == nil { item.button?.title = "T0" }
        item.button?.target = self
        item.button?.action = #selector(togglePopover)
        item.button?.sendAction(on:[.leftMouseUp,.rightMouseUp])

        trayPanel = TrayPanel(width:trayWidth,height:trayHeight)
        settingsPanel = TrayPanel(width:traySubmenuWidth,height:121+trayRowHeight)
        trayPanel.onDismiss = { [weak self] in self?.closeTray() }
        settingsPanel.onDismiss = { [weak self] in self?.closeTray() }
        func button(_ title:String, _ artwork:String, _ tag:TrayAction) -> TrayButton {
            let button = TrayButton(title:title,target:self,action:#selector(trayAction(_:)))
            button.tag = tag.rawValue
            button.isBordered = false
            button.focusRingType = .none
            button.artwork = trayArtwork[artwork]
            return button
        }

        let logo = NSImageView()
        logo.image = icon
        logo.imageScaling = .scaleProportionallyUpOrDown
        trayPanel.place(logo,x:16,y:19,width:24,height:24)
        let title = NSTextField(labelWithString:"Tier0 Edge")
        title.font = .systemFont(ofSize:16,weight:.medium)
        title.textColor = trayInk
        trayPanel.place(title,x:53,y:21,width:87,height:23)
        serviceLabel.setAccessibilityElement(true)
        serviceLabel.setAccessibilityRole(.staticText)
        trayPanel.place(serviceLabel,x:138,y:20,width:86,height:24)
        cloudStrip = button(t("settings_connect_cloud"),"",.connect)
        cloudStrip.cloudStatusDot = trayGrayDot
        cloudStrip.onHover = { [weak self] in self?.hideSettings() }
        trayPanel.place(cloudStrip,x:17,y:61,width:trayWidth-34,height:30)
        trayDivider.boxType = .separator
        trayPanel.place(trayDivider,x:13,y:103,width:trayWidth-26,height:1)
        platformLink = button(t("open_platform"),"monitor",.platform)
        restartButton = button(t("tray_restart"),"restart",.restart)
        restartButton.actionColor = trayAmber
        settingsButton = button(t("tray_settings"),"settings",.settings)
        settingsButton.disclosure = true
        settingsButton.chevron = trayArtwork["chevron"]
        settingsButton.onHover = { [weak self] in self?.showSettings() }
        for row in [platformLink!,restartButton!] {
            row.onHover = { [weak self] in self?.hideSettings() }
        }
        quitButton = button(t("tray_quit"),"power",.quit)
        quitButton.onHover = { [weak self] in self?.hideSettings() }
        connectionButton = button(t("settings_connect_cloud"),"unplug",.connect)
        accessPasswordButton = button(t("tray_access_password"),"",.accessPassword)
        accessPasswordButton.symbol = "lock"
        updateButton = button(t("tray_update"),"refresh",.update)
        restoreButton = button(localized("Restore backup","恢复备份"),"",.restore)
        restoreButton.symbol = "arrow.uturn.backward"
        for row in [connectionButton!,accessPasswordButton!,updateButton!,restoreButton!] { row.submenu = true }
        settingsDivider.boxType = .separator
        updateTray("starting")
    }

    @objc func togglePopover() {
        guard let anchor=item.button else {return}
        if setupPopover.isShown { setupPopover.performClose(nil); return }
        if trayPanel.isVisible { closeTray(); return }
        guard !maintenance, !quitting else { return }
        refreshPopover()
        let rect = anchor.window!.convertToScreen(anchor.convert(anchor.bounds,to:nil))
        let screen = anchor.window?.screen ?? NSScreen.main
        let work = screen?.visibleFrame ?? rect
        let height = trayPanel.frame.height
        let x = max(work.minX,min(rect.midX-trayWidth/2,work.maxX-trayWidth))
        let y = max(work.minY,min(rect.minY-height-8,work.maxY-height))
        trayPanel.setFrameOrigin(NSPoint(x:x,y:y))
        trayPanel.makeKeyAndOrderFront(nil)
        trayMouseMonitor = NSEvent.addGlobalMonitorForEvents(matching:[.leftMouseDown,.rightMouseDown]) { [weak self] _ in self?.closeTray() }
        trayLocalMonitor = NSEvent.addLocalMonitorForEvents(matching:[.leftMouseDown,.rightMouseDown]) { [weak self] event in
            guard let self else { return event }
            if event.window !== self.trayPanel && event.window !== self.settingsPanel && event.window !== self.item.button?.window {
                self.closeTray()
            }
            return event
        }
    }

    private func closeTray() {
        hideSettings()
        trayPanel?.orderOut(nil)
        if let monitor = trayMouseMonitor { NSEvent.removeMonitor(monitor); trayMouseMonitor = nil }
        if let monitor = trayLocalMonitor { NSEvent.removeMonitor(monitor); trayLocalMonitor = nil }
    }

    private func hideSettings() {
        settingsButton?.expanded = false
        if let panel = settingsPanel {
            trayPanel?.removeChildWindow(panel)
            panel.orderOut(nil)
        }
    }

    private func showSettings() {
        guard trayPanel.isVisible, !maintenance, !quitting else { return }
        let work = trayPanel.screen?.visibleFrame ?? trayPanel.frame
        let width = settingsPanel.frame.width, height = settingsPanel.frame.height
        var x = trayPanel.frame.maxX+traySubmenuGap
        if x+width > work.maxX { x = trayPanel.frame.minX-width-traySubmenuGap }
        x = max(work.minX,min(x,work.maxX-width))
        let rowTop = trayPanel.frame.maxY-settingsButton.frame.minY
        let y = max(work.minY,min(rowTop-height,work.maxY-height))
        settingsPanel.setFrameOrigin(NSPoint(x:x,y:y))
        if settingsPanel.parent == nil { trayPanel.addChildWindow(settingsPanel,ordered:.above) }
        settingsButton.expanded = true
        settingsPanel.orderFront(nil)
    }

    func configureSetupPopover() {
        let title = NSTextField(labelWithString:localized("Installation complete","安装完成"))
        title.font = .systemFont(ofSize:18,weight:.semibold)
        title.textColor = trayInk
        setupHint.font = .systemFont(ofSize:13)
        setupHint.textColor = trayMuted
        setupAuthorize.isBordered = false
        setupAuthorize.primary = true
        setupAuthorize.symbol = "link"
        let stack = NSStackView(views:[title,setupHint,setupAuthorize])
        stack.orientation = .vertical
        stack.alignment = .leading
        stack.spacing = 8
        stack.translatesAutoresizingMaskIntoConstraints = false
        let surface = NSView()
        surface.wantsLayer = true
        surface.layer?.backgroundColor = NSColor.white.cgColor
        surface.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.leadingAnchor.constraint(equalTo:surface.leadingAnchor,constant:12),
            stack.trailingAnchor.constraint(equalTo:surface.trailingAnchor,constant:-12),
            stack.topAnchor.constraint(equalTo:surface.topAnchor,constant:14),
            setupHint.widthAnchor.constraint(equalTo:stack.widthAnchor),
            setupHint.heightAnchor.constraint(equalToConstant:34),
            setupAuthorize.widthAnchor.constraint(equalTo:stack.widthAnchor),
            setupAuthorize.heightAnchor.constraint(equalToConstant:34)
        ])
        let controller = NSViewController()
        controller.view = surface
        setupPopover.contentViewController = controller
        setupPopover.appearance = NSAppearance(named:.aqua)
        setupPopover.behavior = .applicationDefined
        setupPopover.delegate = self
        setupPopover.contentSize = NSSize(width:220,height:132)
    }

    func updateSetupAuthorization(_ result: DesktopResult?) {
        let authorized = result?.configured == true || result?.connected == true || result?.phase == "connecting"
        if authorized {
            offerCloud = false
            if setupPopover.isShown { setupPopover.performClose(nil) }
            return
        }
        guard offerCloud, result?.phase == "unconfigured", let anchor = item.button else { return }
        if setupPopover.contentViewController == nil { configureSetupPopover() }
        let delay = 3
        let countdownFormat = localized("Opening cloud authorization in %ds…","即将前往云端授权（%d 秒）")
        setupHint.stringValue = String(format:countdownFormat,delay)
        closeTray()
        setupPopover.show(relativeTo:anchor.bounds,of:anchor,preferredEdge:.minY)
        guard setupPopover.isShown else { return }
        offerCloud = false
        setupPopover.contentViewController?.view.window?.makeKey()
        let deadline = ProcessInfo.processInfo.systemUptime + Double(delay)
        let countdown = Timer(timeInterval:0.25,repeats:true) { [weak self] timer in
            guard let self, self.setupPopover.isShown else { timer.invalidate(); return }
            let remaining = Int(ceil(deadline - ProcessInfo.processInfo.systemUptime))
            if remaining > 0 {
                let text = String(format:countdownFormat,remaining)
                if self.setupHint.stringValue != text { self.setupHint.stringValue = text }
            } else {
                self.openSetupAuthorization(automatic:true)
            }
        }
        setupCountdown = countdown
        RunLoop.main.add(countdown,forMode:.common)
    }

    func popoverWillClose(_ notification: Notification) {
        setupCountdown?.invalidate()
        setupCountdown = nil
    }

    @objc func authorizeFromSetup() {
        openSetupAuthorization(automatic:false)
    }

    private func openSetupAuthorization(automatic: Bool) {
        setupCountdown?.invalidate()
        setupCountdown = nil
        guard setupPopover.isShown, canOpen, !stopping, !maintenance, !quitting, !desktopBusy else { return }
        setupAuthorize.isEnabled = false
        setupHint.stringValue = localized("Opening cloud authorization…","正在打开云端授权页…")
        desktopAction("device-start",silent:true,fromSetup:true,automatic:automatic)
    }

    func finishSetupAuthorization(_ url: URL?) {
        guard setupPopover.isShown else { return }
        setupAuthorize.isEnabled = true
        if let url, NSWorkspace.shared.open(url) {
            setupPopover.performClose(nil)
        } else {
            setupHint.stringValue = localized("Could not open authorization. Try again.","无法打开云端授权页，请重试。")
        }
    }

    private enum TrayAction: Int { case platform = 1, restart, settings, connect, accessPassword, update, restore, quit }

    private var hasCloudBinding: Bool {
        guard let result = cloudResult, result.phase != "reauthorize" else { return false }
        return result.configured == true || result.connected
    }

    private var cloudFleetURL: URL? {
        guard hasCloudBinding, let url = cloudResult?.fleetNodeUrl, url.scheme == "https" else { return nil }
        return url
    }

    func cloudAuthorizationAction() -> String? {
        guard canOpen, !hasCloudBinding, !cloudStatusUnavailable, let result = cloudResult else { return nil }
        switch result.phase {
        case "reauthorize":
            return "device-reauthorize"
        case "unconfigured", "waiting":
            return "device-start"
        case "failed" where result.configured != true:
            return "device-start"
        default:
            return nil
        }
    }

    @objc func trayAction(_ sender:NSButton) {
        if TrayAction(rawValue:sender.tag) == .settings { showSettings(); return }
        closeTray()
        switch TrayAction(rawValue:sender.tag) {
        case .platform: desktopAction("platform")
        case .accessPassword: desktopAction("access-password")
        case .restart: restartServices()
        case .connect:
            if let url = cloudFleetURL {
                NSWorkspace.shared.open(url)
            } else if let action = cloudAuthorizationAction() { desktopAction(action) }
        case .update: checkUpdate()
        case .restore: restoreUpgrade()
        case .settings: break
        case .quit: quit()
        case nil: break
        }
    }

    private var needsRestart: Bool { currentPhase == "failed" || currentPhase == "stopped" }

    func refreshPopover() {
        guard trayPanel != nil else { return }
        let idle = !maintenance && !quitting && !stopping
        serviceLabel.compact = needsRestart
        serviceLabel.text = trayStatus
        serviceLabel.setAccessibilityLabel(trayStatus)
        serviceLabel.toolTip = trayStatus
        serviceLabel.textColor = needsRestart ? trayAmber : currentPhase == "ready" ? trayGreen : trayMuted
        serviceLabel.dot = needsRestart ? trayArtwork["issue-dot"] : currentPhase == "ready" ? trayArtwork["active-dot"] : nil
        serviceLabel.needsDisplay = true
        restartButton.isHidden = !needsRestart
        restartButton.isEnabled = idle && restartRequestedAt == nil && !desktopBusy
        platformLink.isEnabled = canOpen && idle && !desktopBusy
        accessPasswordButton.isEnabled = platformLink.isEnabled
        quitButton.isEnabled = !maintenance && !quitting
        settingsButton.isEnabled = !maintenance && !quitting
        let phase = cloudResult?.phase ?? "unknown"
        let bound = hasCloudBinding
        let cloudWarningHint: String
        switch (cloudStatusUnavailable, phase, cloudResult?.reason) {
        case (true, _, _): cloudWarningHint = t("tray_cloud_unknown")
        case (_, _, "FLEET_CLOUD_UNAVAILABLE"): cloudWarningHint = t("settings_cloud_retry")
        case (_, "failed", _): cloudWarningHint = t("tray_cloud_failed")
        default: cloudWarningHint = ""
        }
        let cloudWarning = bound && !cloudWarningHint.isEmpty
        let cloudOnline = phase == "connected" && !cloudStatusUnavailable
        let nodeName = cloudResult?.nodeName?.trimmingCharacters(in:.whitespacesAndNewlines) ?? ""
        let cloudFallback = t(cloudStatusUnavailable ? "tray_cloud_unknown" : cloudOnline ? "tray_connected" : "settings_not_connected")
        let cloudTitle = bound ? (nodeName.isEmpty ? cloudFallback : nodeName) : t("settings_connect_cloud")
        let canOpenCloud = idle && !desktopBusy && (cloudFleetURL != nil || cloudAuthorizationAction() != nil)
        cloudStrip.isHidden = cloudResult == nil
        cloudStrip.title = cloudTitle
        cloudStrip.isEnabled = canOpenCloud
        cloudStrip.cloudStatusDot = cloudOnline ? trayGreen : cloudWarning ? trayAmber : trayGrayDot
        let cloudHint = cloudWarning ? cloudWarningHint : (bound && !cloudOnline ? t("tray_cloud_auto_retry") : phase == "reauthorize" ? t("tray_cloud_reauthorize") : "")
        cloudStrip.toolTip = cloudHint.isEmpty ? cloudTitle : cloudHint
        cloudStrip.setAccessibilityLabel(cloudTitle)
        cloudStrip.setAccessibilityHelp(cloudStrip.toolTip)
        let extra:CGFloat = needsRestart ? trayRowHeight : 0
        let previousTop = trayPanel.frame.maxY
        trayPanel.setContentSize(NSSize(width:trayWidth,height:trayHeight+extra))
        if trayPanel.isVisible {
            let work = trayPanel.screen?.visibleFrame ?? trayPanel.frame
            trayPanel.setFrameOrigin(NSPoint(x:trayPanel.frame.minX,y:max(work.minY,previousTop-trayPanel.frame.height)))
        }
        let menuWidth = trayWidth-2*trayInset
        trayPanel.place(platformLink,x:trayInset,y:trayMenuTop,width:menuWidth,height:trayRowHeight)
        trayPanel.place(restartButton,x:trayInset,y:trayMenuTop+trayRowHeight,width:menuWidth,height:trayRowHeight)
        trayPanel.place(settingsButton,x:trayInset,y:trayMenuTop+trayRowHeight+extra,width:menuWidth,height:trayRowHeight)
        trayPanel.place(quitButton,x:trayInset,y:trayMenuTop+2*trayRowHeight+extra,width:menuWidth,height:trayRowHeight)
        connectionButton.title = t(bound || cloudResult == nil ? "settings_cloud" : "settings_connect_cloud")
        connectionButton.subtitle = cloudWarning || phase == "reauthorize" ? cloudHint : (cloudResult?.workspaceName ?? "")
        connectionButton.subtitleColor = cloudWarning ? trayAmber : trayMuted
        connectionButton.artwork = trayArtwork[bound ? "plug" : "unplug"]
        connectionButton.toolTip = cloudResult?.nodeId
        connectionButton.isEnabled = canOpenCloud
        let manifest = json(at:runtime.appendingPathComponent("package.json")) ?? [:]
        let version = manifest["packageVersion"] as? String ?? manifest["productVersion"] as? String ?? "dev"
        updateButton.title = t(checkingUpdate ? "tray_checking" : "tray_update")
        updateButton.subtitle = "\(version.hasPrefix("v") ? version : "v"+version) · rev \(manifest["revision"] ?? 0)"
        updateButton.isEnabled = idle && !checkingUpdate
        let restore = child?.isRunning != true && failedBackup() != nil
        restoreButton.isHidden = !restore
        restoreButton.isEnabled = idle
        let connectionHeight:CGFloat = connectionButton.subtitle.isEmpty ? 44 : 50
        let settingsHeight = connectionHeight+trayRowHeight
        settingsPanel.setContentSize(NSSize(width:traySubmenuWidth,height:settingsHeight+77+(restore ? trayRowHeight : 0)))
        let submenuContent = traySubmenuWidth-16
        settingsPanel.place(connectionButton,x:8,y:8,width:submenuContent,height:connectionHeight)
        settingsPanel.place(accessPasswordButton,x:8,y:connectionHeight+8,width:submenuContent,height:trayRowHeight)
        settingsPanel.place(settingsDivider,x:16,y:settingsHeight+13,width:traySubmenuWidth-32,height:1)
        settingsPanel.place(updateButton,x:8,y:settingsHeight+18,width:submenuContent,height:51)
        settingsPanel.place(restoreButton,x:8,y:settingsHeight+69,width:submenuContent,height:trayRowHeight)
        if settingsPanel.isVisible { showSettings() }
    }

    private var trayStatus: String {
        if needsRestart { return t("tray_service_fault") }
        if currentPhase != "ready" { return t("state_"+currentPhase) }
        return t("tray_healthy")
    }


    func updateTray(_ phase:String, canOpen:Bool = false) {
        currentPhase = phase
        self.canOpen = canOpen
        refreshTrayTooltip()
    }

    func refreshTrayTooltip() {
        refreshPopover()
        let status = progressWindow?.title ?? t("state_" + currentPhase)
        let notice = availableUpdate == nil ? "" : " · " + t("update_available")
        item?.button?.toolTip = "Tier0 Edge · " + status + notice
    }


    func showError(_ message:String) { showNotice(message,failure:true) }

    func showNotice(_ message:String, failure:Bool = false) {
        let headingKey = failure ? "error_heading" : "notice_heading"
        let title = translations[headingKey] ?? (failure ? localized("Operation failed","操作失败") : localized("Notice","提示"))
        let font = NSFont.systemFont(ofSize:15)
        let text = NSAttributedString(string:message,attributes:[.font:font,.foregroundColor:bisMuted])
        let measured = ceil(text.boundingRect(with:NSSize(width:456,height:CGFloat.greatestFiniteMagnitude),
                                               options:[.usesLineFragmentOrigin,.usesFontLeading]).height)
        let detailHeight = min(168,max(24,24*ceil(measured/18)))
        let footer = 146+detailHeight+32
        let panel = LifecyclePanel(title:"Tier0 Edge",height:footer+85,width:520)
        if failure {
            panel.surface(32,32,48,48,color:NSColor(srgbRed:254/255,green:235/255,blue:235/255,alpha:1),radius:24)
            panel.icon("alert",x:43,y:43,size:26)
        } else {
            panel.surface(32,32,48,48,color:NSColor(srgbRed:232/255,green:240/255,blue:248/255,alpha:1),radius:24)
            panel.label("i",32,39,48,34,size:26,weight:.medium,color:.systemBlue,alignment:.center)
        }
        panel.label(title,32,100,456,38,size:28,weight:.medium)
        if measured > 168 {
            let scroll = NSTextView.scrollableTextView()
            if let field = scroll.documentView as? NSTextView {
                field.isEditable = false
                field.drawsBackground = false
                field.textContainerInset = .zero
                field.textContainer?.lineFragmentPadding = 0
                field.textStorage?.setAttributedString(text)
            }
            panel.position(scroll,x:32,y:146,width:456,height:detailHeight)
        } else {
            let field = NSTextField(wrappingLabelWithString:message)
            field.attributedStringValue = text
            field.isSelectable = true
            panel.position(field,x:32,y:146,width:456,height:detailHeight)
        }
        panel.surface(32,footer,456,1,color:bisBorder)
        _ = panel.modal(translations["ok"] ?? localized("OK","确定"),y:footer+21,width:64)
    }
    func applicationDidFinishLaunching(_ notification: Notification) {
        let packagedLanguage = json(at:runtime.appendingPathComponent("package.json"))?["defaultLanguage"] as? String
        language = packagedLanguage == "zh-CN" ? "zh-CN" : "en"
        do {translations=try loadTranslations(language)}
        catch {showError(error.localizedDescription);NSApp.terminate(nil);return}
        if !isDiskImageSetup && Bundle.main.bundleURL.path.hasPrefix("/Volumes/") {
            showError(t("move_to_applications"))
            NSApp.terminate(nil);return
        }
        if let index=CommandLine.arguments.firstIndex(of:"--data-root"),index+1<CommandLine.arguments.count {
            root=URL(fileURLWithPath:CommandLine.arguments[index+1])
        } else if let saved=(isDiskImageSetup ? UserDefaults(suiteName:edgeBundleID) : defaults)?.string(forKey:"dataDirectory") {
            root=URL(fileURLWithPath:saved)
        } else {
            root=fm.homeDirectoryForCurrentUser.appendingPathComponent("Library/Application Support/Tier0 Edge")
        }
        do {
            let path=root.standardizedFileURL.path
            guard !path.contains(".app/") && !path.hasSuffix(".app") else {throw NSError(domain:"Tier0",code:1,userInfo:[NSLocalizedDescriptionKey:t("data_inside_app_error")])}
            if !isDiskImageSetup {
                try fm.createDirectory(at:root,withIntermediateDirectories:true,attributes:[.posixPermissions:0o700])
            }
            root=root.resolvingSymlinksInPath()
        } catch {showError(error.localizedDescription);NSApp.terminate(nil);return}
        let explicitRoot=CommandLine.arguments.contains("--data-root")
        do {try fm.createDirectory(at:root.appendingPathComponent("state"),withIntermediateDirectories:true,attributes:[.posixPermissions:0o700])}
        catch {showError(error.localizedDescription);NSApp.terminate(nil);return}
        // Recover an interrupted program-only transaction before showing any
        // version dialog or starting the database. A live worker holds its lock
        // and lets the verified candidate start normally.
        if !isDiskImageSetup {
            let recovery=Process()
            recovery.executableURL=runtime.appendingPathComponent("native-launcher")
            recovery.arguments=["--recover-program-upgrade",root.path]
            recovery.standardOutput=FileHandle.nullDevice
            recovery.standardError=FileHandle.nullDevice
            do {
                try recovery.run();recovery.waitUntilExit()
                if recovery.terminationStatus == 11 {
                    let reopen=Process();reopen.executableURL=URL(fileURLWithPath:"/usr/bin/open")
                    reopen.arguments=["-n",Bundle.main.bundleURL.path,"--args","--data-root",root.path,"--confirmed-upgrade"]
                    try reopen.run();NSApp.terminate(nil);return
                }
                if recovery.terminationStatus != 0 {showError(localized("Program recovery failed. Preserve the installation and inspect the upgrade log.","程序恢复失败，请保留安装目录并查看升级日志。"));NSApp.terminate(nil);return}
            } catch {showError(error.localizedDescription);NSApp.terminate(nil);return}
        }
        let confirmedUpgrade=CommandLine.arguments.contains("--confirmed-upgrade")
        let installed=json(at:root.appendingPathComponent("state/install-state.json"))
        if isDiskImageSetup {
            installFromDiskImage(installed:installed)
            return
        }
        offerCloud = installed == nil
        let candidate=json(at:runtime.appendingPathComponent("package.json"))
        if let old=installed, let next=candidate,
           old["packageVersion"] as? String != next["packageVersion"] as? String ||
           (old["revision"] as? Int ?? 0) != (next["revision"] as? Int ?? 0) ||
           old["siteProfile"] as? String != next["siteProfile"] as? String {
            if !confirmedUpgrade {
                guard confirmVersions(
                    current:old["productVersion"] as? String ?? "dev", revision:old["revision"] as? UInt32 ?? 0,
                    target:next["productVersion"] as? String ?? "dev", targetRevision:next["revision"] as? UInt32 ?? 0,
                    detail:t("update_install_detail")
                ) else { NSApp.terminate(nil); return }
                startupUpgrade = true
            }
        }
        if !explicitRoot || CommandLine.arguments.contains("--remember-data-root") {
            defaults.set(root.path,forKey:"dataDirectory")
        }
        createTray()
        // The fixed program-upgrade worker asks this desktop owner to stop its
        // own supervisor and exit before replacing the application bundle.
        if let owner = try? JSONSerialization.data(withJSONObject:["pid":ProcessInfo.processInfo.processIdentifier,"bundlePath":Bundle.main.bundleURL.path]) {
            try? owner.write(to:root.appendingPathComponent("state/desktop-owner.json"),options:.atomic)
        }
        timer=Timer.scheduledTimer(withTimeInterval:1.5,repeats:true){[weak self] _ in
            guard let self=self else {return}
            self.refresh()
            if Date().timeIntervalSince(self.lastUpdateCheck) >= 60*60 {
                self.refreshUpdate(.background)
            }
        }
        if startupUpgrade {
            showUpdateProgress()
            setProgress(680)
        }
        start()
        refreshUpdate(.background)
    }

    private func installFromDiskImage(installed:[String:Any]?) {
        let systemApps = URL(fileURLWithPath:"/Applications",isDirectory:true)
        let userApps = fm.homeDirectoryForCurrentUser.appendingPathComponent("Applications",isDirectory:true)
        let running = NSRunningApplication.runningApplications(withBundleIdentifier:edgeBundleID)
        let runningApps = Set(running.compactMap{$0.bundleURL?.resolvingSymlinksInPath()})
        guard runningApps.count <= 1,
              !runningApps.contains(where:{ $0.path.hasPrefix("/Volumes/") || $0.path.contains("/AppTranslocation/") }) else {
            failDiskImageSetup(localized("Close the other copies of Tier0 Edge before continuing.","请先退出其他位置运行的 Tier0 Edge。"))
            return
        }
        let candidates = [systemApps,userApps].map{$0.appendingPathComponent("Tier0 Edge.app")}
        let target = runningApps.first ?? candidates.first(where:{fm.fileExists(atPath:$0.path)})
            ?? (fm.isWritableFile(atPath:systemApps.path) ? candidates[0] : candidates[1])
        let current = json(at:target.appendingPathComponent("Contents/Resources/runtime/package.json"))
        guard let next = json(at:runtime.appendingPathComponent("package.json")) else {
            failDiskImageSetup(localized("The installation package could not be read.","无法读取安装包。"))
            return
        }
        func matches(_ release:[String:Any]?) -> Bool {
            guard let source = next["sourceRevision"] as? String, !source.isEmpty,
                  let revision = next["revision"] as? Int, let site = next["siteProfile"] as? String else { return false }
            return release?["sourceRevision"] as? String == source &&
                release?["revision"] as? Int == revision &&
                release?["siteProfile"] as? String == site
        }
        func sameRelease(_ release:[String:Any]?) -> Bool {
            guard let version = next["productVersion"] as? String else { return false }
            return matches(release) && release?["productVersion"] as? String == version
        }
        let directSameRelease = sameRelease(installed) && (current == nil || sameRelease(current))
        let programStatus = json(at:root.appendingPathComponent("state/program-upgrade.json"))?["status"] as? [String:Any]
        let incompleteProgramUpgrade = ["running","queued"].contains(programStatus?["state"] as? String ?? "") ||
            ["recoveryRequired","rollingBack","rollbackVerifying","cleanupRequired"].contains(programStatus?["phase"] as? String ?? "")
        if matches(installed), matches(current), !incompleteProgramUpgrade,
           !fm.fileExists(atPath:root.appendingPathComponent("state/upgrade-pending.json").path) {
            openDiskImageInstallation(target, oldPID:nil, waitForServices:false)
            return
        }
        do {
            try fm.createDirectory(at:root,withIntermediateDirectories:true,attributes:[.posixPermissions:0o700])
            root = root.resolvingSymlinksInPath()
            try fm.createDirectory(at:root.appendingPathComponent("logs"),withIntermediateDirectories:true)
            if target.deletingLastPathComponent() == userApps && !fm.fileExists(atPath:userApps.path) {
                try fm.createDirectory(at:userApps,withIntermediateDirectories:true)
            }
        } catch { failDiskImageSetup(error.localizedDescription); return }
        let oldPID = json(at:root.appendingPathComponent("state/startup-progress.json"))?["pid"] as? Int32
        // Older desktop owners do not observe the program-upgrade marker.
        // Bind their graceful handover to this exact app, data supervisor and
        // transaction; the launcher independently verifies UID, paths and PPID.
        let ownerURL = root.appendingPathComponent("state/desktop-owner.json")
        let priorOwner = json(at:ownerURL)
        let handoverApp = running.first(where: { $0.bundleURL?.resolvingSymlinksInPath() == target.resolvingSymlinksInPath() })
        var handoverTimer:Timer?
        var installerHandoverPID:Int32?
        if installed != nil && !directSameRelease, let oldApp=handoverApp, let supervisorPID=oldPID,
           priorOwner == nil || priorOwner?["installerHandover"] as? Bool == true {
            do {
                let owner=try JSONSerialization.data(withJSONObject:["pid":oldApp.processIdentifier,"bundlePath":target.path,
                    "installerHandover":true,"supervisorPid":supervisorPID])
                try owner.write(to:ownerURL,options:.atomic)
                installerHandoverPID=oldApp.processIdentifier
                handoverTimer=Timer.scheduledTimer(withTimeInterval:0.2,repeats:true) { [weak self] timer in
                    guard let self, !oldApp.isTerminated,
                          oldApp.bundleURL?.resolvingSymlinksInPath() == target.resolvingSymlinksInPath(),
                          let transaction=self.json(at:self.root.appendingPathComponent("state/program-upgrade.json")),
                          transaction["dataRoot"] as? String == self.root.path,
                          transaction["controlRoot"] as? String == self.root.path,
                          transaction["programRoot"] as? String == target.appendingPathComponent("Contents/Resources/runtime").path,
                          let request=transaction["request"] as? [String:Any], let operation=request["operationId"] as? String,
                          (try? String(contentsOf:self.root.appendingPathComponent("state/program-upgrade-ui.request"),encoding:.utf8)) == operation,
                          let status=transaction["status"] as? [String:Any], status["state"] as? String == "running",
                          status["phase"] as? String == "stopping",
                          let goal=status["target"] as? [String:Any], goal["version"] as? String == next["productVersion"] as? String,
                          goal["revision"] as? Int == next["revision"] as? Int else { return }
                    _ = oldApp.terminate()
                    timer.invalidate()
                }
            } catch { failDiskImageSetup(error.localizedDescription); return }
        }
        maintenance = true
        maintenanceCommand(["--install-local-app",target.path,"--root",root.path],logOutput:true) { [weak self] result in
            guard let self else { return }
            handoverTimer?.invalidate()
            if let pid=installerHandoverPID, let owner=self.json(at:ownerURL),
               owner["installerHandover"] as? Bool == true, owner["pid"] as? Int32 == pid {
                try? fm.removeItem(at:ownerURL)
            }
            switch result {
            case .failure(let error): self.failDiskImageSetup(error.localizedDescription)
            case .success:
                // Existing-instance upgrades already restarted and verified the
                // installed owner through the program transaction.
                if installed != nil && !directSameRelease {
                    self.finishDiskImageSetup()
                    return
                }
                for app in running where !app.isTerminated { _ = app.terminate() }
                self.reopenAfterOldAppExits(target, running:running, oldPID:oldPID, deadline:Date().addingTimeInterval(15))
            }
        }
    }

    private func reopenAfterOldAppExits(_ target:URL, running:[NSRunningApplication], oldPID:Int32?, deadline:Date) {
        if running.allSatisfy({$0.isTerminated}) {
            openDiskImageInstallation(target, oldPID:oldPID, waitForServices:true)
        } else if Date() >= deadline {
            failDiskImageSetup(localized("Tier0 Edge was updated, but the previous app is still open. Quit it, then open Tier0 Edge from Applications.","Tier0 Edge 已更新，但旧应用仍在运行。请退出旧应用，再从“应用程序”打开 Tier0 Edge。"))
        } else {
            DispatchQueue.main.asyncAfter(deadline:.now()+0.25) { [weak self] in
                self?.reopenAfterOldAppExits(target, running:running, oldPID:oldPID, deadline:deadline)
            }
        }
    }

    private func openDiskImageInstallation(_ target:URL, oldPID:Int32?, waitForServices:Bool) {
        let configuration = NSWorkspace.OpenConfiguration()
        configuration.arguments = ["--data-root",root.path,"--remember-data-root","--confirmed-upgrade"]
        NSWorkspace.shared.openApplication(at:target,configuration:configuration) { _, error in
            DispatchQueue.main.async {
                if let error { self.failDiskImageSetup(error.localizedDescription) }
                else if waitForServices {
                    self.waitForUpdatedServices(self.root.appendingPathComponent("state/startup-progress.json"),
                                                oldPID:oldPID,deadline:Date().addingTimeInterval(240))
                } else { self.finishDiskImageSetup() }
            }
        }
    }

    private func finishDiskImageSetup() {
        maintenance = false
        closeProgress()
        NSApp.terminate(nil)
    }

    private func failDiskImageSetup(_ message:String) {
        maintenance = false
        closeProgress()
        showError(message)
        NSApp.terminate(nil)
    }

    func json(at url:URL) -> [String:Any]? {
        guard let data=try? Data(contentsOf:url) else { return nil }
        return (try? JSONSerialization.jsonObject(with:data)) as? [String:Any]
    }

    func failedBackup() -> URL? {
        guard let path=json(at:root.appendingPathComponent("state/upgrade-pending.json"))?["backup"] as? String,
              !path.isEmpty else {return nil}
        return URL(fileURLWithPath:path)
    }

    @objc func restoreUpgrade() {
        guard !maintenance, child?.isRunning != true, let backup=failedBackup(),
              let saved=json(at:backup.appendingPathComponent("backup.json"))?["from"] as? [String:Any] else {return}
        func matches(_ app:URL) -> Bool {
            guard let release=json(at:app.appendingPathComponent("Contents/Resources/runtime/package.json")) else {return false}
            return release["sourceRevision"] as? String == saved["sourceRevision"] as? String &&
                release["productVersion"] as? String == saved["productVersion"] as? String &&
                (release["revision"] as? Int ?? 0) == (saved["revision"] as? Int ?? 0) &&
                release["siteProfile"] as? String == saved["siteProfile"] as? String
        }
        let parent=Bundle.main.bundleURL.deletingLastPathComponent()
        let siblings=(try? fm.contentsOfDirectory(at:parent,includingPropertiesForKeys:nil)) ?? []
        var previous=siblings.filter{$0.lastPathComponent.hasPrefix(".tier0-upgrade-")}
            .flatMap{[$0.appendingPathComponent("Previous.app"),$0.appendingPathComponent("New.app")]}
            .first(where:matches)
        if previous == nil {
            let picker=NSOpenPanel()
            picker.title=localized("Choose the previous Tier0 Edge app","选择升级前的 Tier0 Edge 应用")
            picker.canChooseDirectories=false;picker.canChooseFiles=true
            guard picker.runModal() == .OK, let app=picker.url else {return}
            guard matches(app) else {
                showError(localized("The selected application does not match the backup.","所选应用与备份版本不匹配。"))
                return
            }
            previous=app
        }
        guard let app=previous else {return}
        let destination=NSSavePanel()
        destination.title=localized("Restore to a new data folder","恢复到新数据目录")
        destination.directoryURL=root.deletingLastPathComponent()
        destination.nameFieldStringValue=root.lastPathComponent+"-restored"
        guard destination.runModal() == .OK, let target=destination.url else {return}
        let restoreRoot=target.deletingLastPathComponent().resolvingSymlinksInPath().appendingPathComponent(target.lastPathComponent)
        maintenance=true
        maintenanceCommand(["--restore-backup",root.path,backup.path,restoreRoot.path]) { [weak self] result in
            guard let self=self else {return}
            self.maintenance=false
            switch result {
            case .failure(let error): self.showError(error.localizedDescription)
            case .success:
                let options=NSWorkspace.OpenConfiguration()
                options.createsNewApplicationInstance=true
                options.arguments=["--data-root",restoreRoot.path,"--remember-data-root"]
                NSWorkspace.shared.openApplication(at:app,configuration:options) { _, error in
                    DispatchQueue.main.async {
                        if let error=error {self.showError(error.localizedDescription)}
                        else {NSApp.terminate(nil)}
                    }
                }
            }
        }
    }

    func maintenanceCommand(_ args: [String], download:Bool = false, logOutput:Bool = false, progress: ((Int) -> Void)? = nil, completion: @escaping (Result<Data, Error>) -> Void) {
        let executable = runtime.appendingPathComponent("native-launcher")
        let language = self.language
        let logURL = root.appendingPathComponent("logs/upgrade.log")
        let writeLog = logOutput || progress != nil
        DispatchQueue.global(qos: .utility).async {
            let result: Result<Data, Error> = Result {
                let process = Process()
                let pipe = Pipe()
                process.executableURL = executable
                process.arguments = args
                var environment = ProcessInfo.processInfo.environment
                environment["TIER0_NATIVE_UI_LANGUAGE"] = language
                if download { environment["TIER0_NATIVE_UPDATE_CANCEL"] = "1" }
                process.environment = environment
                process.standardOutput = pipe
                process.standardError = pipe
                var log: FileHandle?
                if writeLog {
                    fm.createFile(atPath: logURL.path, contents: nil)
                    log = try? FileHandle(forWritingTo: logURL)
                }
                defer { try? log?.close() }
                try process.run()
                if download {
                    DispatchQueue.main.async { self.updateDownload = process }
                }
                let data: Data
                if let progress = progress {
                    var output = Data()
                    var pending = Data()
                    while true {
                        let chunk = pipe.fileHandleForReading.availableData
                        if chunk.isEmpty { break }
                        try? log?.write(contentsOf: chunk)
                        output.append(chunk)
                        pending.append(chunk)
                        while let newline = pending.firstIndex(of: 10) {
                            let line = String(decoding: pending[..<newline], as: UTF8.self)
                            pending.removeSubrange(...newline)
                            let prefix = "[upgrade-progress] "
                            if line.hasPrefix(prefix), let position = Int(line.dropFirst(prefix.count)) {
                                DispatchQueue.main.async { progress(position) }
                            }
                        }
                    }
                    data = output
                } else {
                    data = pipe.fileHandleForReading.readDataToEndOfFile()
                    try? log?.write(contentsOf:data)
                }
                process.waitUntilExit()
                guard process.terminationStatus == 0 else {
                    let output = String(decoding: data, as: UTF8.self)
                    let reason = writeLog ? (output.split(separator: "\n").last.map(String.init) ?? output) + "\n\n" + logURL.path : output
                    throw NSError(domain: "Tier0", code: Int(process.terminationStatus), userInfo: [NSLocalizedDescriptionKey: reason])
                }
                return data
            }
            DispatchQueue.main.async { completion(result) }
        }
    }


    func setProgress(_ position:Int) {
        guard let fill = progressFill else { return }
        progressPosition = max(progressPosition,min(position,1000))
        let applying = progressPosition >= 550
        let value = applying ? (progressPosition-550)*1000/450 : progressPosition*1000/550
        progressPercent?.stringValue = "\(value/10)%"
        fill.frame.size.width = 600*CGFloat(value)/1000
        if applying {
            progressTitle?.stringValue = t("update_install_heading")
            progressDetail?.stringValue = t("update_install_detail")
            progressStage?.stringValue = t("update_install_stage")
        }
    }

    func showUpdateProgress() {
        progressPosition = 0
        let title = t("update_window_title")
        let panel = LifecyclePanel(title:"Tier0 Edge · "+title,height:232,borderless:true)
        let heading = t("update_download_heading")
        let detail = t("update_download_detail")
        let stage = t("update_download_stage")
        progressTitle = panel.label(heading,40,40,600,38,size:28,weight:.medium)
        progressDetail = panel.label(detail,40,84,600,24,color:bisMuted)
        progressStage = panel.label(stage,40,139,470,24)
        progressPercent = panel.label("0%",520,132,120,38,size:28,weight:.medium,alignment:.right)
        let bar = panel.surface(40,186,600,6,color:bisBorder,radius:3)
        let fill = NSView(frame:NSRect(x:0,y:0,width:0,height:6))
        fill.wantsLayer = true
        fill.layer?.cornerRadius = 3
        fill.layer?.backgroundColor = bisLime.cgColor
        bar.addSubview(fill)
        progressFill = fill
        panel.onEscape = { [weak self] in self?.cancelUpdateDownload() }
        progressWindow = panel
        refreshTrayTooltip()
        panel.center()
        panel.makeKeyAndOrderFront(nil)
    }

    func closeProgress() {
        progressWindow?.close()
        progressWindow = nil
        progressFill = nil
        progressTitle = nil
        progressDetail = nil
        progressStage = nil
        progressPercent = nil
        updateDownload = nil
        waitingForDownloadCancel = false
        refreshTrayTooltip()
    }

    private func cancelUpdateDownload() {
        guard progressPosition < 550, !waitingForDownloadCancel,
              let process = updateDownload, process.isRunning else { return }
        waitingForDownloadCancel = true
        process.interrupt()
    }

    @objc func checkUpdate() { refreshUpdate(.confirm) }

    func confirmVersions(current:String, revision:UInt32, target:String, targetRevision:UInt32, detail:String) -> Bool {
        let panel = LifecyclePanel(title:"Tier0 Edge · "+t("update_window_title"),height:388)
        panel.heading(t("update_heading"),detail)
        panel.versionCard(x:40,label:t("update_current_version"),version:current,revision:revision,target:false)
        panel.icon("arrow",x:330,y:187,size:20)
        panel.versionCard(x:367,label:t("update_target_version"),version:target,revision:targetRevision,target:true)
        panel.divider(294)
        return panel.modal(t("update_action"),y:319)
    }

    func refreshUpdate(_ action: UpdateCheckAction) {
        guard !maintenance, !quitting, !startupUpgrade else { return }
        if checkingUpdate {
            if action != .background { queuedUpdateCheck = action }
            return
        }
        checkingUpdate = true
        lastUpdateCheck = Date()
        maintenanceCommand(["--check-update", root.path]) { [weak self] result in
            guard let self = self else { return }
            self.checkingUpdate = false
            if let queued = self.queuedUpdateCheck {
                self.queuedUpdateCheck = nil
                self.refreshUpdate(queued)
                return
            }
            do {
                let release = try JSONDecoder().decode(AvailableUpdate?.self, from:result.get())
                self.availableUpdate = release
                self.refreshTrayTooltip()
                guard action != .background, !self.maintenance, !self.quitting else { return }
                guard let release = release else {
                    self.showNotice(self.localized("No newer compatible package was found.","没有找到更新的兼容安装包。"))
                    return
                }
                self.confirmUpdate(release)
            } catch {
                if action != .background && !self.maintenance && !self.quitting {
                    self.showError(error.localizedDescription)
                }
            }
        }
    }


    func confirmUpdate(_ release: AvailableUpdate) {
        maintenance = true
        refreshTrayTooltip()
        let installed = json(at:runtime.appendingPathComponent("package.json"))
        guard confirmVersions(
            current:installed?["productVersion"] as? String ?? "dev", revision:installed?["revision"] as? UInt32 ?? 0,
            target:release.version, targetRevision:release.revision, detail:t("update_confirm_detail")
        ) else {
            maintenance = false
            refreshTrayTooltip()
            return
        }
        showUpdateProgress()
        maintenanceCommand(["--install-update", release.version, String(release.revision), root.path], download:true, progress: { [weak self] position in
            self?.setProgress(position)
        }) { [weak self] applied in
            guard let self else { return }
            switch applied {
            case .failure(let error):
                self.maintenance = false
                self.closeProgress()
                self.refresh()
                let failure = error as NSError
                if failure.domain == "Tier0" && failure.code == updateTargetChangedExitCode {
                    self.refreshUpdate(.confirm)
                } else if failure.domain != "Tier0" || failure.code != updateCanceledExitCode {
                    self.showError(error.localizedDescription)
                }
            case .success:
                // The durable worker owns stopping, switching, readiness and
                // rollback. The desktop remains responsive while it downloads.
                self.maintenance = false
                self.closeProgress()
                self.refresh()
            }
        }
    }

    func waitForUpdatedServices(_ path:URL, oldPID:Int32?, deadline:Date) {
        if let state = json(at:path), let pid = state["pid"] as? Int32, pid > 0, pid != oldPID {
            let services = state["services"] as? [[String:Any]] ?? []
            if state["phase"] as? String == "ready", kill(pid,0) == 0,
               services.contains(where:{ $0["id"] as? String == "backend" && $0["state"] as? String == "ready" }) {
                setProgress(1000)
                DispatchQueue.main.asyncAfter(deadline:.now()+0.2) {
                    self.finishDiskImageSetup()
                }
                return
            }
            if state["phase"] as? String == "failed" {
                maintenance = false
                closeProgress()
                NSApp.terminate(nil)
                return
            }
        }
        if Date() >= deadline {
            maintenance = false
            closeProgress()
            showError(localized("The updated services did not become ready in time.","更新后的服务未在规定时间内就绪。"))
            NSApp.terminate(nil)
            return
        }
        DispatchQueue.main.asyncAfter(deadline:.now()+1) { [weak self] in
            self?.waitForUpdatedServices(path,oldPID:oldPID,deadline:deadline)
        }
    }

    func desktopAction(_ action: String, silent: Bool = false, fromSetup: Bool = false, automatic: Bool = false) {
        guard action == "status" || canOpen, !stopping, !maintenance, !quitting, !desktopBusy else { return }
        if action == "status" {
            guard !statusBusy else { return }
            statusBusy = true
        } else {
            desktopBusy = true
            desktopGeneration += 1
        }
        let generation = desktopGeneration
        maintenanceCommand(["--root", root.path, "--desktop-action", action]) { [weak self] response in
            guard let self else { return }
            if action == "status" {
                self.statusBusy = false
                guard generation == self.desktopGeneration else { return }
            } else {
                self.desktopBusy = false
            }
            guard action == "status" || self.canOpen, !self.stopping, !self.maintenance, !self.quitting else { return }
            do {
                let result = try JSONDecoder().decode(DesktopResult.self, from: response.get())
                let isAuthorization = action == "device-start" || action == "device-reauthorize"
                if action == "status" || isAuthorization {
                    self.cloudStatusUnavailable = result.reason == "status_unavailable"
                    if !self.cloudStatusUnavailable { self.cloudResult = result }
                }
                self.refreshPopover()
                if action == "status" && self.canOpen { self.updateSetupAuthorization(result) }
                if fromSetup {
                    self.updateSetupAuthorization(result)
                    if automatic && result.reused == true {
                        self.setupPopover.performClose(nil)
                    } else {
                        self.finishSetupAuthorization(result.url)
                    }
                    return
                }
                if isAuthorization, result.phase == "failed" || result.phase == "reauthorize", let message = result.message, !silent {
                    self.showError(message)
                }
                if (action == "platform" || action == "access-password" || isAuthorization),
                   let url = result.url, !NSWorkspace.shared.open(url), !silent {
                    self.showError(self.localized("Could not open the browser.","无法打开浏览器。"))
                }
            } catch {
                if action == "status" {
                    self.cloudStatusUnavailable = true
                    self.refreshPopover()
                }
                if fromSetup { self.finishSetupAuthorization(nil) }
                if !silent { self.showError(error.localizedDescription) }
            }
        }
    }
    @objc func start() {
        guard child?.isRunning != true, !quitting, !maintenance else { return }
        didShowFailure = false
        stopping = false
        updateTray("starting")
        do {
            try fm.createDirectory(at:root.appendingPathComponent("logs"),withIntermediateDirectories:true)
            let path = root.appendingPathComponent("logs/launcher.log").path
            if !fm.fileExists(atPath:path) { fm.createFile(atPath:path,contents:nil) }
            let log = try FileHandle(forWritingTo:URL(fileURLWithPath:path))
            defer { try? log.close() }
            try log.seekToEnd()
            let process = Process()
            process.executableURL = runtime.appendingPathComponent("native-launcher")
            process.arguments = ["--root",root.path,"--no-browser"]
            process.standardOutput = log
            process.standardError = log
            try process.run()
            child = process
        } catch {
            if startupUpgrade {
                startupUpgrade = false
                closeProgress()
            }
            updateTray("failed")
            showError(error.localizedDescription)
        }
    }

    func requestStop() throws {
        try Data("stop".utf8).write(to:root.appendingPathComponent("stop.request"))
        stopping = true
        updateTray("stopping")
    }

    @objc func restartServices() {
        guard needsRestart, !maintenance, !quitting, !stopping, restartRequestedAt == nil, !desktopBusy else { return }
        if child?.isRunning != true {
            start()
            return
        }
        do {
            try requestStop()
            restartRequestedAt = Date()
        } catch { showError(error.localizedDescription) }
    }

    @objc func quit() {
        guard !maintenance, !quitting else { return }
        restartRequestedAt = nil
        guard child?.isRunning == true else { NSApp.terminate(nil); return }
        do {
            if !stopping { try requestStop() }
            quitting = true
            quittingAt = Date()
        } catch {
            showError(error.localizedDescription)
        }
    }

    func applicationShouldTerminate(_ sender:NSApplication) -> NSApplication.TerminateReply {
        if maintenance { return .terminateCancel }
        guard child?.isRunning == true else { return .terminateNow }
        quit()
        return .terminateCancel
    }

    func refresh() {
        let upgradeRequest=root.appendingPathComponent("state/program-upgrade-ui.request")
        if !quitting, let requested=try? String(contentsOf:upgradeRequest,encoding:.utf8),
           let transaction=json(at:root.appendingPathComponent("state/program-upgrade.json")),
           transaction["dataRoot"] as? String == root.resolvingSymlinksInPath().path,
           transaction["programRoot"] as? String == runtime.resolvingSymlinksInPath().path,
           let request=transaction["request"] as? [String:Any], request["operationId"] as? String == requested,
           let status=transaction["status"] as? [String:Any], status["state"] as? String == "running" {
            // The detached worker takes over progress and restart once it has
            // verified the candidate. Let this owner release the installation.
            maintenance = false
            closeProgress()
            quit()
        }
        if progressWindow != nil && !startupUpgrade { return }
        if child?.isRunning != true {
            stopping = false
            if quitting {
                quitting = false
                timer?.invalidate()
                NSApp.terminate(nil)
                return
            }
            if restartRequestedAt != nil {
                restartRequestedAt = nil
                start()
                return
            }
        }
        if let since = restartRequestedAt, Date().timeIntervalSince(since) > 90 {
            restartRequestedAt = nil
            stopping = false
            showError(t("stop_timeout"))
        }
        if quitting, let since = quittingAt, Date().timeIntervalSince(since) > 90 {
            quitting = false
            stopping = false
            showError(t("stop_timeout"))
        }
        guard !reading else { return }
        reading = true
        let selectedLanguage = language
        let dataRoot = root.path
        let executable = runtime.appendingPathComponent("native-launcher")
        DispatchQueue.global(qos:.utility).async { [weak self] in
            let process = Process()
            let pipe = Pipe()
            process.executableURL = executable
            process.arguments = ["--root",dataRoot,"--status-json","--language",selectedLanguage]
            process.standardOutput = pipe
            process.standardError = FileHandle.nullDevice
            var snapshot: [String:Any] = [:]
            do {
                try process.run()
                let data = pipe.fileHandleForReading.readDataToEndOfFile()
                process.waitUntilExit()
                if process.terminationStatus == 0 {
                    snapshot = (try? JSONSerialization.jsonObject(with:data)) as? [String:Any] ?? [:]
                }
            } catch {}
            let result = snapshot
            DispatchQueue.main.async {
                guard let self = self else { return }
                self.reading = false
                if !self.maintenance { self.render(result) }
            }
        }
    }

    func render(_ status:[String:Any]) {
        let active = child?.isRunning == true
        let sameProcess = (status["pid"] as? Int) == Int(child?.processIdentifier ?? -1)
        let services = status["services"] as? [[String:Any]] ?? []
        let phase = status["phase"] as? String ?? "unknown"
        let ready = active && sameProcess && !stopping && phase == "ready" &&
            services.contains { $0["id"] as? String == "backend" && $0["state"] as? String == "ready" }
        let canReadCloud = child != nil || needsRestart
        if canReadCloud && !desktopBusy && !statusBusy && Date().timeIntervalSince(lastCloudStatus) >= 5 {
            lastCloudStatus = Date()
            desktopAction("status", silent:true)
        }
        if startupUpgrade && ready {
            startupUpgrade = false
            setProgress(1000)
            closeProgress()
        }
        if let process = child, !active, process.terminationStatus != 0 {
            if startupUpgrade {
                startupUpgrade = false
                closeProgress()
            }
            updateTray("failed")
            if !didShowFailure {
                didShowFailure = true
                showError(sameProcess && phase == "failed" ? (status["notice"] as? String ?? t("startup_failed")) : t("startup_failure_detail"))
            }
            return
        }
        let failed = phase == "ready" && services.contains { $0["state"] as? String == "failed" }
        let trayPhase: String
        if !active { trayPhase = "stopped" }
        else if stopping { trayPhase = "stopping" }
        else if !sameProcess { trayPhase = "starting" }
        else { trayPhase = failed ? "failed" : phase }
        updateTray(trayPhase,canOpen:ready)
    }
}
let app=NSApplication.shared
app.setActivationPolicy(.accessory)
let controller=Controller();app.delegate=controller;app.run()
