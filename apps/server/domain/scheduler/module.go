package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/skills"
	appcfg "github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/storage"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/uptrace/bun"
	"go.uber.org/fx"
)

// Module provides scheduled task functionality
var Module = fx.Module("scheduler",
	fx.Provide(
		NewConfig,
		NewScheduler,
		ProvideStaleJobCleanupTask,
		ProvideRetrievalTraceCleanupTask,
		NewProjectDeletionTask,
		ProvideEmbeddingJobPurgeTask,
	),
	fx.Invoke(
		RegisterTasks,
		RegisterSchedulerLifecycle,
	),
)

// staleTaskParams are the minimal deps needed to build the stale cleanup task.
type staleTaskParams struct {
	fx.In
	DB  *bun.DB
	Log *slog.Logger
	Cfg *Config
}

// ProvideStaleJobCleanupTask creates the stale job cleanup task and makes it
// available for injection by other modules (e.g. embedding control handler).
func ProvideStaleJobCleanupTask(p staleTaskParams) *StaleJobCleanupTask {
	task := NewStaleJobCleanupTask(p.DB, p.Log, p.Cfg.StaleJobMinutes, p.Cfg.DocumentParsingStaleMinutes)
	task.SetMassReapThreshold(p.Cfg.StaleJobMassReapThreshold)
	return task
}

// ProvideEmbeddingJobPurgeTask creates the embedding job purge task.
func ProvideEmbeddingJobPurgeTask(p staleTaskParams) *EmbeddingJobPurgeTask {
	return NewEmbeddingJobPurgeTask(p.DB, p.Log, p.Cfg.EmbeddingJobRetentionDays)
}

// retrievalTraceTaskParams are the minimal deps needed to build the retrieval
// trace cleanup task.
type retrievalTraceTaskParams struct {
	fx.In
	DB  *bun.DB
	Log *slog.Logger
	Cfg *Config
}

// ProvideRetrievalTraceCleanupTask creates the retrieval trace cleanup task and
// makes it available for injection into RegisterTasks.
func ProvideRetrievalTraceCleanupTask(p retrievalTraceTaskParams) *RetrievalTraceCleanupTask {
	return NewRetrievalTraceCleanupTask(p.DB, p.Log, p.Cfg.RetrievalTraceRetention)
}

// TaskParams contains dependencies for creating scheduled tasks
type TaskParams struct {
	fx.In
	Scheduler          *Scheduler
	DB                 *bun.DB
	Log                *slog.Logger
	Cfg                *Config
	StaleJobTask       *StaleJobCleanupTask
	RetrievalTraceTask *RetrievalTraceCleanupTask
	EmbeddingPurgeTask *EmbeddingJobPurgeTask
	Storage            *storage.Service
	AppCfg             *appcfg.Config
	UserSvc            *auth.UserProfileService
	DeletionTask       *ProjectDeletionTask
	SkillCurator       *skills.Curator
	GraphSvc           *graph.Service
	Notifications      *notifications.Service
}

// RegisterTasks registers all scheduled tasks
func RegisterTasks(p TaskParams) error {
	if !p.Cfg.Enabled {
		p.Log.Info("scheduler disabled, skipping task registration")
		return nil
	}

	// Register revision count refresh task
	revisionTask := NewRevisionCountRefreshTask(p.DB, p.Log)
	if err := addScheduledTask(p.Scheduler, p.Log, "revision_count_refresh",
		p.Cfg.RevisionCountRefreshSchedule, p.Cfg.RevisionCountRefreshInterval, revisionTask.Run); err != nil {
		p.Log.Error("failed to register revision count refresh task",
			slog.String("error", err.Error()))
	}

	// Register tag cleanup task
	tagCleanupTask := NewTagCleanupTask(p.DB, p.Log)
	if err := addScheduledTask(p.Scheduler, p.Log, "tag_cleanup",
		p.Cfg.TagCleanupSchedule, p.Cfg.TagCleanupInterval, tagCleanupTask.Run); err != nil {
		p.Log.Error("failed to register tag cleanup task",
			slog.String("error", err.Error()))
	}

	// Register cache cleanup task
	cacheCleanupTask := NewCacheCleanupTask(p.DB, p.Log, p.Cfg.EmbeddingCacheRetentionDays)
	if err := addScheduledTask(p.Scheduler, p.Log, "cache_cleanup",
		p.Cfg.CacheCleanupSchedule, p.Cfg.CacheCleanupInterval, cacheCleanupTask.Run); err != nil {
		p.Log.Error("failed to register cache cleanup task",
			slog.String("error", err.Error()))
	}

	// Register stale job cleanup task
	if err := addScheduledTask(p.Scheduler, p.Log, "stale_job_cleanup",
		p.Cfg.StaleJobCleanupSchedule, p.Cfg.StaleJobCleanupInterval, p.StaleJobTask.Run); err != nil {
		p.Log.Error("failed to register stale job cleanup task",
			slog.String("error", err.Error()))
	}

	// Register stale backup cleanup task
	staleBackupTask := NewStaleBackupCleanupTask(p.DB, p.Log, p.Cfg.StaleBackupMinutes)
	if err := addScheduledTask(p.Scheduler, p.Log, "stale_backup_cleanup",
		p.Cfg.StaleBackupCleanupSchedule, p.Cfg.StaleBackupCleanupInterval, staleBackupTask.Run); err != nil {
		p.Log.Error("failed to register stale backup cleanup task",
			slog.String("error", err.Error()))
	}

	// Register database backup task (daily at 7am by default)
	dbBackupTask := NewDatabaseBackupTask(p.DB, p.Storage, p.AppCfg, p.Log)
	if err := addScheduledTask(p.Scheduler, p.Log, "database_backup",
		p.Cfg.DatabaseBackupSchedule, 0, dbBackupTask.Run); err != nil {
		p.Log.Error("failed to register database backup task",
			slog.String("error", err.Error()))
	}

	// Register Zitadel profile sync task (hourly by default)
	zitadelSyncTask := NewZitadelProfileSyncTask(p.DB, p.UserSvc, p.Log)
	if err := addScheduledTask(p.Scheduler, p.Log, "zitadel_profile_sync",
		p.Cfg.ZitadelProfileSyncSchedule, 0, zitadelSyncTask.Run); err != nil {
		p.Log.Error("failed to register zitadel profile sync task",
			slog.String("error", err.Error()))
	}

	// Register session cleanup task (daily at 3am by default)
	sessionCleanupTask := NewSessionCleanupTask(p.DB, p.Log, p.Cfg.SessionRetentionDays)
	if err := addScheduledTask(p.Scheduler, p.Log, "session_cleanup",
		p.Cfg.SessionCleanupSchedule, 24*time.Hour, sessionCleanupTask.Run); err != nil {
		p.Log.Error("failed to register session cleanup task",
			slog.String("error", err.Error()))
	}

	// Register retrieval trace cleanup task (daily at 4am by default)
	if err := addScheduledTask(p.Scheduler, p.Log, "retrieval_trace_cleanup",
		p.Cfg.RetrievalTraceCleanupSchedule, p.Cfg.RetrievalTraceCleanupInterval, p.RetrievalTraceTask.Run); err != nil {
		p.Log.Error("failed to register retrieval trace cleanup task",
			slog.String("error", err.Error()))
	}

	// Register project deletion sweep task (every minute by default). Purges
	// projects whose deletion grace period has elapsed. Runs durably so pending
	// deletions survive restarts.
	if err := addScheduledTask(p.Scheduler, p.Log, "project_deletion_sweep",
		p.Cfg.ProjectDeletionSweepSchedule, p.Cfg.ProjectDeletionSweepInterval, p.DeletionTask.Run); err != nil {
		p.Log.Error("failed to register project deletion sweep task",
			slog.String("error", err.Error()))
	}

	// Register embedding job purge task (daily at 5am by default). Deletes old
	// terminal embedding jobs to prevent unbounded queue table growth.
	if err := addScheduledTask(p.Scheduler, p.Log, "embedding_job_purge",
		p.Cfg.EmbeddingJobPurgeSchedule, p.Cfg.EmbeddingJobPurgeInterval, p.EmbeddingPurgeTask.Run); err != nil {
		p.Log.Error("failed to register embedding job purge task",
			slog.String("error", err.Error()))
	}

	// Register the skill curator (daily at 3:30am by default). It only ages
	// agent-created, unpinned, unlocked skills in opted-in projects.
	if p.SkillCurator != nil {
		if err := addScheduledTask(p.Scheduler, p.Log, "skill_curator",
			p.Cfg.SkillCuratorSchedule, p.Cfg.SkillCuratorInterval, p.SkillCurator.Run); err != nil {
			p.Log.Error("failed to register skill curator task",
				slog.String("error", err.Error()))
		}
	}

	// Register the document parsing sweep (every 10 minutes by default). An
	// upload enqueues its parsing job outside the document insert's transaction,
	// so a crash or a cancelled request in between leaves a document with no
	// job and no content; this is the reconciliation that gives it one.
	documentParsingSweep := NewDocumentParsingSweepTask(
		p.DB, p.Log,
		time.Duration(p.Cfg.DocumentParsingSweepMinAgeMinutes)*time.Minute,
		p.Cfg.DocumentParsingSweepBatchSize,
	)
	if err := addScheduledTask(p.Scheduler, p.Log, "document_parsing_sweep",
		p.Cfg.DocumentParsingSweepSchedule, p.Cfg.DocumentParsingSweepInterval, documentParsingSweep.Run); err != nil {
		p.Log.Error("failed to register document parsing sweep task",
			slog.String("error", err.Error()))
	}

	// Register the merge convergence sweep (every 5 minutes by default). It is
	// the safety net for the auto-merge-on-extraction path: a branch whose
	// auto-merge was skipped because its embeddings were not yet settled is
	// re-selected once ready and merged under the project's pipeline policy, so
	// extraction data cannot strand on a staging branch forever.
	mergeConvergenceSweep := NewMergeConvergenceSweepTask(
		p.DB, p.Log, p.GraphSvc,
		time.Duration(p.Cfg.MergeConvergenceSweepMinAgeMinutes)*time.Minute,
		p.Cfg.MergeConvergenceSweepBatchSize,
	)
	if err := addScheduledTask(p.Scheduler, p.Log, "merge_convergence_sweep",
		p.Cfg.MergeConvergenceSweepSchedule, p.Cfg.MergeConvergenceSweepInterval, mergeConvergenceSweep.Run); err != nil {
		p.Log.Error("failed to register merge convergence sweep task",
			slog.String("error", err.Error()))
	}

	// Register the branch row GC (every 6 hours by default). It deletes the
	// graph rows left behind by closed extraction branches past the project's
	// merge.branch_retention_days, so merged staging data cannot accumulate on
	// closed branches forever. Conservative: a branch with any unmerged residue
	// is skipped entirely.
	branchRowGC := NewBranchRowGCTask(p.DB, p.Log, p.Cfg.BranchRowGCBatchSize)
	branchRowGC.notifications = p.Notifications
	if err := addScheduledTask(p.Scheduler, p.Log, "branch_row_gc",
		p.Cfg.BranchRowGCSchedule, p.Cfg.BranchRowGCInterval, branchRowGC.Run); err != nil {
		p.Log.Error("failed to register branch row gc task",
			slog.String("error", err.Error()))
	}

	// Register duplicate-pair discovery (hourly by default). It is model-free and
	// writes nothing to the graph: it materialises exact-duplicate object pairs
	// into kb.consolidation_pairs for projects that opted in, which an agent then
	// drains (merging or recording a distinct verdict). The split keeps a 30k
	// object scan out of a model's context and makes the queue resumable and
	// observable.
	consolidationDiscovery := NewConsolidationDiscoveryTask(
		p.DB, p.Log, p.GraphSvc, p.Cfg.ConsolidationDiscoveryProjectBatch)
	if err := addScheduledTask(p.Scheduler, p.Log, "consolidation_discovery",
		p.Cfg.ConsolidationDiscoverySchedule, p.Cfg.ConsolidationDiscoveryInterval, consolidationDiscovery.Run); err != nil {
		p.Log.Error("failed to register consolidation discovery task",
			slog.String("error", err.Error()))
	}

	p.Log.Info("registered scheduled tasks",
		slog.Any("tasks", p.Scheduler.ListTasks()))

	return nil
}

// addScheduledTask registers a task using a cron schedule if provided, otherwise using an interval.
// The cron schedule takes precedence over the interval when both are specified.
// If the cron schedule is invalid, falls back to using the interval.
func addScheduledTask(s *Scheduler, log *slog.Logger, name, cronSchedule string, interval time.Duration, task TaskFunc) error {
	if cronSchedule != "" {
		log.Info("using cron schedule for task",
			slog.String("name", name),
			slog.String("schedule", cronSchedule))
		err := s.AddCronTask(name, cronSchedule, task)
		if err != nil {
			log.Warn("invalid cron schedule, falling back to interval",
				slog.String("name", name),
				slog.String("schedule", cronSchedule),
				slog.Duration("interval", interval),
				slog.String("error", err.Error()))
			return s.AddIntervalTask(name, interval, task)
		}
		return nil
	}
	return s.AddIntervalTask(name, interval, task)
}

// RegisterSchedulerLifecycle registers the scheduler with fx lifecycle
func RegisterSchedulerLifecycle(lc fx.Lifecycle, scheduler *Scheduler, cfg *Config) {
	if !cfg.Enabled {
		return
	}

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			return scheduler.Start(ctx)
		},
		OnStop: func(ctx context.Context) error {
			return scheduler.Stop(ctx)
		},
	})
}
