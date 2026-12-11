package documents

import (
	"log/slog"

	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/internal/storage"
)

var Module = fx.Module("documents",
	fx.Provide(
		// Adapt *storage.Service to the private uploadStorage interface.
		func(s *storage.Service) uploadStorage { return s },
		// Adapt *storage.Service to the image service's storage port.
		func(s *storage.Service) ImageStorage { return s },
		// Adapt *Service's unexported createFromUpload to the ingestor's port.
		provideDocumentCreator,
		NewRepository,
		provideService,
		NewImageRepository,
		NewImageService,
		NewHandler,
		NewUploadHandler,
		// The shared upload pipeline: HTTP handlers, chat attachments and MCP
		// document-upload all go through this one ingestor (#586).
		NewUploadIngestor,
	),
	fx.Invoke(RegisterRoutes),
)

// provideService wires the chunking and extraction pipeline hooks (provided by
// the extraction module) into the documents service so the ingestion seam can
// chunk and trigger extraction. NewService alone has nil hooks; the handler path
// injects them directly and the seam requires this explicit wiring.
func provideService(
	repo *Repository,
	chunking ChunkingService,
	extractionJobs ExtractionJobCreator,
	notifier DocumentEventNotifier,
	images *ImageService,
	log *slog.Logger,
) *Service {
	svc := NewService(repo, log)
	svc.AttachPipeline(chunking, extractionJobs)
	svc.WithDocumentEventNotifier(notifier)
	svc.WithImageService(images)
	return svc
}
