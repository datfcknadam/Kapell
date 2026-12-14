package siwc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const callbackPath = "/auth/callback"

var issuedID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)

type LoginOptions struct {
	Profile string
	New     bool
	Consent bool
}

func (c *Client) Login(ctx context.Context, opts LoginOptions) (Status, error) {
	ctx, stop := context.WithTimeout(ctx, 5*time.Minute)
	defer stop()
	var status Status
	err := c.withRecord(ctx, func(r *record, path string) error {
		id := r.Active
		if opts.Profile != "" {
			if _, ok := r.Profiles[opts.Profile]; !ok {
				return errors.New("unknown ChatGPT profile; see auth status")
			}
			id = opts.Profile
		} else if opts.New || id == "" {
			id = r.Pending
		}
		p := r.Profiles[id]
		if r.Host == "" {
			host, err := uuid.NewRandom()
			if err != nil {
				return err
			}
			r.Host = "urn:uuid:" + host.String()
			if err = r.save(path); err != nil {
				return err
			}
		}
		attempt, err := c.authorize(ctx, r.Host, id, p.IDToken, opts.Consent)
		if err != nil {
			return err
		}
		if id == "" {
			id = attempt.Client
			if _, exists := r.Profiles[id]; exists {
				return errors.New("registration returned an existing ChatGPT client")
			}
			r.Pending = id
			if err = r.save(path); err != nil {
				return err
			}
		}
		tokens, err := c.exchange(ctx, url.Values{
			"grant_type": {"authorization_code"}, "client_id": {id}, "code": {attempt.Code},
			"code_verifier": {attempt.Verifier}, "redirect_uri": {attempt.Redirect},
		})
		if err != nil {
			var remote *serviceError
			if errors.As(err, &remote) && remote.Code == "invalid_grant" {
				return fmt.Errorf("authorization code rejected; repeat auth login chatgpt: %w", err)
			}
			return err
		}
		identity, err := c.verifyIdentity(ctx, tokens.IDToken, id, attempt.Nonce, tokens.Access)
		if err != nil {
			return err
		}
		if p.Subject != "" && p.Subject != identity.Subject {
			return errors.New("ChatGPT account does not match the saved registration")
		}
		p = profile{Subject: identity.Subject, Email: identity.Email, IDToken: tokens.IDToken, Access: tokens.Access,
			Refresh: tokens.Refresh, Expires: time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)}
		if tokens.Scope != nil {
			p.Scopes = *tokens.Scope
		}
		r.Profiles[id] = p
		if r.Pending == id {
			r.Pending = ""
		}
		r.Active = id
		if err = r.save(path); err != nil {
			return err
		}
		status = p.status(id, true)
		return nil
	})
	return status, err
}

type authorization struct {
	Client, Code, Verifier, Redirect, Nonce string
	err                                     error
}

func (c *Client) authorize(ctx context.Context, host, id, hint string, consent bool) (authorization, error) {
	var result authorization
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return result, fmt.Errorf("start ChatGPT callback listener: %w", err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	result.Redirect = "http://" + address + callbackPath
	var random [96]byte
	rand.Read(random[:])
	state := base64.RawURLEncoding.EncodeToString(random[:32])
	result.Nonce = base64.RawURLEncoding.EncodeToString(random[32:64])
	result.Verifier = base64.RawURLEncoding.EncodeToString(random[64:])
	challenge := sha256.Sum256([]byte(result.Verifier))

	callback := make(chan authorization, 1)
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10,
		Handler: callbackHandler(address, state, id, result, callback),
	}
	defer server.Close()
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(listener) }()
	if err := c.openBrowser(ctx, authorizeURL(host, id, hint, consent, result.Redirect, state, result.Nonce, challenge[:])); err != nil {
		return result, err
	}
	select {
	case result = <-callback:
		return result, result.err
	case err := <-serverErr:
		return result, fmt.Errorf("ChatGPT callback stopped: %w", err)
	case <-ctx.Done():
		return result, ctx.Err()
	}
}

func authorizeURL(host, id, hint string, consent bool, redirect, state, nonce string, challenge []byte) string {
	params := url.Values{
		"response_type": {"code"}, "redirect_uri": {redirect}, "resource": {resource}, "scope": {requestedScopes},
		"ext_agent_host_id": {host}, "state": {state}, "nonce": {nonce},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge)},
	}
	if id == "" {
		params.Set("client_id", dynamicClient)
		params.Set("agent_name_hint", "Kapell")
	} else {
		params.Set("client_id", id)
		if hint != "" {
			params.Set("id_token_hint", hint)
		}
		if consent {
			params.Set("prompt", "consent")
		}
	}

	return issuer + "/api/accounts/authorize?" + params.Encode()
}

func callbackHandler(address, state, id string, base authorization, callback chan<- authorization) http.HandlerFunc {
	var received atomic.Bool
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet || r.Host != address || r.URL.Path != callbackPath {
			http.NotFound(w, r)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["state"]) != 1 || !sameValue(q.Get("state"), state) {
			http.Error(w, "Invalid authorization state.", http.StatusBadRequest)
			return
		}
		if !received.CompareAndSwap(false, true) {
			http.Error(w, "Authorization already received.", http.StatusConflict)
			return
		}
		response := base
		response.Client = q.Get("client_id")
		response.Code = q.Get("code")
		switch {
		case q.Get("error") == "access_denied":
			response.err = errors.New("ChatGPT authorization was declined")
		case q.Has("error") || len(q["code"]) != 1 || response.Code == "" || len(q["client_id"]) > 1:
			response.err = errors.New("invalid ChatGPT authorization callback")
		case id == "" && (!issuedID.MatchString(response.Client) || response.Client == dynamicClient):
			response.err = errors.New("ChatGPT registration did not return an issued client ID")
		case id != "" && q.Has("client_id") && response.Client != id:
			response.err = errors.New("ChatGPT callback client ID does not match the saved registration")
		case id != "":
			response.Client = id
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "Return to the Kapell terminal to finish sign-in.")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		callback <- response
	}
}

func sameValue(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func openBrowser(ctx context.Context, address string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", address)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32.exe", "url.dll,FileProtocolHandler", address)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", address)
	}
	// Browser launchers may echo arguments, including the retained ID token hint.
	if err := cmd.Run(); err != nil {
		return errors.New("could not open the system browser; run sign-in in a local desktop terminal")
	}
	return nil
}

func (o LoginOptions) Validate() error {
	if o.New && (strings.TrimSpace(o.Profile) != "" || o.Consent) {
		return errors.New("use --new separately from --profile or --consent")
	}
	return nil
}
