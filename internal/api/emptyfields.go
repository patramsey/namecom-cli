package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// objectFields lets the SDK decode the requirements of a TLD that has none.
//
// The API writes an empty "fields" object as [], for .eu, .jp and .si among
// others, and the SDK's GetRequirement cannot decode a list into its map
// (namedotcom/core-api-go#13, as of v1.37.0), so `domain requirements eu`
// failed. Here an empty list under "fields", at any depth, becomes {}: it is
// the shape the API's own spec gives. Anything else is passed on byte for
// byte, so this does nothing once the API sends {} or the SDK accepts [], and
// can then be removed.
//
// `namecom api` and --debug still show what the API sent: neither goes through
// the SDK's client.
func objectFields(req *http.Request, resp *http.Response) (*http.Response, error) {
	if !strings.Contains(req.URL.Path, "/domaininfo/requirements/") ||
		resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Body == nil ||
		resp.Header.Get("Content-Encoding") != "" {
		return resp, nil
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	// A body that is not JSON is left for the SDK to report.
	if dec.Decode(&doc) == nil && emptyFieldsToObject(doc) {
		if fixed, err := json.Marshal(doc); err == nil {
			raw = fixed
			resp.ContentLength = int64(len(raw))
			resp.Header.Del("Content-Length")
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

// emptyFieldsToObject replaces each "fields": [] in v with {}, and reports
// whether there was one.
func emptyFieldsToObject(v any) bool {
	changed := false
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			if list, ok := child.([]any); ok && k == "fields" && len(list) == 0 {
				v[k] = map[string]any{}
				changed = true
			} else if emptyFieldsToObject(child) {
				changed = true
			}
		}
	case []any:
		for _, child := range v {
			if emptyFieldsToObject(child) {
				changed = true
			}
		}
	}
	return changed
}
