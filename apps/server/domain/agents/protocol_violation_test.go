package agents

import "testing"

// TestProtocolViolationTripsBreaker pins the #1699 rule: a completed work run
// that produced no artifact is an item-level outcome, not evidence the agent is
// broken. Counting it against the breaker is what let two unreviewable pull
// requests disable the repository's only review agent permanently.
func TestProtocolViolationTripsBreaker(t *testing.T) {
	if protocolViolationTripsBreaker(false) {
		t.Fatal("a run that produced no artifact must not count against the agent breaker")
	}
	if !protocolViolationTripsBreaker(true) {
		t.Fatal("a run that produced an artifact ended without a terminator and must count against the breaker")
	}
}
