package agents

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// registerCountSource registers a work source that returns n and counts how
// often it was consulted, so short-circuit behaviour is observable.
func registerCountSource(t *testing.T, name string, n int) *atomic.Int32 {
	t.Helper()
	calls := &atomic.Int32{}
	RegisterWorkSource(name, func(context.Context, string) (int, error) {
		calls.Add(1)
		return n, nil
	})
	return calls
}

func TestValidateTriggerCondition(t *testing.T) {
	registerCountSource(t, "test_validate_source", 3)

	cases := []struct {
		name    string
		value   map[string]any
		wantErr string
	}{
		{
			name: "valid all",
			value: map[string]any{
				"mode": "all",
				"checks": []any{
					map[string]any{"type": "pending_work_min", "params": map[string]any{"source": "test_validate_source", "min": 1}},
				},
			},
		},
		{
			name: "default mode is all",
			value: map[string]any{
				"checks": []any{
					map[string]any{"type": "time_window", "params": map[string]any{"from": "09:00", "to": "17:00"}},
				},
			},
		},
		{
			name: "unknown check type",
			value: map[string]any{
				"checks": []any{map[string]any{"type": "no_such_check"}},
			},
			wantErr: "unknown check type",
		},
		{
			name: "unknown work source",
			value: map[string]any{
				"checks": []any{
					map[string]any{"type": "pending_work_min", "params": map[string]any{"source": "nope", "min": 1}},
				},
			},
			wantErr: "unknown work source",
		},
		{
			name: "unknown params field",
			value: map[string]any{
				"checks": []any{
					map[string]any{"type": "pending_work_min", "params": map[string]any{"source": "test_validate_source", "min": 1, "typo": true}},
				},
			},
			wantErr: "unexpected additional properties",
		},
		{
			name: "bad mode",
			value: map[string]any{
				"mode":   "sometimes",
				"checks": []any{map[string]any{"type": "time_window", "params": map[string]any{"from": "09:00", "to": "17:00"}}},
			},
			wantErr: "mode must be",
		},
		{
			name: "bad onError",
			value: map[string]any{
				"checks": []any{
					map[string]any{"type": "time_window", "onError": "explode", "params": map[string]any{"from": "09:00", "to": "17:00"}},
				},
			},
			wantErr: "onError must be",
		},
		{
			name: "bad time",
			value: map[string]any{
				"checks": []any{map[string]any{"type": "time_window", "params": map[string]any{"from": "9:00", "to": "17:00"}}},
			},
			wantErr: "HH:MM",
		},
		{
			name: "bad timezone",
			value: map[string]any{
				"checks": []any{map[string]any{"type": "time_window", "params": map[string]any{"from": "09:00", "to": "17:00", "tz": "Mars/Olympus"}}},
			},
			wantErr: "unknown time zone",
		},
		{
			name: "zero-length time window",
			value: map[string]any{
				"checks": []any{map[string]any{"type": "time_window", "params": map[string]any{"from": "09:00", "to": "09:00"}}},
			},
			wantErr: "must differ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTriggerCondition(tc.value)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestValidateTriggerConditionEmptyIsNoCondition(t *testing.T) {
	assert.NoError(t, ValidateTriggerCondition(nil))
	assert.NoError(t, ValidateTriggerCondition(map[string]any{}))
	assert.NoError(t, ValidateTriggerCondition(map[string]any{"checks": []any{}}))
}

func TestPendingWorkMinEvaluate(t *testing.T) {
	registerCountSource(t, "test_pending_zero", 0)
	registerCountSource(t, "test_pending_three", 3)

	scope := CheckScope{ProjectID: "p", AgentID: "a", Now: time.Now(), Log: testLogger()}
	check := pendingWorkMinCheck{}

	t.Run("min zero always fires without counting", func(t *testing.T) {
		calls := registerCountSource(t, "test_pending_unused", 0)
		res, err := check.Evaluate(context.Background(), json.RawMessage(`{"source":"test_pending_unused","min":0}`), scope)
		require.NoError(t, err)
		assert.True(t, res.Fire)
		assert.Zero(t, calls.Load())
	})

	t.Run("below minimum blocks", func(t *testing.T) {
		res, err := check.Evaluate(context.Background(), json.RawMessage(`{"source":"test_pending_zero","min":1}`), scope)
		require.NoError(t, err)
		assert.False(t, res.Fire)
		assert.Contains(t, res.Detail, "test_pending_zero)=0")
	})

	t.Run("at minimum fires", func(t *testing.T) {
		res, err := check.Evaluate(context.Background(), json.RawMessage(`{"source":"test_pending_three","min":3}`), scope)
		require.NoError(t, err)
		assert.True(t, res.Fire)
	})
}

func TestTimeWindowEvaluate(t *testing.T) {
	check := timeWindowCheck{}
	day := func(hour, minute int) CheckScope {
		return CheckScope{
			Now: time.Date(2026, 12, 5, hour, minute, 0, 0, time.UTC),
			Log: testLogger(),
		}
	}

	t.Run("inside a plain window", func(t *testing.T) {
		res, err := check.Evaluate(context.Background(), json.RawMessage(`{"from":"09:00","to":"17:00","tz":"UTC"}`), day(13, 45))
		require.NoError(t, err)
		assert.True(t, res.Fire)
	})

	t.Run("at the exclusive end", func(t *testing.T) {
		res, err := check.Evaluate(context.Background(), json.RawMessage(`{"from":"09:00","to":"17:00","tz":"UTC"}`), day(17, 0))
		require.NoError(t, err)
		assert.False(t, res.Fire)
	})

	t.Run("window wrapping midnight", func(t *testing.T) {
		// 22:00 -> 06:00: 23:30 is inside, 12:00 is outside.
		raw := json.RawMessage(`{"from":"22:00","to":"06:00","tz":"UTC"}`)
		res, err := check.Evaluate(context.Background(), raw, day(23, 30))
		require.NoError(t, err)
		assert.True(t, res.Fire)

		res, err = check.Evaluate(context.Background(), raw, day(12, 0))
		require.NoError(t, err)
		assert.False(t, res.Fire)
	})

	t.Run("time zone is honoured", func(t *testing.T) {
		// 13:45 UTC is 08:45 in New York (EST, UTC-5), outside 09:00-17:00.
		res, err := check.Evaluate(context.Background(), json.RawMessage(`{"from":"09:00","to":"17:00","tz":"America/New_York"}`), day(13, 45))
		require.NoError(t, err)
		assert.False(t, res.Fire)
	})
}

func TestEvaluateConditionModesAndShortCircuit(t *testing.T) {
	empty := registerCountSource(t, "test_mode_empty", 0)
	full := registerCountSource(t, "test_mode_full", 5)

	agent := &Agent{
		ID: "agent-1",
		Config: map[string]any{
			triggerConditionConfigKey: map[string]any{
				"mode": "all",
				"checks": []any{
					map[string]any{"type": "pending_work_min", "params": map[string]any{"source": "test_mode_empty", "min": 1}},
					map[string]any{"type": "pending_work_min", "params": map[string]any{"source": "test_mode_full", "min": 1}},
				},
			},
		},
	}
	scope := CheckScope{ProjectID: "p", AgentID: agent.ID, Now: time.Now(), Log: testLogger()}

	t.Run("all mode stops at the first false check", func(t *testing.T) {
		empty.Store(0)
		full.Store(0)
		allowed, reason := EvaluateTriggerCondition(context.Background(), agent, scope)
		assert.False(t, allowed)
		assert.Contains(t, reason, "test_mode_empty")
		assert.Equal(t, int32(0), full.Load(), "second check must not run after the first blocks")
	})

	t.Run("any mode stops at the first true check", func(t *testing.T) {
		agent.Config[triggerConditionConfigKey] = map[string]any{
			"mode": "any",
			"checks": []any{
				map[string]any{"type": "pending_work_min", "params": map[string]any{"source": "test_mode_full", "min": 1}},
				map[string]any{"type": "pending_work_min", "params": map[string]any{"source": "test_mode_empty", "min": 1}},
			},
		}
		empty.Store(0)
		full.Store(0)
		allowed, _ := EvaluateTriggerCondition(context.Background(), agent, scope)
		assert.True(t, allowed)
		assert.Equal(t, int32(1), full.Load())
		assert.Equal(t, int32(0), empty.Load())
	})
}

func TestEvaluateConditionNilAllows(t *testing.T) {
	allowed, reason := EvaluateTriggerCondition(context.Background(), &Agent{ID: "a"}, CheckScope{Log: testLogger()})
	assert.True(t, allowed)
	assert.Empty(t, reason)
}

func TestParseConcurrencyConfigDefaults(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		cfg, err := ParseConcurrencyConfig(nil)
		require.NoError(t, err)
		assert.Equal(t, 1, cfg.MaxConcurrentRuns)
		assert.Equal(t, ConcurrencyOnOverlapSkip, cfg.OnOverlap)
	})

	t.Run("parallel opt-out", func(t *testing.T) {
		cfg, err := ParseConcurrencyConfig(map[string]any{"onOverlap": "parallel"})
		require.NoError(t, err)
		assert.Equal(t, ConcurrencyOnOverlapParallel, cfg.OnOverlap)
		assert.Equal(t, 1, cfg.MaxConcurrentRuns)
	})

	t.Run("unknown overlap is rejected", func(t *testing.T) {
		_, err := ParseConcurrencyConfig(map[string]any{"onOverlap": "skiip"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "onOverlap")
	})

	t.Run("unknown field is rejected", func(t *testing.T) {
		_, err := ParseConcurrencyConfig(map[string]any{"maxRuns": 4})
		require.Error(t, err)
	})
}

func TestMinCronIntervalForConfig(t *testing.T) {
	conditional := map[string]any{
		triggerConditionConfigKey: map[string]any{
			"checks": []any{map[string]any{"type": "time_window", "params": map[string]any{"from": "09:00", "to": "17:00"}}},
		},
	}
	assert.Equal(t, DefaultMinCronIntervalMinutes, MinCronIntervalForConfig(nil, 0))
	// A conditional agent gets the lower floor, because an idle tick is one count.
	assert.Equal(t, ConditionalMinCronIntervalMinutes, MinCronIntervalForConfig(conditional, 0))
	// An explicit safeguard still wins, condition or not.
	assert.Equal(t, 30, MinCronIntervalForConfig(conditional, 30))
}

// TestCronFloorFollowsCondition pins the rule task 6.3 asks for at the level the
// three write paths share: */10 is legal only while a triggerCondition is
// declared, so an update that removes the condition from a */10 agent must be
// rejected (the handler re-validates when Config changes).
func TestCronFloorFollowsCondition(t *testing.T) {
	conditional := map[string]any{
		triggerConditionConfigKey: map[string]any{
			"checks": []any{map[string]any{"type": "time_window", "params": map[string]any{"from": "09:00", "to": "17:00"}}},
		},
	}

	floor := MinCronIntervalForConfig(conditional, 0)
	require.Equal(t, ConditionalMinCronIntervalMinutes, floor)
	require.NoError(t, ValidateCronInterval("*/10 * * * *", floor))

	unconditional := map[string]any{"concurrency": map[string]any{"onOverlap": "skip"}}
	floor = MinCronIntervalForConfig(unconditional, 0)
	require.Equal(t, DefaultMinCronIntervalMinutes, floor)
	require.Error(t, ValidateCronInterval("*/10 * * * *", floor),
		"removing the condition must make its */10 cadence illegal")
}

func TestValidateAgentConfig(t *testing.T) {
	require.NoError(t, ValidateAgentConfig(nil))
	require.NoError(t, ValidateAgentConfig(map[string]any{"unrelated": 1}))

	require.Error(t, ValidateAgentConfig(map[string]any{
		concurrencyConfigKey: map[string]any{"onOverlap": "skiip"},
	}))
	require.Error(t, ValidateAgentConfig(map[string]any{
		triggerConditionConfigKey: map[string]any{
			"checks": []any{map[string]any{"type": "no_such_check"}},
		},
	}))
}
