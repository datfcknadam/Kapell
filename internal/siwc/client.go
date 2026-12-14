package siwc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	issuer          = "https://auth.openai.com"
	resource        = "https://api.openai.com/v1"
	directScope     = "chatgpt.tokens.use.direct"
	requestedScopes = "openid profile email offline_access resource.invoke " + directScope
	dynamicClient   = "dynamic_agent_client"
)

var (
	ErrSignIn    = errors.New("run auth login chatgpt to connect ChatGPT")
	ErrReconnect = errors.New("ChatGPT authorization expired or was revoked; run auth login chatgpt again")
	ErrConsent   = errors.New("ChatGPT plan permission is disabled; run auth login chatgpt --consent")
	protocolCode = regexp.MustCompile(`^[a-zA-Z0-9_]{1,128}$`)
	requestID    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

type Client struct {
	dir         string
	http        *http.Client
	openBrowser func(context.Context, string) error
}

func New(stateDir string) *Client {
	return &Client{
		dir:         filepath.Join(stateDir, "auth", "chatgpt"),
		http:        &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		openBrowser: openBrowser,
	}
}

type Status struct {
	Profile        string    `json:"profile,omitempty"`
	Email          string    `json:"email,omitempty"`
	Active         bool      `json:"active"`
	State          string    `json:"state"`
	PlanPermission bool      `json:"plan_permission"`
	ExpiresAt      time.Time `json:"access_token_expires_at,omitzero"`
}

func (p profile) allowsPlan() bool {
	return slices.Contains(strings.Fields(p.Scopes), directScope)
}

func (p profile) status(id string, active bool) Status {
	s := Status{Profile: id, Email: p.Email, Active: active, State: "signed_out", PlanPermission: p.allowsPlan(), ExpiresAt: p.Expires}
	switch {
	case p.Reconnect:
		s.State = "reconnect_required"
	case p.Access != "":
		s.State = "signed_in"
	}
	return s
}

func (c *Client) Status(ctx context.Context) ([]Status, error) {
	statuses := []Status{}
	err := c.withRecord(ctx, func(r *record, _ string) error {
		for id, p := range r.Profiles {
			statuses = append(statuses, p.status(id, id == r.Active))
		}
		slices.SortFunc(statuses, func(a, b Status) int { return strings.Compare(a.Profile, b.Profile) })
		return nil
	})
	return statuses, err
}

type serviceError struct {
	Status    int
	Code      string
	RequestID string
	Param     string
	Shape     string
}

func (e *serviceError) Error() string {
	msg := fmt.Sprintf("ChatGPT returned HTTP %d", e.Status)
	if e.Code != "" {
		msg += " (" + e.Code + ")"
	}
	if e.Param != "" {
		msg += " at " + e.Param
	}
	if e.Shape == "admission" {
		msg += " during route admission"
	}
	if e.RequestID != "" {
		msg += " [request " + e.RequestID + "]"
	}
	if e.Code == "subscription_sharing_usage_limit_exceeded" {
		msg += "; see https://chatgpt.com/settings/usage"
	}
	return msg
}

func (c *Client) jsonRequest(ctx context.Context, endpoint string, form url.Values, bearer string, target any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("invalid ChatGPT service endpoint")
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("ChatGPT service request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return readServiceError(res, res.Body)
	}
	if target == nil {
		return nil
	}
	return decodeJSON(res.Body, target)
}

func decodeJSON(body io.Reader, target any) error {
	data, err := io.ReadAll(io.LimitReader(body, (2<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 2<<20 || json.Unmarshal(data, target) != nil {
		return errors.New("invalid ChatGPT service response")
	}
	return nil
}

func readServiceError(res *http.Response, payload io.Reader) *serviceError {
	e := &serviceError{Status: res.StatusCode}
	if id := res.Header.Get("X-Request-Id"); requestID.MatchString(id) {
		e.RequestID = id
	}
	// Error bodies can contain arbitrary server text. Only expose protocol codes.
	var body struct {
		Error  json.RawMessage `json:"error"`
		Detail json.RawMessage `json:"detail"`
	}
	if decodeJSON(payload, &body) == nil {
		var code string
		if len(body.Detail) > 0 {
			e.Shape = "admission"
		}
		if len(body.Error) > 0 {
			e.Shape = "oauth"
		}
		if json.Unmarshal(body.Error, &code) != nil {
			var structured struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			}
			_ = json.Unmarshal(body.Error, &structured)
			code = structured.Code
			if len(body.Error) > 0 {
				e.Shape = "structured"
			}
			if len(structured.Param) <= 128 && requestID.MatchString(strings.NewReplacer(".", "_", "[", "_", "]", "_").Replace(structured.Param)) {
				e.Param = structured.Param
			}
		}
		if protocolCode.MatchString(code) {
			e.Code = code
		}
	}
	return e
}

type tokenResponse struct {
	Access    string  `json:"access_token"`
	Refresh   string  `json:"refresh_token"`
	IDToken   string  `json:"id_token"`
	Scope     *string `json:"scope"`
	Type      string  `json:"token_type"`
	ExpiresIn int     `json:"expires_in"`
}

func (c *Client) exchange(ctx context.Context, form url.Values) (tokenResponse, error) {
	form.Set("resource", resource)
	var tokens tokenResponse
	err := c.jsonRequest(ctx, issuer+"/api/accounts/oauth/token", form, "", &tokens)
	if err == nil && (tokens.Access == "" || !strings.EqualFold(tokens.Type, "Bearer") || tokens.ExpiresIn <= 0 || tokens.ExpiresIn > 86400) {
		err = errors.New("incomplete ChatGPT token response")
	}
	return tokens, err
}

func (c *Client) accessToken(ctx context.Context) (string, error) {
	var access string
	err := c.withRecord(ctx, func(r *record, path string) error {
		id := r.Active
		p := r.Profiles[id]
		if p.Reconnect {
			return ErrReconnect
		}
		if p.Access == "" {
			return ErrSignIn
		}
		if !p.allowsPlan() {
			return ErrConsent
		}
		now := time.Now()
		if p.Expires.After(now.Add(time.Minute)) || (p.Refresh == "" && p.Expires.After(now)) {
			access = p.Access
			return nil
		}
		if p.Refresh == "" {
			r.Profiles[id] = p.cleared(true)
			return errors.Join(ErrReconnect, r.save(path))
		}
		tokens, err := c.exchange(ctx, url.Values{
			"grant_type": {"refresh_token"}, "client_id": {id}, "refresh_token": {p.Refresh},
		})
		if err != nil {
			var remote *serviceError
			if errors.As(err, &remote) && slices.Contains(terminalRefreshCodes, remote.Code) {
				r.Profiles[id] = p.cleared(true)
				return errors.Join(ErrReconnect, err, r.save(path))
			}
			return err
		}
		if tokens.Refresh == "" {
			return errors.New("ChatGPT refresh did not return a replacement token")
		}
		p.Access, p.Refresh, p.Expires = tokens.Access, tokens.Refresh, time.Now().Add(time.Duration(tokens.ExpiresIn)*time.Second)
		if tokens.Scope != nil {
			p.Scopes = *tokens.Scope
		}
		r.Profiles[id] = p
		if err := r.save(path); err != nil {
			return err
		}
		if !p.allowsPlan() {
			return ErrConsent
		}
		access = p.Access
		return nil
	})
	return access, err
}

var terminalRefreshCodes = []string{
	"invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused",
}

// Check validates the selected account's local grant and renews it when needed.
func (c *Client) Check(ctx context.Context) error {
	_, err := c.accessToken(ctx)
	return err
}

type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (c *Client) Models(ctx context.Context) ([]Model, error) {
	access, err := c.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Models []struct {
			Slug       string `json:"slug"`
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if err = c.jsonRequest(ctx, resource+"/models", nil, access, &catalog); err != nil {
		var remote *serviceError
		if errors.As(err, &remote) {
			return nil, responsesError(remote)
		}
		return nil, err
	}
	if catalog.Models == nil {
		return nil, errors.New("ChatGPT returned an invalid model catalog")
	}
	models := []Model{}
	for _, model := range catalog.Models {
		if model.Visibility == "list" && model.Slug != "" {
			models = append(models, Model{ID: model.Slug, Name: model.Name})
		}
	}
	return models, nil
}
