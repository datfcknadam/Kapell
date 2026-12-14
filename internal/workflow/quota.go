package workflow

import "kapell/internal/domain"

const sharedQuotaMessage = "ChatGPT subscription requests are paused; see https://chatgpt.com/settings/usage"

func (e Engine) quota(group string) (domain.Quota, error) {
	if group == "chatgpt-plan" || group == "chatgpt-plan-responses" {
		q, err := e.Store.Quota(domain.SubscriptionQuota)
		if err != nil || q.State == "exhausted" {
			return q, err
		}
	}
	return e.Store.Quota(group)
}

func (e Engine) blockQuota(group string, limit domain.LimitError) error {
	if limit.Shared {
		group = domain.SubscriptionQuota
	}
	return e.Store.Block(group, limit.Reset)
}
