import Foundation

/// Shared date formatting for the session list and object detail.
///
/// The backend returns timestamps in two string shapes: object `created_at` is
/// RFC 3339 (`"2026-09-01T10:00:00Z"`) and session `started_at` is a clock
/// string (`"HH:mm:ss.SSS"`). Each helper parses its shape and renders it with
/// the user's locale; an unparseable value is returned verbatim so the UI never
/// blanks out.
enum DateFormatting {
    /// RFC 3339 parser (whole-second) for object timestamps.
    private static let isoFormatter: ISO8601DateFormatter = {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        return formatter
    }()

    /// RFC 3339 parser (fractional seconds) for object timestamps.
    private static let isoFractionalFormatter: ISO8601DateFormatter = {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter
    }()

    /// Locale-aware medium date + short time, for object timestamps.
    private static let objectDisplay: DateFormatter = {
        let formatter = DateFormatter()
        formatter.dateStyle = .medium
        formatter.timeStyle = .short
        return formatter
    }()

    /// Parses the backend's `"HH:mm:ss.SSS"` clock string.
    private static let sessionParser: DateFormatter = {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.dateFormat = "HH:mm:ss.SSS"
        return formatter
    }()

    /// Locale-aware medium date + short time, for session timestamps (which are
    /// RFC 3339 now, legacy clock strings otherwise).
    private static let sessionDisplay: DateFormatter = {
        let formatter = DateFormatter()
        formatter.dateStyle = .medium
        formatter.timeStyle = .short
        return formatter
    }()

    /// Locale-aware short time only, for a legacy `"HH:mm:ss.SSS"` clock string.
    /// That shape carries no date, so formatting it with a date style would
    /// invent one: `DateFormatter` anchors an unset date at its reference day,
    /// which is what produced "Started 1 Jan 2000 at 14:02" in the list.
    private static let sessionClockDisplay: DateFormatter = {
        let formatter = DateFormatter()
        formatter.dateStyle = .none
        formatter.timeStyle = .short
        return formatter
    }()

    /// Locale-aware short date without the year ("25 Nov"), for a row's
    /// timestamp within the current year.
    private static let sessionRowDateSameYear: DateFormatter = {
        let formatter = DateFormatter()
        formatter.setLocalizedDateFormatFromTemplate("MMMd")
        return formatter
    }()

    /// Locale-aware short date with the year ("25 Nov 2025"), for a row whose
    /// timestamp is from an earlier year.
    private static let sessionRowDateOtherYear: DateFormatter = {
        let formatter = DateFormatter()
        formatter.setLocalizedDateFormatFromTemplate("yMMMd")
        return formatter
    }()

    /// Formats an object `created_at` (RFC 3339) as a locale-aware medium date.
    /// Returns the raw string when it cannot be parsed.
    static func formatObjectDate(_ raw: String?) -> String? {
        guard let raw, !raw.isEmpty else { return nil }
        let parsed = isoFormatter.date(from: raw) ?? isoFractionalFormatter.date(from: raw)
        guard let parsed else { return raw }
        return objectDisplay.string(from: parsed)
    }

    /// Parses an object timestamp (RFC 3339, whole or fractional seconds), or
    /// nil when it is empty or another shape. Used where the UI wants a date
    /// to format itself, such as a relative "2 days ago" in a version history.
    static func objectDate(_ raw: String?) -> Date? {
        guard let raw, !raw.isEmpty else { return nil }
        return isoFormatter.date(from: raw) ?? isoFractionalFormatter.date(from: raw)
    }

    /// Formats a session timestamp as a locale-aware date + time. Chat sessions
    /// use RFC 3339 (`"2026-09-01T10:00:00Z"`, optionally fractional); older
    /// records still carry the legacy `"HH:mm:ss.SSS"` clock string. Returns
    /// the raw string when neither shape parses.
    static func formatSessionDate(_ raw: String?) -> String? {
        guard let raw, !raw.isEmpty else { return nil }
        if let timestamp = isoFormatter.date(from: raw) ?? isoFractionalFormatter.date(from: raw) {
            return sessionDisplay.string(from: timestamp)
        }
        // A legacy clock string has no date component; render only the clock it
        // actually carries rather than a date the formatter would anchor at its
        // reference day (1 Jan 2000).
        if let clock = sessionParser.date(from: raw) {
            return sessionClockDisplay.string(from: clock)
        }
        return raw
    }

    /// Formats a session timestamp the way a chats row shows it: the clock for
    /// today, a short date for an earlier day in the same year, and a short date
    /// with the year before that. The mockup draws `09:41`, `Yesterday`, `Nov 25`
    /// — the row is a glance, not a record, so the full date lives in the
    /// session sheet.
    ///
    /// A legacy `"HH:mm:ss.SSS"` string carries no date, so it renders as the
    /// clock it actually is whatever `now` says.
    static func formatSessionRowTime(
        _ raw: String?,
        now: Date = Date(),
        calendar: Calendar = .current
    ) -> String? {
        guard let raw, !raw.isEmpty else { return nil }
        guard let timestamp = isoFormatter.date(from: raw)
            ?? isoFractionalFormatter.date(from: raw)
        else {
            if let clock = sessionParser.date(from: raw) {
                return sessionClockDisplay.string(from: clock)
            }
            return raw
        }
        if calendar.isDate(timestamp, inSameDayAs: now) {
            return sessionClockDisplay.string(from: timestamp)
        }
        // A date-only value would otherwise pick up the formatter's current
        // clock; only the day is meaningful here.
        let isSameYear = calendar.component(.year, from: timestamp)
            == calendar.component(.year, from: now)
        let formatter = isSameYear ? sessionRowDateSameYear : sessionRowDateOtherYear
        return formatter.string(from: timestamp)
    }
}
