package discoveryjobs

import (
	"context"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/blueprints"
	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/documents"
	"github.com/emergent-company/emergent.memory/domain/extraction"
	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/domain/projects"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

var Module = fx.Module("discoveryjobs",
	fx.Provide(
		NewRepository,
		NewService,
		NewHandler,
		provideDiscoveryServiceWithMCP,
	),
	fx.Invoke(
		RegisterRoutes,
		wireAutoApply,
		wireAutoBackfill,
		wireTypeSimilarity,
		wireTaxonomy,
		wireModelLimits,
		startQueueRunner,
	),
)

// startQueueRunner begins draining kb.discovery_requests in the background. It
// uses a cancelable background context (the fx OnStart ctx carries a short
// start timeout and would kill the runner seconds after boot), cancelled on
// shutdown via OnStop.
func startQueueRunner(lc fx.Lifecycle, svc *Service) {
	runnerCtx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			go svc.StartQueueRunner(runnerCtx, 30*time.Second)
			return nil
		},
		OnStop: func(context.Context) error {
			cancel()
			return nil
		},
	})
}

// wireAutoApply injects the project-policy reader into the discovery service so
// pipeline_mode=auto projects can have their discovered schema applied at
// completion. discoveryjobs imports projects here (projects never imports
// discoveryjobs), so there is no cycle; fx resolves *projects.Service as part
// of the same application.
func wireAutoApply(svc *Service, proj *projects.Service) {
	if svc == nil || proj == nil {
		return
	}
	svc.SetPipelinePolicyReader(proj)
}

// wireAutoBackfill injects the extraction backfill trigger into the discovery
// service so a schema applied by auto-apply can re-extract documents when the
// policy asks for it. discoveryjobs imports extraction (extraction never imports
// discoveryjobs), so there is no cycle; fx resolves the jobs service as part of
// the same application.
func wireAutoBackfill(svc *Service, jobs *extraction.ObjectExtractionJobsService) {
	if svc == nil || jobs == nil {
		return
	}
	svc.SetBackfillTrigger(jobs)
}

// wireTypeSimilarity injects the classifier-based semantic type merger into the
// discovery service, so discovery converges semantically-similar types by
// asking the model "same concept?" with confidence instead of a hardcoded
// synonym table. It reuses the discovery model, so there is no new dependency.
func wireTypeSimilarity(svc *Service) {
	if svc == nil {
		return
	}
	svc.SetTypeSimilarity(NewClassifierTypeSimilarity(svc.completeWithLLM, typeSimilarityThresholdFromEnv(), svc.log))
}

// typeSimilarityThresholdFromEnv reads the cosine cutoff for the semantic type
// merge (DISCOVERY_TYPE_SIMILARITY_THRESHOLD, default 0.85). A value outside
// (0,1] falls back to the default.
func typeSimilarityThresholdFromEnv() float32 {
	raw := strings.TrimSpace(os.Getenv("DISCOVERY_TYPE_SIMILARITY_THRESHOLD"))
	if raw == "" {
		return defaultTypeSimilarityThreshold
	}
	n, err := strconv.ParseFloat(raw, 32)
	if err != nil || n <= 0 || n > 1 {
		return defaultTypeSimilarityThreshold
	}
	return float32(n)
}

// catalogHintsFromEnv reports whether the type-discovery prompt is seeded with
// the catalog types a batch lexically resembles (DISCOVERY_CATALOG_HINTS,
// default on). Set it to 0/false/off to fall back to the installed-types-only
// prompt, e.g. while measuring prompt cost.
func catalogHintsFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("DISCOVERY_CATALOG_HINTS"))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// wireModelLimits injects the provider model-limit resolver so the discovery
// output budget follows the resolved model's max_output_tokens instead of a
// hard-coded 8192. Optional in tests: a nil service leaves the default budget.
func wireModelLimits(svc *Service, resolver adk.ModelLimitResolver) {
	if svc == nil || resolver == nil {
		return
	}
	svc.modelLimitResolver = resolver
}

// wireTaxonomy injects the built-in common-entity taxonomy into the discovery
// service, so proposed types are aligned against a canonical, well-described set
// before new ones are invented, and the relationship phase prefers the catalog's
// relationship vocabulary. It reads the embedded blueprint packs directly (no DB,
// no blueprint apply). Best-effort: a failure leaves the taxonomy empty and
// discovery still works against the project's installed types.
func wireTaxonomy(svc *Service) {
	if svc == nil {
		return
	}
	// The catalog itself is kept on the service, not just its flattened type
	// list: the type-phase hints and the relationship pair index need the
	// endpoint pairs the flattened vocabulary drops (it is unique by name).
	// Assigned directly (same package) — an exported setter would grow the
	// cross-domain setter ratchet for a value this module owns.
	if cat, err := catalog.Load(); err == nil {
		svc.catalog = cat
	} else {
		svc.log.Warn("failed to load the built-in catalog; discovery runs without catalog hints", logger.Error(err))
	}
	defs, err := blueprints.ListBuiltinObjectTypes()
	if err != nil {
		svc.log.Warn("failed to load built-in type taxonomy; discovery runs without it", logger.Error(err))
		return
	}
	taxonomy := make([]ExistingType, 0, len(defs))
	for _, d := range defs {
		icon, _ := d.UI["icon"].(string)
		color, _ := d.UI["color"].(string)
		taxonomy = append(taxonomy, ExistingType{
			Name:        d.Name,
			Label:       d.Label,
			Description: d.Description,
			Category:    d.Category,
			Parent:      d.Parent,
			Tags:        d.Labels,
			Properties:  d.Properties,
			Required:    d.Required,
			Icon:        icon,
			Color:       color,
		})
	}

	var relDefs []blueprints.RelationshipTypeDef
	if rd, rerr := blueprints.ListBuiltinRelationshipTypes(); rerr == nil {
		relDefs = rd
	} else {
		svc.log.Warn("failed to load built-in relationship taxonomy; discovery runs without it", logger.Error(rerr))
	}
	svc.SetTaxonomy(taxonomy, relDefs)
}

// NewService creates a new discovery jobs service.
// modelFactory is injected by the adk.Module registered in main.go.
func NewService(repo *Repository, docSvc *documents.Service, cfg *config.Config, modelFactory *adk.ModelFactory, log *slog.Logger) *Service {
	return &Service{
		repo:             repo,
		docSvc:           docSvc,
		cfg:              cfg,
		modelFactory:     modelFactory,
		log:              log.With(slog.String("scope", "discoveryjobs.svc")),
		maxDocuments:     maxDocumentsFromEnv(),
		maxInputChars:    maxInputCharsFromEnv(),
		defaultBatchSize: batchSizeFromEnv(),
		maxTypes:         maxTypesFromEnv(),
		staleAfter:       staleJobAfterFromEnv(),
		catalogHints:     catalogHintsFromEnv(),
	}
}

// batchSizeFromEnv reads the default batch size (DISCOVERY_BATCH_SIZE, default
// DefaultDiscoveryBatchSize). A value outside the request validation range
// (1..50) or unparsable falls back to the default rather than failing startup.
func batchSizeFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("DISCOVERY_BATCH_SIZE"))
	if raw == "" {
		return DefaultDiscoveryBatchSize
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 50 {
		return DefaultDiscoveryBatchSize
	}
	return n
}

// maxTypesFromEnv reads the per-call type budget (DISCOVERY_MAX_TYPES, default
// discoveryDefaultMaxTypes). An unparsable or non-positive value falls back to
// the default instead of failing startup.
func maxTypesFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("DISCOVERY_MAX_TYPES"))
	if raw == "" {
		return discoveryDefaultMaxTypes
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return discoveryDefaultMaxTypes
	}
	return n
}

// staleJobAfterFromEnv reads how long a non-terminal job may go without
// progress before a new start supersedes it (DISCOVERY_STALE_JOB_MINUTES,
// default DefaultStaleJobAfter). A non-positive value disables takeover, which
// restores the strict one-run-per-project refusal.
func staleJobAfterFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("DISCOVERY_STALE_JOB_MINUTES"))
	if raw == "" {
		return DefaultStaleJobAfter
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return DefaultStaleJobAfter
	}
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Minute
}

// maxDocumentsFromEnv reads the per-run document cap, defaulting to
// DefaultDiscoveryMaxDocuments. An unparsable or non-positive value is ignored
// rather than failing startup: the default is the safe value for a tuning knob.
func maxDocumentsFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("DISCOVERY_MAX_DOCUMENTS"))
	if raw == "" {
		return DefaultDiscoveryMaxDocuments
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return DefaultDiscoveryMaxDocuments
	}
	return n
}

// maxInputCharsFromEnv reads the per-prompt document character budget,
// defaulting to DefaultDiscoveryMaxInputChars. Same tolerance as
// maxDocumentsFromEnv: a bad value falls back to the default instead of
// failing startup.
func maxInputCharsFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("DISCOVERY_MAX_INPUT_CHARS"))
	if raw == "" {
		return DefaultDiscoveryMaxInputChars
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return DefaultDiscoveryMaxInputChars
	}
	return n
}

// provideDiscoveryServiceWithMCP exposes the discovery service as mcp.DiscoveryFinalizer
// so the finalize-discovery tool is available to agents.
func provideDiscoveryServiceWithMCP(svc *Service) mcp.DiscoveryFinalizer {
	return svc
}
