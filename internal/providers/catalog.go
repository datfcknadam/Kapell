package providers

import (
	"context"
	"slices"
	"time"

	"kapell/internal/domain"
)

type rateWindow struct {
	UsedPercent *int   `json:"usedPercent"`
	ResetsAt    *int64 `json:"resetsAt"`
}

type rateLimits struct {
	RateLimits struct {
		Primary   *rateWindow `json:"primary,omitempty"`
		Secondary *rateWindow `json:"secondary,omitempty"`
	}
}

func (a *adapter) codexQuota(ctx context.Context) domain.Quota {
	limits, err := a.readRateLimits(ctx)
	if err != nil {
		return domain.Quota{State: "unknown", Scope: domain.QuotaUnknown}
	}
	return limits.quota()
}

func (a *adapter) readRateLimits(ctx context.Context) (rateLimits, error) {
	var limits rateLimits
	err := a.queryCodex(ctx, "account/rateLimits/read", nil, &limits)
	return limits, err
}

func (limits rateLimits) quota() domain.Quota {
	q := domain.Quota{State: "unknown", Scope: domain.QuotaUnknown}
	for name, window := range map[string]*rateWindow{"primary": limits.RateLimits.Primary, "secondary": limits.RateLimits.Secondary} {
		if window == nil || window.UsedPercent == nil {
			continue
		}
		at := time.Time{}
		if window.ResetsAt != nil && *window.ResetsAt > 0 {
			at = time.Unix(*window.ResetsAt, 0)
		}
		if q.Windows == nil {
			q.Windows = make(map[string]domain.QuotaWindow, 2)
		}
		q.Windows[name] = domain.QuotaWindow{UsedPercent: window.UsedPercent, ResetsAt: at}
		if *window.UsedPercent >= 100 {
			if !at.IsZero() && !at.After(time.Now()) {
				continue
			}
			q.State, q.Scope = "exhausted", domain.QuotaProvider
			if at.After(q.ResetsAt) {
				q.ResetsAt = at
			}
		} else if q.State == "unknown" {
			q.State, q.Scope = "available", domain.QuotaProvider
		}
	}
	return q
}

func (a *adapter) codexModels(ctx context.Context) ([]domain.Model, error) {
	var models []domain.Model
	var cursor *string
	for range 4 {
		var page struct {
			Data []struct {
				ID, Model                 string
				IsDefault, Hidden         bool
				SupportedReasoningEfforts []struct{ ReasoningEffort string }
			}
			NextCursor *string
		}
		params := map[string]any{"limit": 50, "includeHidden": false}
		if cursor != nil {
			params["cursor"] = *cursor
		}
		if err := a.queryCodex(ctx, "model/list", params, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			if m.Hidden {
				continue
			}
			id := m.Model
			if id == "" {
				id = m.ID
			}
			if id == "" {
				continue
			}
			model := domain.Model{ID: id, CatalogOrder: len(models) + 2}
			if m.IsDefault {
				model.CatalogOrder = 1
			}
			for _, effort := range m.SupportedReasoningEfforts {
				model.Efforts = append(model.Efforts, effort.ReasoningEffort)
			}
			models = append(models, model)
		}
		cursor = page.NextCursor
		if cursor == nil || *cursor == "" {
			break
		}
	}
	return models, nil
}

func (a *adapter) queryCodex(ctx context.Context, method string, params any, target any) error {
	return a.codexRPC(ctx, "", method, params, target)
}

func (a *adapter) codexRPC(ctx context.Context, home, method string, params any, target any) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rpc, err := startCodexRPC(ctx, a.config.Command, "", home, codexPolicy())
	if err != nil {
		return err
	}
	defer rpc.close()
	if err := rpc.initialize(); err != nil || method == "" {
		return err
	}
	return rpc.call(method, params, target, nil)
}

// ConfirmedModels applies configured model metadata only to live catalog entries.
// Configured model IDs remain constrained to the provider catalog.
func ConfirmedModels(ctx context.Context, p domain.Provider) ([]domain.Model, error) {
	a, ok := p.(*adapter)
	if !ok || a.config.Kind != "codex" {
		return p.Models(ctx)
	}
	models, err := a.codexModels(ctx)
	if err != nil || len(a.config.Models) == 0 {
		return models, err
	}
	var allowed []domain.Model
	for _, m := range models {
		for _, cfg := range a.config.Models {
			if cfg.ID != m.ID {
				continue
			}
			cfg.CatalogOrder = m.CatalogOrder
			if len(cfg.Efforts) == 0 {
				cfg.Efforts = m.Efforts
			} else {
				cfg.Efforts = slices.DeleteFunc(slices.Clone(cfg.Efforts), func(e string) bool { return !slices.Contains(m.Efforts, e) })
			}
			allowed = append(allowed, cfg)
		}
	}
	return allowed, nil
}
