package siwc

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
)

func TestResponsesUseSubscriptionAndTerminalUsage(t *testing.T) {
	c := fixture(t, func(r *http.Request) (int, string) {
		if r.URL.String() != resource+"/responses" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer siwc-only" {
			t.Error("wrong Responses route or credential")
		}
		var body map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 5 || string(body["reasoning"]) != `{"effort":"low"}` || string(body["store"]) != "false" || string(body["stream"]) != "true" || string(body["model"]) != `"catalog-model"` || !strings.Contains(string(body["input"]), "KAPELL_OK") {
			t.Errorf("wrong payload: %v", body)
		}
		return 200, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"KAPELL_OK\"}\n\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\",\"model\":\"catalog-model\",\"reasoning\":{\"effort\":\"low\"},\"usage\":{\"input_tokens\":100,\"output_tokens\":8,\"input_tokens_details\":{\"cached_tokens\":80},\"output_tokens_details\":{\"reasoning_tokens\":2}}}}\n\n"
	})
	transport := c.http.Transport
	c.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		res, err := transport.RoundTrip(r)
		if err == nil {
			res.Header.Set("Content-Type", "text/event-stream; charset=utf-8")
		}
		return res, err
	})
	saveFixture(t, c, profile{Access: "siwc-only", Scopes: requestedScopes, Expires: time.Now().Add(time.Hour)})
	result, err := c.Respond(t.Context(), "catalog-model", "Reply with exactly KAPELL_OK", "low")
	if err != nil || result.Text != "KAPELL_OK" || result.ID != "resp_fixture" || result.Model != "catalog-model" || result.Effort != "low" ||
		result.TerminalEvent != "response.completed" || result.Authorization != "siwc-oauth" || result.Usage.Uncached == nil || *result.Usage.Uncached != 20 || result.Usage.Reasoning == nil || *result.Usage.Reasoning != 2 {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestResponsesPartialAndFailedStreams(t *testing.T) {
	prefix := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\r\n\r\n"
	for _, tc := range []struct {
		end   string
		quota bool
	}{
		{"", false},
		{"data: {\"type\":\"response.completed\"}\n", false},
		{"data: {\"type\":\"response.incomplete\"}\n\n", false},
		{"data: {\"type\":\"error\",\"code\":\"subscription_sharing_usage_limit_exceeded\"}\n\n", true},
		{"data: {\"type\":\"error\",\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}\n\n", true},
	} {
		got, err := readStream(strings.NewReader(prefix + tc.end))
		var limit domain.LimitError
		if err == nil || got.Text != "" || errors.As(err, &limit) != tc.quota || limit.Shared != tc.quota {
			t.Fatalf("partial result was mishandled: %+v %v", got, err)
		}
	}
}

func TestResponsesHTTPValidatesFramingAndReportsMislabeledBodies(t *testing.T) {
	valid := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"KAPELL_OK\"}\n\n" +
		"data: {\"type\":\"response.completed\"}\n\n"
	partial := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
	for _, tc := range []struct {
		name, mediaType, body, wantError string
		quota                            bool
	}{
		{"binary proxy", "application/octet-stream", valid, "", false},
		{"missing header", "", "\xef\xbb\xbf" + valid, "", false},
		{"text proxy", "text/plain", valid, "", false},
		{"JSON is not terminal SSE", "application/json", `{"status":"completed","output":"KAPELL_OK"}`, "received a JSON response", false},
		{"JSON admission error", "application/json", `{"detail":"sensitive content"}`, "during route admission", false},
		{"rate limit envelope", "text/event-stream", `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"sensitive content"}}`, "subscription_sharing_usage_limit_exceeded", true},
		{"markup from proxy", "text/html", "<html>sensitive content</html>", "received markup", false},
		{"partial with alternate MIME", "text/plain", partial, "without response.completed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}
			res.Header.Set("X-Request-Id", "req_test")
			if tc.mediaType != "" {
				res.Header.Set("Content-Type", tc.mediaType)
			}
			got, err := readResponsesHTTP(res)
			if tc.wantError == "" {
				if err != nil || got.Text != "KAPELL_OK" {
					t.Fatalf("%+v %v", got, err)
				}
				return
			}
			var limit domain.LimitError
			if got.Text != "" || err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), "req_test") ||
				!strings.Contains(err.Error(), "HTTP 200") || !strings.Contains(err.Error(), tc.mediaType) ||
				strings.Contains(err.Error(), "sensitive content") || errors.As(err, &limit) != tc.quota {
				t.Fatalf("unexpected result %+v and error %v", got, err)
			}
		})
	}
}

func TestResponsesSendsStrictSchemaWhenRequested(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string"}},"required":["verdict"],"additionalProperties":false}`)
	c := fixture(t, func(r *http.Request) (int, string) {
		var body struct {
			Store           bool
			Stream          bool
			MaxOutputTokens int `json:"max_output_tokens"`
			Text            struct {
				Format struct {
					Type   string
					Strict bool
					Schema json.RawMessage
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Store || !body.Stream || body.MaxOutputTokens != 300 ||
			body.Text.Format.Type != "json_schema" || !body.Text.Format.Strict || string(body.Text.Format.Schema) != string(schema) {
			t.Errorf("missing strict stateless Responses schema: %+v, %v", body, err)
		}
		return 200, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"verdict\\\":\\\"PASS\\\"}\"}\n\n" +
			"data: {\"type\":\"response.completed\"}\n\n"
	})
	saveFixture(t, c, profile{Access: "siwc-only", Scopes: requestedScopes, Expires: time.Now().Add(time.Hour)})
	result, err := c.RespondWithSchema(t.Context(), "catalog-model", "Review the fixture.", "low", schema, 300)
	if err != nil || result.Text != `{"verdict":"PASS"}` {
		t.Fatalf("%+v %v", result, err)
	}
}
