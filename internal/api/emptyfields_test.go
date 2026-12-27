package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	coreapigo "github.com/namedotcom/core-api-go"
)

func TestObjectFields(t *testing.T) {
	const requirements, other = "/core/v1/domaininfo/requirements/eu", "/core/v1/domains/example.com"
	for _, tc := range []struct{ name, path, body, want string }{
		{"empty list", requirements, `{"requirements":{"fields":[]}}`, `{"requirements":{"fields":{}}}`},
		{"nested, in an option", requirements,
			`{"requirements":{"fields":{"a":{"fields":[],"options":[{"fields":[],"value":"x"}]}}}}`,
			`{"requirements":{"fields":{"a":{"fields":{},"options":[{"fields":{},"value":"x"}]}}}}`},
		{"real lists stay", requirements,
			`{"n":12345678901234567890,"options":[],"requirements":{"fields":[]}}`,
			`{"n":12345678901234567890,"options":[],"requirements":{"fields":{}}}`},
		// Fixed upstream, or never broken: the same bytes, spacing and all.
		{"already an object", requirements, `{ "requirements": {"fields": {}}, "claimsCheckRequired": [] }`, `{ "requirements": {"fields": {}}, "claimsCheckRequired": [] }`},
		{"a list that is not empty", requirements, `{ "fields": ["a"] }`, `{ "fields": ["a"] }`},
		{"not JSON", requirements, `<html>`, `<html>`},
		{"another endpoint", other, `{ "fields": [] }`, `{ "fields": [] }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := finalResponseClient{srv.Client()}.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			if err != nil || string(got) != tc.want {
				t.Errorf("body = %s (%v), want %s", got, err, tc.want)
			}
		})
	}
}

// Both shapes give the same result, so output does not change when the API
// starts sending {}.
func TestGetRequirementEmptyFields(t *testing.T) {
	var results []string
	for _, fields := range []string{`[]`, `{}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"tldInfo":{"tld":"eu"},"contacts":{"type":"string","required":true,"fields":`+fields+`},"requirements":{"description":"none","fields":`+fields+`}}`)
		}))
		client, err := New(Options{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.SDK().DomainInfo.GetRequirement(t.Context(), &coreapigo.GetRequirementRequest{Tld: "eu"})
		srv.Close()
		if err != nil {
			t.Fatalf("fields %s: %v", fields, err)
		}
		// Marshalled, as -o json does; String gives the body as it was received.
		doc, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, string(doc))
	}
	if results[0] != results[1] {
		t.Errorf("[] gave\n%s\n{} gave\n%s", results[0], results[1])
	}
}
