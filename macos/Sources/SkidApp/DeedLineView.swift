import AppKit
import SkidCore

extension StripMark {
    @MainActor func draw(_ t: AppTheme, dy: CGFloat = 0) {
        let color: NSColor = switch tone {
        case .mid: t.mid
        case .ink: t.ink
        case .good: t.good
        case .bad: t.bad
        case .faint: t.faint
        }
        color.set()
        let box = rect.offsetBy(dx: 0, dy: dy)
        if hollow { NSBezierPath(rect: box.insetBy(dx: 0.5, dy: 0.5)).stroke() }
        else { box.fill() }
    }
}

@MainActor func styled(_ text: String, _ style: TypeStyle, _ color: NSColor) -> NSMutableAttributedString {
    var attrs = style.attributes
    attrs[.foregroundColor] = color
    return NSMutableAttributedString(string: text, attributes: attrs)
}

extension LedgerRow {
    @MainActor func status(_ t: AppTheme, pending: Set<RawUTF8>, now: Int64) -> NSAttributedString {
        let seconds = deed.seconds(until: now), duration = formatDuration(seconds: seconds)
        let style = TypeStyle(12, 16)
        let text: String
        switch deed {
        case .tool(let tool):
            switch tool.state {
            case .failed:
                let value = styled("failed", TypeStyle(12, 16, 550), t.bad)
                value.append(styled(" " + duration, style, t.mid))
                return value
            case .stopped: text = "stopped after " + duration
            case .running: text = duration
            case .done: text = seconds < 1 ? "" : duration
            }
        case .ask(let ask):
            text = switch ask.status {
            case .open: ask.isPending(pending) ? waitingWord(for: ask.card) : "expired"
            case .accepted: "allowed after " + duration
            case .declined: "denied"
            case .answered: "answered"
            case .cancelled: "cancelled"
            case .expired: "expired"
            }
        }
        return styled(text, style, t.mid)
    }
}

final class LedgerMark: Panel {
    let row: LedgerRow
    private let pending: Set<RawUTF8>
    init(_ row: LedgerRow, pending: Set<RawUTF8>) {
        self.row = row
        self.pending = pending
        super.init(frame: .zero)
    }
    required init?(coder: NSCoder) { nil }

    override func draw(_ dirtyRect: NSRect) {
        let group = Beat(id: row.id, deeds: [row.deed])
        let strip = layoutStrip(groups: [group], maxWidth: 40, nowMs: Int64(Date().timeIntervalSince1970 * 1000),
                                pendingIDs: pending, trueDuration: true)
        strip.marks[0].draw(t)
    }
}

class StripLine: Panel {
    fileprivate let edge: CGFloat
    fileprivate(set) var strip: StripLayout
    private let toggle: ((Bool) -> Void)?

    fileprivate init(_ strip: StripLayout, width: CGFloat, found: Int, toggle: ((Bool) -> Void)?) {
        self.strip = strip
        self.toggle = toggle
        let title = "\(found) found"
        let chipWidth = found > 0 ? ceil(title.size(withAttributes: TypeStyle(11, 14).attributes).width) + 12 : 0
        edge = chipWidth > 0 ? width - chipWidth - 8 : width
        super.init(frame: NSRect(x: 14, y: 0, width: width, height: strip.height + 6))
        if chipWidth > 0 {
            let chip = box(width - chipWidth, 4, chipWidth, 14, .clear, border: t.ink)
            chip.label(title, 6, 0, chipWidth - 12, 14, 11)
        }
        if toggle != nil {
            setAccessibilityElement(true)
            setAccessibilityRole(.button)
            addTrackingArea(.init(rect: .zero, options: [.activeInKeyWindow, .inVisibleRect, .mouseEnteredAndExited, .mouseMoved], owner: self))
        }
    }
    required init?(coder: NSCoder) { nil }

    convenience init(merging beats: [Beat], items: Int, width: CGFloat, now: Int64, pending: Set<RawUTF8>, found: Int,
                     toggle: ((Bool) -> Void)?) {
        let groups = beats.filter { !$0.deeds.isEmpty }
        let summary = beats.isEmpty && items > 0 ? "\(items) item\(items == 1 ? "" : "s")" : mergedReadout(beats)
        let t = AppTheme(NSApp.effectiveAppearance)
        let value = styled(summary, TypeStyle(12, 16), t.mid)
        let failure = (summary as NSString).range(of: #"\d+ failed"#, options: .regularExpression)
        if failure.location != NSNotFound {
            value.addAttributes([.foregroundColor: t.bad, .font: TypeStyle(12, 16, 550).font], range: failure)
        }
        let room = toggle == nil ? max(0, width - ceil(value.size().width) - 12) : width
        let layout = layoutStrip(groups: room > 0 ? groups : [], maxWidth: room, nowMs: now, pendingIDs: pending)
        self.init(toggle == nil ? layout.firstRow : layout, width: width, found: found, toggle: toggle)
        var left = strip.marks.isEmpty ? 0 : strip.width + 8
        if toggle != nil && left > 0 && left + value.size().width + 4 > edge {
            frame.size.height += 16
            left = 0
        }
        subviews.first?.frame.origin.y = bounds.height - 18
        let field = NSTextField(labelWithAttributedString: value)
        field.lineBreakMode = .byTruncatingTail
        put(field, left, bounds.height - 19, edge - left, 16)
        guard toggle != nil else { return }
        let actions = groups.reduce(0) { $0 + $1.deeds.count }
        let words = summary.components(separatedBy: " · ").dropFirst(actions > 0 ? 1 : 0)
        let count = actions > 0 ? "\(actions) action\(actions == 1 ? "" : "s")" : ""
        setAccessibilityLabel((["open work", count] + words).filter { !$0.isEmpty }.joined(separator: ", "))
    }

    override func hitTest(_ point: NSPoint) -> NSView? { toggle == nil || super.hitTest(point) == nil ? nil : self }
    override func accessibilityPerformPress() -> Bool { toggle?(false); return toggle != nil }
    override func mouseDown(with event: NSEvent) { toggle?(event.modifierFlags.contains(.option)) }
    override func mouseEntered(with event: NSEvent) { paint(t.tint); mouseMoved(with: event) }
    override func mouseExited(with event: NSEvent) { paint(.clear) }
    override func draw(_ dirtyRect: NSRect) {
        for mark in strip.marks { mark.draw(t, dy: 3) }
    }
}

final class DeedLineView: StripLine {
    let beat: Beat
    let opened: Bool
    private let pending: Set<RawUTF8>
    private let readout = NSTextField(labelWithString: ""), suffixLabel = NSTextField(labelWithString: "")
    private var hover: Int?

    init(_ beat: Beat, width: CGFloat, now: Int64, pending: Set<RawUTF8>, opened: Bool, found: Int,
         toggle: @escaping (Bool) -> Void) {
        self.beat = beat
        self.pending = pending
        self.opened = opened
        let strip = layoutStrip(groups: [beat], maxWidth: width - 132, nowMs: now, pendingIDs: pending)
        super.init(strip, width: width, found: opened ? 0 : found, toggle: toggle)
        addSubview(readout)
        addSubview(suffixLabel)
        readout.lineBreakMode = .byTruncatingTail
        suffixLabel.lineBreakMode = .byTruncatingTail
        if opened { paint(t.tint) }
        showReadout(now)
    }
    required init?(coder: NSCoder) { nil }

    override func mouseExited(with event: NSEvent) {
        if !opened { paint(.clear) }
        peek(at: nil)
    }
    override func mouseMoved(with event: NSEvent) { peek(at: convert(event.locationInWindow, from: nil)) }

    func peek(at point: NSPoint?) {
        hover = point.flatMap { p in
            strip.marks.firstIndex { mark in
                let row = floor(mark.rect.minY / 16) * 16
                let y = min(strip.height - 1, max(0, p.y - 3))
                return y >= row && y < row + 16 && p.x >= mark.rect.minX - 1 && p.x <= mark.rect.maxX + 1
            }
        }
        showReadout(Int64(Date().timeIntervalSince1970 * 1000))
    }

    func step(_ now: Int64, pen: Bool) {
        if beat.closedMs == nil {
            let gap = pen ? Double(max(0, now - (beat.deeds.last?.endMs ?? now))) / 1000 : nil
            strip = layoutStrip(groups: [beat], maxWidth: bounds.width - 132, nowMs: now, pendingIDs: pending, penGapSeconds: gap)
            frame.size.height = strip.height + 6
            needsDisplay = true
        }
        showReadout(now)
    }

    private func showReadout(_ now: Int64) {
        let deeds = beat.deeds, t = t, regular = TypeStyle(12, 16), mono = TypeStyle(11, 16, mono: true)
        let value = NSMutableAttributedString()
        var right = false, suffix = ""
        let active = deeds.filter { $0.active(pendingIDs: pending) }
        let errors = deeds.compactMap { if case .tool(let tool) = $0, tool.state == .failed { $0.object } else { nil } }
        let asks = active.compactMap { if case .ask(let a) = $0 { a } else { nil } }
        let label = ["\(deeds.count) actions"] + errors.map { $0.isEmpty ? "failed" : "failed " + $0 } + asks.map { waitingWord(for: $0.card) + " " + $0.label }
        setAccessibilityLabel(label.joined(separator: ", "))
        if let i = hover {
            let d = deeds[i]
            value.append(styled("\(i + 1) of \(deeds.count) · \(d.verb) ", regular, t.mid))
            value.append(styled(d.object, mono, t.ink))
            if case .ask(let a) = d, a.endMs == nil && !a.isPending(pending) { suffix = " · expired" }
            else { suffix = " · " + formatDuration(seconds: d.seconds(until: now)) }
        } else if beat.closedMs == nil || !active.isEmpty {
            right = true
            if let ask = asks.first {
                value.append(styled(ask.label, mono, t.ink))
                suffix = waitingWord(for: ask.card)
            } else if let d = active.first(where: { $0.seconds(until: now) >= 3 }) {
                value.append(styled(d.object, mono, t.mid))
                suffix = formatDuration(seconds: d.seconds(until: now))
            } else if let failure = errors.last {
                value.append(styled("failed", TypeStyle(12, 16, 550), t.bad))
                if !failure.isEmpty { value.append(styled(" " + failure, mono, t.ink)) }
            }
        } else {
            value.append(styled(String(deeds.count), regular, t.mid))
            for exception in buildReadoutExceptions(deeds, pendingIDs: pending) {
                value.append(styled(" · ", regular, t.mid))
                if exception.hasPrefix("failed ") {
                    value.append(styled("failed", TypeStyle(12, 16, 550), t.bad))
                    value.append(styled(String(exception.dropFirst(6)), regular, t.mid))
                } else { value.append(styled(exception, regular, exception.hasPrefix("edit ") ? t.ink : t.mid)) }
            }
        }
        let left = strip.width + (right ? 12 : 8), y = bounds.height - 19
        let avail = max(0, edge - left)
        let tagW = suffix.isEmpty ? 0 : min(avail, ceil(suffix.size(withAttributes: regular.attributes).width) + 4)
        let gap: CGFloat = tagW > 0 ? 4 : 0
        let w = max(0, min(avail - tagW - gap, ceil(value.size().width) + 4))
        let x = right ? edge - tagW - (w > 0 ? gap : 0) - w : left
        readout.attributedStringValue = value
        readout.frame = NSRect(x: x, y: y, width: w, height: 16)
        suffixLabel.attributedStringValue = styled(suffix, regular, t.ink)
        suffixLabel.frame = NSRect(x: x + w + (w > 0 ? gap : 0), y: y, width: tagW, height: 16)
    }
}
