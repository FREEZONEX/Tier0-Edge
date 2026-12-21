package samplesubscribe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
)

func TestRejectsInvalidStreamRequestsBeforeOpening(t *testing.T) {
	service := unsv2.New(nil, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	cases := []struct {
		name, method, target string
		headers              map[string]string
	}{
		{"missing id", "GET", "/?includeSnapshot=true", nil},
		{"duplicate id", "GET", "/?subscriptionId=a&subscriptionId=b", nil},
		{"unknown parameter", "GET", "/?subscriptionId=a&owner=another", nil},
		{"invalid snapshot", "GET", "/?subscriptionId=a&includeSnapshot=1", nil},
		{"duplicate freshness", "GET", "/?subscriptionId=a&freshnessMs=1&freshnessMs=2", nil},
		{"zero freshness", "GET", "/?subscriptionId=a&freshnessMs=0", nil},
		{"excess freshness", "GET", "/?subscriptionId=a&freshnessMs=86400001", nil},
		{"non-integer freshness", "GET", "/?subscriptionId=a&freshnessMs=1.5", nil},
		{"unsupported resume", "GET", "/?subscriptionId=a", map[string]string{"Last-Event-ID": "opaque"}},
		{"unsupported fleet", "GET", "/?subscriptionId=a", map[string]string{"X-Fleet-Node-Id": "other"}},
		{"wrong method", "POST", "/?subscriptionId=a", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.Header.Set("Accept", "text/event-stream")
			for key, value := range tc.headers {
				req.Header.Set(key, value)
			}
			recorder := httptest.NewRecorder()
			Serve(recorder, req, service)
			if recorder.Code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", recorder.Code, recorder.Body.String())
			}
			var response struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.Error.Code != "INVALID_REQUEST" {
				t.Fatalf("unexpected error envelope: %s (%v)", recorder.Body.String(), err)
			}
		})
	}
}
