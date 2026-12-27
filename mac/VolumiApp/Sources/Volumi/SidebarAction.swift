import SwiftUI

// A native button owns the full row, including whitespace inside a scroll view.
struct SidebarAction: NSViewRepresentable {
    let title: String
    let symbol: String
    var bordered = false
    var menu: (title: String, action: () -> Void)?
    let action: () -> Void
    @Environment(\.isEnabled) private var enabled

    final class Row: NSButton {
        var perform: (() -> Void)?
        override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }
        var choose: (() -> Void)?
        @objc func invoke() { perform?() }
        @objc func invokeMenu() { choose?() }
    }

    func makeNSView(context: Context) -> Row {
        let button = Row()
        button.isBordered = bordered
        if bordered { button.bezelStyle = .rounded }
        button.alignment = bordered ? .center : .left
        button.imagePosition = .imageLeading
        button.imageScaling = .scaleProportionallyDown
        button.setButtonType(.momentaryPushIn)
        button.font = .systemFont(ofSize: NSFont.systemFontSize)
        button.target = button
        button.action = #selector(Row.invoke)
        button.setContentHuggingPriority(.defaultLow, for: .horizontal)
        button.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        return button
    }

    func updateNSView(_ button: Row, context: Context) {
        button.title = title
        button.lineBreakMode = .byTruncatingMiddle
        button.toolTip = title
        button.image = symbol.isEmpty ? nil : NSImage(systemSymbolName: symbol, accessibilityDescription: nil)
        button.contentTintColor = bordered ? nil : NSColor(DriveTheme.paper)
        button.setAccessibilityLabel(title)
        button.perform = action
        button.isEnabled = enabled
        button.choose = menu?.action
        guard let menu else { return button.menu = nil }
        if button.menu?.items.first?.title != menu.title {
            button.menu = NSMenu()
            button.menu?.addItem(withTitle: menu.title, action: #selector(Row.invokeMenu), keyEquivalent: "").target = button
        }
    }
}

// Let AppKit remember manual divider changes in this application's defaults.
// Offscreen renderers never read or write a saved split position.
struct SidebarDividerPreference: NSViewRepresentable {
    final class Anchor: NSView {
        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            guard window != nil, !ClickCheck.enabled,
                  !CommandLine.arguments.contains("--capture-ui") else { return }
            var cursor = superview
            while let view = cursor {
                if let split = view as? NSSplitView, split.isVertical {
                    if split.autosaveName == nil { split.autosaveName = "VolumiBrowserSidebar" }
                    return
                }
                cursor = view.superview
            }
        }
        override func hitTest(_ point: NSPoint) -> NSView? { nil }
    }
    func makeNSView(context: Context) -> Anchor { Anchor() }
    func updateNSView(_ nsView: Anchor, context: Context) {}
}
