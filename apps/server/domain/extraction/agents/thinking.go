package agents

import (
	"context"

	"google.golang.org/adk/v2/model"

	"github.com/emergent-company/emergent.memory/pkg/adk"
)

// modelCreator is the slice of *adk.ModelFactory the extraction agents use.
// Declared as an interface so a test can supply a model that records the
// thinking toggle without standing up a provider.
type modelCreator interface {
	CreateModel(ctx context.Context) (model.LLM, error)
}

// createExtractionModel creates the model the extraction agents share, with
// chain-of-thought off.
//
// These agents ask for JSON, not for an analysis of it. The provider's default
// leaves thinking on for a tool-less request, and on a reasoning model that
// reasoning is returned as content and consumes the output budget — the
// truncation class fixed for discovery in #1790, and the same tax extraction
// was paying (#1833).
func createExtractionModel(ctx context.Context, f modelCreator) (model.LLM, error) {
	llm, err := f.CreateModel(ctx)
	if err != nil {
		return nil, err
	}
	adk.DisableThinking(llm)
	return llm, nil
}
