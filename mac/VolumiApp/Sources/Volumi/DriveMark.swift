import SwiftUI

/// Use the supplied two-panel mark on light surfaces and the mono master on dark.
/// Full-strength rust is for decorative accents only, never status or text.
struct DriveTheme {
    static let olive = 0x42472D
    static let rust = 0xC4663D
    static let darkOlive = 0xF8F7F2
    static let darkRust = 0xE99670

    static func rgb(_ value: Int) -> NSColor {
        NSColor(srgbRed: CGFloat(value >> 16) / 255,
                green: CGFloat((value >> 8) & 255) / 255,
                blue: CGFloat(value & 255) / 255, alpha: 1)
    }

    let symbol: Color
    let detail: Color
    let action: Color
    var informationSurface: Color { symbol.opacity(0.08) }

    init(_ scheme: ColorScheme, _ contrast: ColorSchemeContrast) {
        if contrast == .increased {
            symbol = scheme == .dark ? .white : .black
            detail = symbol
            action = .accentColor
        } else {
            symbol = Color(nsColor: Self.rgb(scheme == .dark ? Self.darkOlive : Self.olive))
            detail = Color(nsColor: Self.rgb(scheme == .dark ? Self.darkRust : Self.rust))
            action = scheme == .dark ? .accentColor : symbol
        }
    }

    static let caution = Color(nsColor: .systemOrange)
    static let connected = Color(nsColor: .systemGreen)
    static let warningSurface = caution.opacity(0.10)
    static let sidebar: Material = .bar
    static let storageSymbol = "externaldrive.connected.to.line.below"
}

struct DriveMark: View {
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    static func resource(_ role: String) -> NSImage? {
        guard let url = Bundle.main.url(forResource: "Volumi-Portal-" + role, withExtension: "png")
        else { return nil }
        return NSImage(contentsOf: url)
    }
    static let menuIcon: NSImage = {
        let url = Bundle.main.url(forResource: "Volumi-Portal-Mono", withExtension: "svg")
        let image = url.flatMap { NSImage(contentsOf: $0) } ?? resource("Mono") ?? NSImage()
        image.size = NSSize(width: 21, height: 21 * 138.0 / 208.0)
        image.isTemplate = true
        image.accessibilityDescription = "Volumi"
        return image
    }()
    static let menuAlert: NSImage = {
        let warning = NSImage(systemSymbolName: "exclamationmark.triangle.fill", accessibilityDescription: nil) ?? NSImage()
        let mark = menuIcon.size, height = max(mark.height, warning.size.height)
        let image = NSImage(size: NSSize(width: mark.width + 3 + warning.size.width, height: height), flipped: false) { _ in
            menuIcon.draw(in: NSRect(x: 0, y: (height - mark.height) / 2, width: mark.width, height: mark.height))
            warning.draw(in: NSRect(x: mark.width + 3, y: (height - warning.size.height) / 2,
                                    width: warning.size.width, height: warning.size.height))
            return true
        }
        image.isTemplate = true
        image.accessibilityDescription = "Volumi needs attention"
        return image
    }()
    static let original = resource("Symbol")
    static let template = resource("Mono")
    var size: CGFloat = 92
    var increasedContrast = false
    var body: some View {
        let mono = increasedContrast || scheme == .dark || contrast == .increased
        if let artwork = mono ? Self.template : Self.original {
          Image(nsImage: artwork)
            .renderingMode(mono ? .template : .original)
            .resizable().interpolation(.high).scaledToFit()
            .foregroundStyle(scheme == .dark ? Color.white : .black)
            .frame(width: size, height: size * 138 / 208)
            .accessibilityHidden(true)
        }
    }
}

extension DriveTheme {
    static let paper = Color(nsColor: rgb(0xF8F7F2))
    static let ink = Color(nsColor: rgb(0x191B15))
    static let accent = Color(nsColor: rgb(rust))
    static let rustInk = Color(nsColor: rgb(0x954321))
    static let leaf = Color(nsColor: rgb(olive))
    static let nightLeaf = Color(nsColor: rgb(0x2C301F))
}

/// Explicit fills keep the primary action identifiable in inactive windows too.
struct PortalAction: ButtonStyle {
    @Environment(\.isEnabled) private var enabled
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    func makeBody(configuration: Configuration) -> some View {
        let dark = scheme == .dark
        let fill = contrast == .increased ? Color.primary :
            dark ? Color(nsColor: DriveTheme.rgb(DriveTheme.darkRust)) : DriveTheme.rustInk
        configuration.label.font(.body.weight(.semibold))
            .foregroundStyle(dark ? Color.black : Color.white)
            .padding(.horizontal, 14).padding(.vertical, 7)
            .background(fill, in: Capsule())
            .overlay(Capsule().fill(Color.black.opacity(configuration.isPressed ? 0.16 : 0)))
            .opacity(enabled ? 1 : 0.5)
            .contentShape(Capsule())
    }
}
