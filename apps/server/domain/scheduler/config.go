package scheduler

import (
	"os"
	"strconv"
	"time"
)

// Config holds scheduler configuration
type Config struct {
	// Enabled controls whether the scheduler runs
	Enabled bool

	// RevisionCountRefreshInterval is the interval for refreshing revision counts
	RevisionCountRefreshInterval time.Duration

	// TagCleanupInterval is the interval for cleaning up unused tags
	TagCleanupInterval time.Duration

	// CacheCleanupInterval is the interval for cleaning up expired cache entries
	CacheCleanupInterval time.Duration

	// StaleJobCleanupInterval is the interval for cleaning up stale jobs
	StaleJobCleanupInterval time.Duration

	// StaleJobMinutes is how long a job can be running before it's considered stale
	StaleJobMinutes int

	// DocumentParsingStaleMinutes is the stale threshold specifically for document parsing jobs
	// (audio transcription can take hours). Defaults to 480 (8 hours).
	DocumentParsingStaleMinutes int

	// StaleJobMassReapThreshold is the per-table reap count above which a single
	// stale cleanup sweep emits a mass-reap alert. Guards against silently
	// terminal-failing queued work (issue #705). Defaults to 1000; values <= 0
	// fall back to the default.
	StaleJobMassReapThreshold int

	// StaleBackupCleanupInterval is the interval for marking stuck backups as failed
	StaleBackupCleanupInterval time.Duration

	// StaleBackupMinutes is how long a backup can be "creating" before it is considered stale
	StaleBackupMinutes int

	// Cron schedule overrides (take precedence over intervals when set)
	// Standard cron format with seconds: "second minute hour day-of-month month day-of-week"
	// Examples: "0 */5 * * * *" (every 5 min), "0 0 2 * * *" (daily at 2am)
	RevisionCountRefreshSchedule string
	TagCleanupSchedule           string
	CacheCleanupSchedule         string
	StaleJobCleanupSchedule      string
	StaleBackupCleanupSchedule   string

	// DatabaseBackupSchedule is the cron schedule for full database backups
	// Standard cron format with seconds: "second minute hour day-of-month month day-of-week"
	// Default: "0 0 7 * * *" (daily at 7am)
	DatabaseBackupSchedule string

	// ZitadelProfileSyncSchedule is the cron schedule for syncing user profiles from Zitadel.
	// Default: "0 0 * * * *" (every hour)
	ZitadelProfileSyncSchedule string

	// SessionCleanupSchedule is the cron schedule for deleting ADK session data
	// for old completed runs. Default: "0 0 3 * * *" (daily at 3am).
	SessionCleanupSchedule string

	// SessionRetentionDays is the minimum age (in days) of a completed run before
	// its ADK session data (events, states, session rows) is deleted. Default: 90.
	SessionRetentionDays int

	// RetrievalTraceRetention is how long retrieval traces are kept before the
	// cleanup task deletes them. Default: 720h (30 days).
	RetrievalTraceRetention time.Duration

	// RetrievalTraceCleanupSchedule is the cron schedule for deleting expired
	// retrieval traces. Default: "0 0 4 * * *" (daily at 4am).
	RetrievalTraceCleanupSchedule string

	// RetrievalTraceCleanupInterval is the fallback interval used when the cron
	// schedule is unset or invalid. Default: 1h.
	RetrievalTraceCleanupInterval time.Duration

	// ProjectDeletionSweepInterval is the interval for hard-purging projects whose
	// deletion grace period has elapsed. Set via PROJECT_DELETION_SWEEP_INTERVAL
	// as a Go duration string (e.g. "1m", "90s"). Default: 1 minute.
	ProjectDeletionSweepInterval time.Duration

	// ProjectDeletionSweepSchedule is the cron schedule override for the project
	// deletion sweep. Empty string means use the interval.
	ProjectDeletionSweepSchedule string

	// EmbeddingJobRetentionDays is the minimum age (in days) of a terminal
	// embedding job (completed, failed, dead_letter) before it is purged.
	// Default: 7.
	EmbeddingJobRetentionDays int

	// EmbeddingCacheRetentionDays is the maximum age (in days) of a
	// kb.embedding_cache row before the cache cleanup task deletes it. The cache
	// is a best-effort memo of embedding vectors, not durable data, so pruning
	// only costs a re-embed on the next lookup of an evicted key.
	//
	// Values <= 0 fall back to the default (30). There is deliberately no
	// "disable" sentinel: unbounded growth is the bug this retention policy
	// exists to fix, so an operator can tune the window but not switch pruning
	// off. Set EMBEDDING_CACHE_RETENTION_DAYS to change it.
	EmbeddingCacheRetentionDays int

	// SkillCuratorSchedule is the cron schedule for the deterministic skill
	// curator (agent-created skills: active -> stale -> archived). Default:
	// "0 30 3 * * *" (daily at 3:30am, after session cleanup).
	SkillCuratorSchedule string

	// SkillCuratorInterval is the fallback interval when the cron schedule is
	// unset or invalid. Default: 24h.
	SkillCuratorInterval time.Duration

	// EmbeddingJobPurgeSchedule is the cron schedule for purging old terminal
	// embedding jobs. Default: "0 0 5 * * *" (daily at 5am).
	EmbeddingJobPurgeSchedule string

	// EmbeddingJobPurgeInterval is the fallback interval used when the cron
	// schedule is unset or invalid. Default: 24h.
	EmbeddingJobPurgeInterval time.Duration

	// DocumentParsingSweepInterval is the interval for the reconciliation sweep
	// that enqueues a parsing job for an uploaded document that never got one.
	// Default: 10 minutes.
	DocumentParsingSweepInterval time.Duration

	// DocumentParsingSweepSchedule is the cron schedule override for the parsing
	// sweep. Empty string means use the interval.
	DocumentParsingSweepSchedule string

	// DocumentParsingSweepMinAgeMinutes is how old an unparsed upload must be
	// before the sweep enqueues a job, so an upload whose job is still about to
	// be enqueued is not swept. Default: 15.
	DocumentParsingSweepMinAgeMinutes int

	// DocumentParsingSweepBatchSize bounds how many documents one sweep run
	// enqueues, so healing a large backlog cannot flood the queue in one tick.
	// Default: 100.
	DocumentParsingSweepBatchSize int

	// MergeConvergenceSweepInterval is the interval for the safety-net sweep
	// that retries merges for unmerged, embedding-ready extraction branches.
	// Default: 5 minutes.
	MergeConvergenceSweepInterval time.Duration

	// MergeConvergenceSweepSchedule is the cron schedule override for the merge
	// convergence sweep. Empty string means use the interval.
	MergeConvergenceSweepSchedule string

	// MergeConvergenceSweepMinAgeMinutes is how old an unmerged extraction
	// branch must be before the sweep considers it, so the worker's own
	// auto-merge and a still-settling embedding run are not raced. Default: 10.
	MergeConvergenceSweepMinAgeMinutes int

	// MergeConvergenceSweepBatchSize bounds how many branches one sweep run
	// retries, so healing a large backlog cannot stall the scheduler task.
	// Default: 50.
	MergeConvergenceSweepBatchSize int

	// BranchRowGCInterval is the interval for the branch-row GC sweep that
	// deletes the graph rows of closed extraction branches past the project's
	// merge.branch_retention_days. Default: 6 hours.
	BranchRowGCInterval time.Duration

	// BranchRowGCSchedule is the cron schedule override for the branch-row GC
	// sweep. Empty string means use the interval.
	BranchRowGCSchedule string

	// BranchRowGCBatchSize bounds how many closed branches one sweep run
	// considers, so draining a large backlog cannot stall the scheduler task.
	// Default: 100.
	BranchRowGCBatchSize int

	// ConsolidationDiscoveryInterval is the interval for the duplicate-pair
	// discovery task that fills kb.consolidation_pairs for opted-in projects.
	// Discovery is model-free and writes no graph data; it only materialises the
	// queue an agent drains. Default: 1 hour.
	ConsolidationDiscoveryInterval time.Duration

	// ConsolidationDiscoverySchedule is the cron schedule override for pair
	// discovery. Empty string means use the interval.
	ConsolidationDiscoverySchedule string

	// ConsolidationDiscoveryProjectBatch bounds how many opted-in projects one
	// discovery run touches. Default: 20.
	ConsolidationDiscoveryProjectBatch int

	// Band 3 (near-duplicate names within one type, embedding-based) has no knob
	// here on purpose: it is a per-project opt-in via
	// pipeline_policy.consolidation.similar_enabled (with similar_threshold,
	// similar_neighbors and similar_max_anchors overrides), because its cost gate
	// is a measurement on the production corpus, not a global default.
}

// NewConfig creates a new Config from environment variables
func NewConfig() *Config {
	return &Config{
		Enabled:                      getEnvBool("SCHEDULER_ENABLED", true),
		RevisionCountRefreshInterval: getEnvDuration("REVISION_COUNT_REFRESH_INTERVAL_MS", 5*time.Minute),
		TagCleanupInterval:           getEnvDuration("TAG_CLEANUP_INTERVAL_MS", 5*time.Minute),
		CacheCleanupInterval:         getEnvDuration("CACHE_CLEANUP_INTERVAL", 15*time.Minute),
		StaleJobCleanupInterval:      getEnvDuration("STALE_JOB_CLEANUP_INTERVAL_MS", 10*time.Minute),
		StaleJobMinutes:              getEnvInt("STALE_JOB_MINUTES", 30),
		DocumentParsingStaleMinutes:  getEnvInt("DOCUMENT_PARSING_STALE_MINUTES", 480),
		StaleJobMassReapThreshold:    getEnvInt("STALE_JOB_MASS_REAP_THRESHOLD", 1000),
		// Cron schedule overrides (empty string means use interval)
		RevisionCountRefreshSchedule:  getEnvString("REVISION_COUNT_REFRESH_SCHEDULE", ""),
		TagCleanupSchedule:            getEnvString("TAG_CLEANUP_SCHEDULE", ""),
		CacheCleanupSchedule:          getEnvString("CACHE_CLEANUP_SCHEDULE", ""),
		StaleJobCleanupSchedule:       getEnvString("STALE_JOB_CLEANUP_SCHEDULE", ""),
		StaleBackupCleanupInterval:    getEnvDuration("STALE_BACKUP_CLEANUP_INTERVAL_MS", 15*time.Minute),
		StaleBackupMinutes:            getEnvInt("STALE_BACKUP_MINUTES", 60),
		StaleBackupCleanupSchedule:    getEnvString("STALE_BACKUP_CLEANUP_SCHEDULE", ""),
		DatabaseBackupSchedule:        getEnvString("DATABASE_BACKUP_SCHEDULE", "0 0 7 * * *"),
		ZitadelProfileSyncSchedule:    getEnvString("ZITADEL_PROFILE_SYNC_SCHEDULE", "0 0 * * * *"),
		SessionCleanupSchedule:        getEnvString("SESSION_CLEANUP_SCHEDULE", "0 0 3 * * *"),
		SessionRetentionDays:          getEnvInt("SESSION_RETENTION_DAYS", 90),
		RetrievalTraceRetention:       getEnvDuration("SEARCH_TRACE_RETENTION", 720*time.Hour),
		RetrievalTraceCleanupSchedule: getEnvString("RETRIEVAL_TRACE_CLEANUP_SCHEDULE", "0 0 4 * * *"),
		RetrievalTraceCleanupInterval: getEnvDuration("RETRIEVAL_TRACE_CLEANUP_INTERVAL", time.Hour),
		// Project deletion sweep: a Go duration string (e.g. "1m"), consistent
		// with PROJECT_DELETION_GRACE_PERIOD; default 1 minute.
		ProjectDeletionSweepInterval: getEnvDurationString("PROJECT_DELETION_SWEEP_INTERVAL", time.Minute),
		ProjectDeletionSweepSchedule: getEnvString("PROJECT_DELETION_SWEEP_SCHEDULE", ""),
		EmbeddingJobRetentionDays:    getEnvInt("EMBEDDING_JOB_RETENTION_DAYS", 7),
		EmbeddingCacheRetentionDays:  getEnvInt("EMBEDDING_CACHE_RETENTION_DAYS", 30),
		EmbeddingJobPurgeSchedule:    getEnvString("EMBEDDING_JOB_PURGE_SCHEDULE", "0 0 5 * * *"),
		EmbeddingJobPurgeInterval:    getEnvDuration("EMBEDDING_JOB_PURGE_INTERVAL", 24*time.Hour),
		SkillCuratorSchedule:         getEnvString("SKILL_CURATOR_SCHEDULE", "0 30 3 * * *"),
		SkillCuratorInterval:         getEnvDuration("SKILL_CURATOR_INTERVAL", 24*time.Hour),
		// Document parsing sweep: a Go duration string, so it can be set to
		// "1m" for a quick check without multiplying milliseconds by hand.
		DocumentParsingSweepInterval:      getEnvDurationString("DOCUMENT_PARSING_SWEEP_INTERVAL", 10*time.Minute),
		DocumentParsingSweepSchedule:      getEnvString("DOCUMENT_PARSING_SWEEP_SCHEDULE", ""),
		DocumentParsingSweepMinAgeMinutes: getEnvInt("DOCUMENT_PARSING_SWEEP_MIN_AGE_MINUTES", 15),
		DocumentParsingSweepBatchSize:     getEnvInt("DOCUMENT_PARSING_SWEEP_BATCH_SIZE", 100),
		// Merge convergence sweep: a Go duration string, so it can be set to
		// "1m" for a quick check without multiplying milliseconds by hand.
		MergeConvergenceSweepInterval:      getEnvDurationString("MERGE_CONVERGENCE_SWEEP_INTERVAL", 5*time.Minute),
		MergeConvergenceSweepSchedule:      getEnvString("MERGE_CONVERGENCE_SWEEP_SCHEDULE", ""),
		MergeConvergenceSweepMinAgeMinutes: getEnvInt("MERGE_CONVERGENCE_SWEEP_MIN_AGE_MINUTES", 10),
		MergeConvergenceSweepBatchSize:     getEnvInt("MERGE_CONVERGENCE_SWEEP_BATCH_SIZE", 50),
		// Branch row GC: a Go duration string, so it can be set to "1m" for a
		// quick check without multiplying milliseconds by hand.
		BranchRowGCInterval:  getEnvDurationString("BRANCH_ROW_GC_INTERVAL", 6*time.Hour),
		BranchRowGCSchedule:  getEnvString("BRANCH_ROW_GC_SCHEDULE", ""),
		BranchRowGCBatchSize: getEnvInt("BRANCH_ROW_GC_BATCH_SIZE", 100),
		// Duplicate-pair discovery: a Go duration string, so it can be set to "1m"
		// for a quick check without multiplying milliseconds by hand.
		ConsolidationDiscoveryInterval:     getEnvDurationString("CONSOLIDATION_DISCOVERY_INTERVAL", time.Hour),
		ConsolidationDiscoverySchedule:     getEnvString("CONSOLIDATION_DISCOVERY_SCHEDULE", ""),
		ConsolidationDiscoveryProjectBatch: getEnvInt("CONSOLIDATION_DISCOVERY_PROJECT_BATCH", 20),
	}
}

// getEnvBool returns a boolean from an environment variable
func getEnvBool(key string, defaultVal bool) bool {
	if val := os.Getenv(key); val != "" {
		if b, err := strconv.ParseBool(val); err == nil {
			return b
		}
	}
	return defaultVal
}

// getEnvInt returns an integer from an environment variable
func getEnvInt(key string, defaultVal int) int {
	if val := os.Getenv(key); val != "" {
		if i, err := strconv.Atoi(val); err == nil {
			return i
		}
	}
	return defaultVal
}

// getEnvDuration returns a duration from an environment variable (in milliseconds)
func getEnvDuration(key string, defaultVal time.Duration) time.Duration {
	if val := os.Getenv(key); val != "" {
		if ms, err := strconv.Atoi(val); err == nil {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return defaultVal
}

// getEnvDurationString returns a duration parsed from a Go duration string
// (e.g. "1m", "90s"). Empty or invalid values return defaultVal.
func getEnvDurationString(key string, defaultVal time.Duration) time.Duration {
	if val := os.Getenv(key); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			return d
		}
	}
	return defaultVal
}

// getEnvString returns a string from an environment variable
func getEnvString(key string, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}
