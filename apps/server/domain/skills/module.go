package skills

import (
	"context"
	"log/slog"

	"github.com/uptrace/bun"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/superadmin"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/embeddings"
)

// Module provides the skills domain.
var Module = fx.Module("skills",
	fx.Provide(
		fx.Annotate(
			func(db bun.IDB, log *slog.Logger, embSvc *embeddings.Service, cfg *config.Config, notifier SkillEventNotifier) *Repository {
				return NewRepository(db, log,
					WithEmbedder(embSvc),
					WithMaxContentSize(cfg.Skills.MaxContentSizeBytes),
					WithMaxFileBytes(cfg.Skills.MaxFileSizeBytes),
					WithMaxBundleBytes(cfg.Skills.MaxBundleSizeBytes),
					WithMaxBundleFiles(cfg.Skills.MaxBundleFiles),
					WithNotifier(notifier),
				)
			},
			// notifier is optional: a process built without the notifications
			// domain (CLI, dev MCP) writes skills silently.
			fx.ParamTags(``, ``, ``, ``, `optional:"true"`),
		),
	),
	// The resolver is optional for the same reason as the repository notifier:
	// a process without the notifications domain still reviews proposals, it
	// just has no inbox row to clear.
	fx.Provide(
		fx.Annotate(
			func(repo *Repository, log *slog.Logger, resolver ProposalResolver, notifier ProposalNotifier, enabler LearnedSkillEnabler) *ProposalService {
				ps := NewProposalService(repo, log)
				ps.SetResolver(resolver)
				ps.SetNotifier(notifier)
				ps.SetLearnedSkillEnabler(enabler)
				return ps
			},
			fx.ParamTags(``, ``, `optional:"true"`, `optional:"true"`, `optional:"true"`),
		),
	),
	fx.Provide(NewCurator),
	// The import endpoint's outbound half: the source resolver and the two fetch
	// hops. It is built from config, so every process that registers the skills
	// routes gets it.
	fx.Provide(NewImportSupport),
	fx.Provide(func(repo *Repository, mf *adk.ModelFactory, proposals *ProposalService, log *slog.Logger) *CaptureService {
		cs := NewCaptureService(repo, mf, log)
		cs.SetProposalService(proposals)
		return cs
	}),
	// superadmin is optional: when the superadmin feature module is not loaded,
	// NewHandler receives nil and global skill creation is not superadmin-gated.
	// The proposal resolver is optional for the same reason as above: the
	// handler's approve/reject endpoints clear the staged-proposal inbox row
	// when the notifications domain is present.
	fx.Provide(
		fx.Annotate(
			func(repo *Repository, log *slog.Logger, superadmin *superadmin.Repository, resolver ProposalResolver, imports *ImportSupport, enabler LearnedSkillEnabler) *Handler {
				h := NewHandler(repo, log, superadmin)
				// The handler owns its own ProposalService (tests build a handler
				// without the fx graph), so install the resolver on that instance.
				h.proposals.SetResolver(resolver)
				h.proposals.SetLearnedSkillEnabler(enabler)
				h.configureImports(imports)
				return h
			},
			fx.ParamTags(``, ``, `optional:"true"`, `optional:"true"`, ``, `optional:"true"`),
		),
	),
	fx.Invoke(RegisterRoutes),
	fx.Invoke(registerCaptureWorker),
)

// registerCaptureWorker runs the single background review poller for the
// process. Multiple replicas are safe: the claim query uses
// FOR UPDATE SKIP LOCKED.
func registerCaptureWorker(lc fx.Lifecycle, cs *CaptureService) {
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			cs.Start(context.Background())
			return nil
		},
		OnStop: func(context.Context) error {
			cs.Stop()
			return nil
		},
	})
}
