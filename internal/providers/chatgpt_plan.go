package providers

import (
	"context"
	"errors"
	"time"

	"kapell/internal/domain"
	"kapell/internal/siwc"
)

type chatGPTPlan struct {
	client *siwc.Client
}

func ChatGPTPlan(stateDir string) domain.Provider {
	p := &chatGPTPlan{}
	if stateDir != "" {
		p.client = siwc.New(stateDir)
	}
	return p
}

func (*chatGPTPlan) Capabilities() domain.Capabilities {
	// Keep route observations separate. A confirmed shared limit blocks both transports.
	return domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}
}

func (*chatGPTPlan) Quota(context.Context) domain.Quota {
	return domain.Quota{State: "unknown", Scope: domain.QuotaUnknown}
}

func (p *chatGPTPlan) Doctor(ctx context.Context) error {
	if p.client == nil {
		return siwc.ErrSignIn
	}
	return p.client.Check(ctx)
}

func (p *chatGPTPlan) Models(ctx context.Context) ([]domain.Model, error) {
	if p.client == nil {
		return nil, siwc.ErrSignIn
	}
	models, err := p.client.Models(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]domain.Model, 0, len(models))
	for i, model := range models {
		result = append(result, domain.Model{ID: model.ID, CatalogOrder: i + 1})
	}
	return result, nil
}

func (p *chatGPTPlan) Run(ctx context.Context, r domain.Request, _ func(domain.ProviderEvent)) (domain.Response, error) {
	if r.Write || r.Session != "" || !domain.NamedModel(r.Model) || (domain.IsAstra(r.Model) && !r.ExplicitModel) {
		return domain.Response{}, errors.New("ChatGPT Plan Responses requires a stateless text request and a catalog model")
	}
	if p.client == nil {
		return domain.Response{}, siwc.ErrSignIn
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
	}
	response, err := p.client.RespondWithSchema(ctx, r.Model, r.Prompt, r.Effort, r.OutputSchema, r.MaxOutputTokens)
	if err == nil && domain.IsAstra(response.Model) && !domain.IsAstra(r.Model) {
		err = errors.New("ChatGPT Plan Responses reported an unexpected Astra model")
	}
	if errors.Is(err, siwc.ErrSignIn) || errors.Is(err, siwc.ErrReconnect) || errors.Is(err, siwc.ErrConsent) {
		err = domain.UnavailableError{Reason: err.Error()}
	}
	return response, err
}
