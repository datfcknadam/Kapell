package siwc

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"
)

func (c *Client) Logout(ctx context.Context) error {
	return c.withRecord(ctx, func(r *record, path string) error {
		id := r.Active
		p, ok := r.Profiles[id]
		if !ok || (p.Access == "" && p.Refresh == "" && p.IDToken == "") {
			return nil
		}
		var err error
		if p.Refresh != "" {
			for attempt := 0; attempt < 2; attempt++ {
				err = c.revoke(ctx, id, p.Refresh)
				var remote *serviceError
				if err == nil || (errors.As(err, &remote) && remote.Status < 500) || attempt == 1 {
					break
				}
				select {
				case <-ctx.Done():
				case <-time.After(500 * time.Millisecond):
				}
			}
		}
		r.Profiles[id] = p.cleared(false)
		if saveErr := r.save(path); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		if err != nil {
			return fmt.Errorf("signed out locally; remote revocation unconfirmed, disconnect Kapell in ChatGPT settings: %w", err)
		}
		return nil
	})
}

func (c *Client) revoke(ctx context.Context, id, refresh string) error {
	var discovery struct {
		Issuer     string `json:"issuer"`
		Revocation string `json:"revocation_endpoint"`
	}
	if err := c.jsonRequest(ctx, issuer+"/.well-known/openid-configuration", nil, "", &discovery); err != nil {
		return err
	}
	endpoint, err := url.Parse(discovery.Revocation)
	if err != nil || discovery.Issuer != issuer || endpoint.Scheme != "https" || endpoint.Host != "auth.openai.com" || endpoint.User != nil || endpoint.Path == "" || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return errors.New("invalid OpenAI revocation endpoint")
	}
	return c.jsonRequest(ctx, endpoint.String(), url.Values{"token": {refresh}, "token_type_hint": {"refresh_token"}, "client_id": {id}}, "", nil)
}
