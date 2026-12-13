import Foundation
@testable import Memory
import Testing

// MARK: - Session row time

/// The row shows a glance, not a record: the clock for today, a short date
/// before that. These pin the boundaries with an injected `now` and a UTC
/// calendar so the assertions do not depend on when the suite runs.
struct SessionRowTimeTests {
    private var utcCalendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        return calendar
    }

    private func date(_ iso: String) -> Date {
        ISO8601DateFormatter().date(from: iso)!
    }

    @Test func todayRendersTheClockAndNoDate() throws {
        let now = date("2026-12-09T18:00:00Z")
        let formatted = try #require(DateFormatting.formatSessionRowTime(
            "2026-12-09T09:41:00Z", now: now, calendar: utcCalendar
        ))
        #expect(formatted.contains("41"))
        #expect(!formatted.contains("2026"))
        #expect(!formatted.contains("Dec"))
    }

    @Test func earlierThisYearRendersDayAndMonthWithoutTheYear() throws {
        let now = date("2026-12-09T18:00:00Z")
        let formatted = try #require(DateFormatting.formatSessionRowTime(
            "2026-11-25T09:41:00Z", now: now, calendar: utcCalendar
        ))
        #expect(formatted.contains("25"))
        #expect(!formatted.contains("2026"))
    }

    @Test func earlierYearKeepsTheYear() throws {
        let now = date("2026-12-09T18:00:00Z")
        let formatted = try #require(DateFormatting.formatSessionRowTime(
            "2025-11-25T09:41:00Z", now: now, calendar: utcCalendar
        ))
        #expect(formatted.contains("2025"))
    }

    @Test func legacyClockIsStillJustAClock() throws {
        let formatted = try #require(DateFormatting.formatSessionRowTime("10:00:00.000"))
        #expect(!formatted.contains("2000"))
        #expect(formatted.contains("10:00"))
    }

    @Test func unparseableIsReturnedVerbatim() {
        #expect(DateFormatting.formatSessionRowTime("not a date") == "not a date")
        #expect(DateFormatting.formatSessionRowTime(nil) == nil)
    }
}
