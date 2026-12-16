import Foundation

// Swift String equality folds canonical equivalents. Git and the hub compare bytes.
public struct RawUTF8: Hashable, Sendable {
    public let raw: String
    public init(_ raw: String) { self.raw = raw }
    public static func == (lhs: Self, rhs: Self) -> Bool { lhs.raw.utf8.elementsEqual(rhs.raw.utf8) }
    public func hash(into hasher: inout Hasher) {
        for byte in raw.utf8 { hasher.combine(byte) }
    }
}

public enum DiffStatusBadge: String, Sendable {
    case unmerged = "U", untracked = "?", deletedAndUntracked = "D?", deleted = "D"
    case renamed = "R", added = "A", modified = "M"

    public enum Tone: Sendable { case good, bad, neutral }
    public var tone: Tone {
        switch self {
        case .unmerged, .deletedAndUntracked, .deleted: .bad
        case .added, .untracked: .good
        case .renamed, .modified: .neutral
        }
    }
}

public struct GroupedDiffFile: Equatable, Sendable {
    public let path: RawUTF8
    public let badge: DiffStatusBadge
    public let isDeleted, isDir: Bool
    public var isUntrackedDir: Bool { badge == .untracked && isDir }
    public var canOpenInEditor: Bool { !isDeleted && !isDir }

    fileprivate init(path: RawUTF8, records: [Skid_V1_DiffFile]) {
        self.path = path
        isDeleted = records.allSatisfy(\.isDeleted)
        isDir = records.contains(where: \.isDir)
        let statuses = records.map(\.status)
        let deletion = statuses.contains { $0.contains("D") }
        if statuses.contains(where: { ["DD", "AU", "UD", "UA", "DU", "AA", "UU"].contains($0) }) {
            badge = .unmerged
        } else if statuses.allSatisfy({ $0 == "??" }) {
            badge = .untracked
        } else if deletion && !isDeleted && statuses.contains("??") {
            badge = .deletedAndUntracked
        } else if isDeleted || deletion {
            badge = .deleted
        } else if statuses.contains(where: { $0.contains("R") || $0.contains("C") }) {
            badge = .renamed
        } else {
            badge = statuses.contains { $0.contains("A") } ? .added : .modified
        }
    }
}

public struct DiffListingMetadata: Equatable, Sendable {
    public let isGitRepo: Bool
    public let branch, repoRoot: String
    public let files: [GroupedDiffFile]
    public let truncated: Bool

    public init(_ payload: Skid_V1_DiffPayload) {
        isGitRepo = payload.isGitRepo
        branch = payload.branch
        repoRoot = payload.repoRoot
        truncated = payload.truncated
        var groups = Dictionary(grouping: payload.files) { RawUTF8($0.path) }
        files = payload.files.compactMap { record in
            let path = RawUTF8(record.path)
            return groups.removeValue(forKey: path).map { GroupedDiffFile(path: path, records: $0) }
        }
    }

    public var hasUntrackedDirs: Bool { files.contains(where: \.isUntrackedDir) }

    public func ordinal(of path: RawUTF8) -> Int? {
        guard !truncated, !hasUntrackedDirs else { return nil }
        return files.firstIndex { $0.path == path }.map { $0 + 1 }
    }
}

public struct ParsedDiff: Equatable, Sendable {
    public struct Line: Equatable, Sendable {
        public enum Kind: Character, Sendable { case context = " ", add = "+", del = "-" }
        public let kind: Kind
        public let text: String
    }
    public struct Hunk: Equatable, Sendable {
        public let header: String
        public let lines: [Line]
    }

    public let hunks: [Hunk]
    public let metadata: [String]
    public let additions, deletions: Int
    public let isBinary, isTruncated: Bool
    public var isEmptyPatch: Bool { hunks.isEmpty && metadata.isEmpty && !isBinary }

    public init(_ payload: Skid_V1_DiffPayload) {
        var rest = payload.unifiedDiff.utf8.split(separator: 0x0A, omittingEmptySubsequences: false)[...]
        if rest.last?.isEmpty == true { rest.removeLast() }
        for i in rest.indices where rest[i].last == 0x0D { rest[i] = rest[i].dropLast() }
        var hunks: [Hunk] = []
        var headers: [String] = []
        var added = 0, deleted = 0
        var binary = false
        while let bytes = rest.popFirst() {
            let header = String(decoding: bytes, as: UTF8.self)
            if header.hasPrefix("Binary files ") { binary = true }
            guard header.hasPrefix("@@ ") else {
                if hunks.isEmpty && !header.isEmpty { headers.append(header) }
                continue
            }
            var lines: [Line] = []
            hunk: while let row = rest.first {
                let kind: Line.Kind
                switch row.first {
                case 0x2B: kind = .add; added += 1
                case 0x2D: kind = .del; deleted += 1
                case 0x20, nil: kind = .context // git diff.suppressBlankEmpty omits the space
                default: break hunk
                }
                lines.append(Line(kind: kind, text: String(decoding: row.dropFirst(), as: UTF8.self)))
                rest.removeFirst()
                if rest.first?.starts(with: "\\ No newline".utf8) == true { rest.removeFirst() }
            }
            hunks.append(Hunk(header: header, lines: lines))
        }
        self.hunks = hunks
        metadata = (hunks.isEmpty && !binary) ? headers : []
        additions = added
        deletions = deleted
        isBinary = binary
        isTruncated = payload.truncated
    }

    // A nil hunk indexes metadata in a header-only patch.
    public func findMatches(query: String) -> [(hunk: Int?, line: Int, range: NSRange)] {
        var hits: [(Int?, Int, NSRange)] = []
        for (l, line) in metadata.enumerated() {
            for range in matchRanges(in: line, query: query) { hits.append((nil, l, range)) }
        }
        for (h, hunk) in hunks.enumerated() {
            for (l, line) in hunk.lines.enumerated() {
                for range in matchRanges(in: line.text, query: query) { hits.append((h, l, range)) }
            }
        }
        return hits
    }
}
