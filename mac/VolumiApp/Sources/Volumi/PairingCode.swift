import SwiftUI

enum PairingCode {
    // Keep partially typed input distinct from a complete code. Validate
    // ASCII before case folding so a pasted Unicode expansion cannot pass.
    static func prefix(_ raw: String) -> String? {
        guard raw.utf8.count <= 7 else { return nil }
        var output: [UInt8] = []
        for (index, byte) in raw.utf8.enumerated() {
            if index == 3 && (byte == 45 || byte == 32) { continue }
            let c = (97...122).contains(byte) ? byte - 32 : byte
            guard output.count < 6, "ABCDEFGHJKLMNPQRSTUVWXYZ23456789".utf8.contains(c) else { return nil }
            output.append(c)
        }
        return String(decoding: output, as: UTF8.self)
    }

    static func submission(_ raw: String, short: Bool) -> String? {
        if short {
            guard let value = prefix(raw), value.count == 6 else { return nil }
            return value
        }
        // Legacy server codes are 16 random bytes encoded as hex. Never
        // route a short code to a manually entered or unverified endpoint.
        guard raw.utf8.count == 32, raw.utf8.allSatisfy({ "0123456789abcdefABCDEF".utf8.contains($0) })
        else { return nil }
        return raw
    }
}

#if VOLUMI_PAIRING_TEST
@main struct PairingCodeCheck {
    static func main() {
        for separator in ["", "-", " "] {
            let input = "Ab2" + separator + "zJ9"
            precondition(PairingCode.submission(input, short: true) == "AB2ZJ9")
            precondition(PairingCode.submission(input, short: false) == nil)
            for length in 0..<input.count {
                let partial = String(input.prefix(length))
                precondition(PairingCode.prefix(partial) != nil)
                precondition(PairingCode.submission(partial, short: true) == nil)
            }
        }
        for bad in ["ABCD12", "ABCD0Z", "AbIcc2", "AAo123", "ABCDEFZ", "AB-DEFG",
                    "ABCD EF", "ABC  DE", "ABC--DE", "ABCDEF\n", "ßCDEF", "KBCDEF", "ABC\tDEF"] {
            precondition(PairingCode.submission(bad, short: true) == nil)
        }
        let long = String(repeating: "ab23", count: 8)
        precondition(PairingCode.submission(long, short: false) == long)
        precondition(PairingCode.submission(long, short: true) == nil)
        for letter in "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" {
            precondition(PairingCode.submission("abcde" + String(letter).lowercased(), short: true) == "ABCDE" + String(letter))
        }
        print("PASS short pairing alphabet, separators, prefixes, invalid input and legacy isolation")
    }
}
#else
/// One native secure editor keeps paste, deletion and VoiceOver in one tab
/// stop. The six visual slots expose only completion, never the characters.
struct ShortPairingField: View {
    @Binding var code: String
    @FocusState private var focused: Bool
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    @State private var invalid = false

    private var input: Binding<String> {
        Binding(get: { code }, set: { raw in
            // A code copied from a terminal often ends with a line break.
            let normalized = PairingCode.prefix(raw.trimmingCharacters(in: .whitespacesAndNewlines))
            invalid = normalized == nil
            code = normalized ?? code
        })
    }

    var body: some View {
        let theme = DriveTheme(scheme, contrast)
        VStack(alignment: .leading, spacing: 5) {
            SecureField("", text: input)
                .textFieldStyle(.plain)
                .focused($focused)
                .frame(width: 258, height: 37)
                .overlay {
                    HStack(spacing: 6) {
                        ForEach(0..<6, id: \.self) { index in
                            let active = focused && index == min(code.count, 5)
                            RoundedRectangle(cornerRadius: 7)
                                .fill(Color(nsColor: .textBackgroundColor))
                                .overlay {
                                    if index < code.count {
                                        Circle().fill(.primary).frame(width: 8, height: 8)
                                    } else if active {
                                        Capsule().fill(theme.symbol).frame(width: 2, height: 17)
                                    }
                                }
                                .overlay(RoundedRectangle(cornerRadius: 7)
                                    .strokeBorder(active ? theme.symbol : (contrast == .increased ? .primary : .secondary),
                                                  lineWidth: active ? 2 : 1))
                                .padding(.leading, index == 3 ? 6 : 0)
                        }
                    }
                    .background(scheme == .dark ? DriveTheme.ink : DriveTheme.paper)
                    .allowsHitTesting(false).accessibilityHidden(true)
                }
                .contentShape(Rectangle())
                .simultaneousGesture(TapGesture().onEnded { focused = true })
                .accessibilityLabel("Six-character pairing code")
                .accessibilityValue("\(code.count) of 6 characters entered")
                .accessibilityHint("Type or paste the code, then choose Connect.")
                .clickTarget("code")
            if invalid {
                Label("Enter six letters or digits. Skip I, O, 0 and 1.", systemImage: "exclamationmark.circle")
                    .font(.caption).foregroundStyle(.primary)
            } else {
                Text("Use the code within 2 minutes of creating it.").font(.caption).foregroundStyle(.secondary)
            }
        }
    }
}
#endif
