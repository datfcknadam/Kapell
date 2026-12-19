package siwc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"kapell/internal/benchtrace"
	"kapell/internal/domain"
)

const maxStream = 8 << 20

// Respond sends one stateless, tool-free request. This client only uses SIWC bearer tokens.
func (c *Client) Respond(ctx context.Context, model, input, effort string) (domain.Response, error) {
	return c.RespondWithSchema(ctx, model, input, effort, nil, 0)
}

// RespondWithSchema uses the Responses text.format contract when a schema is supplied.
func (c *Client) RespondWithSchema(ctx context.Context, model, input, effort string, schema json.RawMessage, maxOutput int) (domain.Response, error) {
	var result domain.Response
	if !domain.NamedModel(model) || domain.AutomaticEffortLevel(effort) < 0 {
		return result, errors.New("SIWC Responses requires an explicit model and bounded reasoning effort")
	}
	endAuth := benchtrace.Start("authorization")
	access, err := c.accessToken(ctx)
	endAuth()
	if err != nil {
		return result, err
	}
	endRequest := benchtrace.Start("prepare_http")
	payload, err := responsePayload(model, input, effort, schema, maxOutput)
	if err != nil {
		endRequest()
		return result, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resource+"/responses", bytes.NewReader(payload))
	if err != nil {
		endRequest()
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	endRequest()
	defer benchtrace.Start("inference")()
	res, err := c.http.Do(req)
	if err != nil {
		return result, err
	}
	defer res.Body.Close()
	result, err = readResponsesHTTP(res)
	result.Authorization = "siwc-oauth"
	return result, err
}

// ResponseRequestBytes measures the serialized body for a tool-free request.
func ResponseRequestBytes(model, input, effort string) int {
	payload, _ := responsePayload(model, input, effort, nil, 0)
	return len(payload)
}

func responsePayload(model, input, effort string, schema json.RawMessage, maxOutput int) ([]byte, error) {
	var format map[string]any
	if len(schema) != 0 {
		format = map[string]any{"format": map[string]any{
			"type": "json_schema", "name": "kapell_stage_result", "strict": true, "schema": schema,
		}}
	}
	return json.Marshal(struct {
		Model           string              `json:"model"`
		Input           []map[string]string `json:"input"`
		Store           bool                `json:"store"`
		Stream          bool                `json:"stream"`
		Reasoning       map[string]string   `json:"reasoning"`
		Text            map[string]any      `json:"text,omitempty"`
		MaxOutputTokens int                 `json:"max_output_tokens,omitempty"`
	}{Model: model, Input: []map[string]string{{"role": "user", "content": input}}, Stream: true, Reasoning: map[string]string{"effort": effort}, Text: format, MaxOutputTokens: maxOutput})
}

func readResponsesHTTP(res *http.Response) (domain.Response, error) {
	var result domain.Response
	if res.StatusCode != http.StatusOK {
		return result, responsesError(readServiceError(res, res.Body))
	}
	// Some intermediaries change the Content-Type. Validate the SSE framing and
	// terminal event instead. Inspect a JSON error envelope separately.
	mediaType := "missing"
	if header := res.Header.Get("Content-Type"); header != "" {
		mediaType = "invalid"
		if parsed, _, err := mime.ParseMediaType(header); err == nil && len(parsed) <= 128 {
			mediaType = parsed
		}
	}
	diagnostic := fmt.Sprintf("Responses HTTP %d, Content-Type %s", res.StatusCode, mediaType)
	if id := res.Header.Get("X-Request-Id"); requestID.MatchString(id) {
		diagnostic += " [request " + id + "]"
	}
	body := bufio.NewReader(res.Body)
	if first, _ := body.Peek(1); len(first) == 1 && first[0] == 0xef {
		if bom, _ := body.Peek(3); bytes.Equal(bom, []byte{0xef, 0xbb, 0xbf}) {
			_, _ = body.Discard(3)
		}
	}
	for range 1024 {
		first, err := body.Peek(1)
		if err != nil {
			return result, fmt.Errorf("%s: stream ended before an event: %w", diagnostic, err)
		}
		switch first[0] {
		case '\r', '\n', ' ', '\t':
			_, _ = body.Discard(1)
			continue
		case '{', '[':
			failure := readServiceError(res, body)
			return result, fmt.Errorf("%s: received a JSON response instead of SSE: %w", diagnostic, responsesError(failure))
		case '<':
			return result, fmt.Errorf("%s: received markup instead of SSE", diagnostic)
		}
		break
	}
	result, err := readStream(body)
	if err != nil {
		return result, fmt.Errorf("%s: %w", diagnostic, err)
	}
	return result, nil
}

func responsesError(failure *serviceError) error {
	if failure.Code == "subscription_sharing_usage_limit_exceeded" {
		return errors.Join(domain.LimitError{Shared: true}, failure)
	}
	return failure
}

type streamEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"`
	Code  string `json:"code"`
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
	Response struct {
		ID        string `json:"id"`
		Model     string `json:"model"`
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		Status string `json:"status"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
		Usage *struct {
			Input        *int64 `json:"input_tokens"`
			Output       *int64 `json:"output_tokens"`
			InputDetails struct {
				Cached *int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputDetails struct {
				Reasoning *int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	} `json:"response"`
}

func readStream(body io.Reader) (domain.Response, error) {
	scanner := bufio.NewScanner(io.LimitReader(body, maxStream))
	scanner.Buffer(make([]byte, 0, 4096), maxStream)
	var data, text strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if field, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(field, " "))
			continue
		}
		if line != "" || data.Len() == 0 {
			continue
		}
		var event streamEvent
		if json.Unmarshal([]byte(data.String()), &event) != nil {
			return domain.Response{}, errors.New("invalid Responses stream event")
		}
		data.Reset()
		switch event.Type {
		case "response.output_text.delta":
			text.WriteString(event.Delta)
		case "response.completed":
			result := domain.Response{ID: event.Response.ID, Model: event.Response.Model, Effort: event.Response.Reasoning.Effort, Usage: responseUsage(event), TerminalEvent: event.Type}
			if event.Response.Status != "" && event.Response.Status != "completed" {
				return result, errors.New("Responses terminal event has an unexpected status")
			}
			if strings.TrimSpace(text.String()) == "" {
				return result, errors.New("completed Responses stream had no text output")
			}
			result.Text = text.String()
			return result, nil
		case "response.failed", "response.incomplete", "error":
			code := event.Response.Error.Code
			if code == "" {
				code = event.Code
			}
			if code == "" {
				code = event.Error.Code
			}
			if !protocolCode.MatchString(code) {
				code = "unknown_error"
			}
			err := fmt.Errorf("Responses stream ended with %s (%s)", event.Type, code)
			if code == "subscription_sharing_usage_limit_exceeded" {
				err = errors.Join(domain.LimitError{Shared: true}, err)
			}
			return domain.Response{ID: event.Response.ID, Model: event.Response.Model, Usage: responseUsage(event), TerminalEvent: event.Type}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return domain.Response{}, err
	}
	return domain.Response{}, errors.New("stream ended without response.completed")
}

func responseUsage(event streamEvent) domain.Usage {
	var responses *int64
	if event.Type == "response.completed" || event.Type == "response.incomplete" {
		n := int64(1)
		responses = &n
	}
	if u := event.Response.Usage; u != nil {
		result := domain.Usage{Scope: "request", ModelResponses: responses, Input: u.Input, Output: u.Output, Cached: u.InputDetails.Cached, Reasoning: u.OutputDetails.Reasoning}
		if result.Input != nil && result.Cached != nil && *result.Input >= *result.Cached {
			uncached := *result.Input - *result.Cached
			result.Uncached = &uncached
		}
		return result
	}
	return domain.Usage{ModelResponses: responses}
}
