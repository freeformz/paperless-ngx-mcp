package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestShareLinkList(t *testing.T) {
	rh := newRouteHandler(t)
	var got url.Values
	rh.Handle("GET", "/api/share_links/", func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		jsonHandler(t, 200, paginatedResponse([]map[string]any{{"id": 1, "slug": "abc", "document": 5, "document_title": "Invoice"}}, 1))(w, r)
	})
	client := testClientAndServer(t, rh)
	result := callTool(t, handleShareLinkList(client), map[string]any{
		"created_after":     "2025-01-01",
		"created_before":    "2025-06-30",
		"expiration_after":  "2025-07-01",
		"expiration_before": "2025-12-31",
		"ordering":          "-document__title",
	})
	assertNotError(t, result)

	want := map[string]string{
		"created__date__gte":    "2025-01-01",
		"created__date__lte":    "2025-06-30",
		"expiration__date__gte": "2025-07-01",
		"expiration__date__lte": "2025-12-31",
		"ordering":              "-document__title",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("query %s = %q, want %q", k, got.Get(k), v)
		}
	}

	results, _ := resultJSON(t, result)["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %v, want 1 item", results)
	}
	if title := results[0].(map[string]any)["document_title"]; title != "Invoice" {
		t.Errorf("document_title = %v, want Invoice", title)
	}
}

func TestShareLinkListNoFilters(t *testing.T) {
	rh := newRouteHandler(t)
	var got url.Values
	rh.Handle("GET", "/api/share_links/", func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		jsonHandler(t, 200, paginatedResponse([]map[string]any{}, 0))(w, r)
	})
	client := testClientAndServer(t, rh)
	result := callTool(t, handleShareLinkList(client), nil)
	assertNotError(t, result)
	for _, k := range []string{"created__date__gte", "created__date__lte", "expiration__date__gte", "expiration__date__lte", "ordering"} {
		if got.Has(k) {
			t.Errorf("query has %s = %q, want it unset", k, got.Get(k))
		}
	}
}

func TestShareLinkGet(t *testing.T) {
	rh := newRouteHandler(t)
	rh.Handle("GET", "/api/share_links/1/", jsonHandler(t, 200, map[string]any{"id": 1, "slug": "abc"}))
	client := testClientAndServer(t, rh)
	result := callTool(t, handleGetByID(client, "/api/share_links/%d/"), map[string]any{"id": float64(1)})
	assertNotError(t, result)
}

func TestShareLinkCreate(t *testing.T) {
	rh := newRouteHandler(t)
	var body map[string]any
	rh.Handle("POST", "/api/share_links/", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		jsonHandler(t, 201, map[string]any{"id": 1, "document": 5})(w, r)
	})
	client := testClientAndServer(t, rh)
	// slug is no longer a parameter: the server always generates one, so it must not be sent.
	result := callTool(t, handleShareLinkCreate(client), map[string]any{
		"document":            float64(5),
		"expiration":          "2025-12-31",
		"use_archive_version": false,
		"latest_version":      false,
		"slug":                "custom",
	})
	assertNotError(t, result)

	if body["document"] != float64(5) || body["expiration"] != "2025-12-31" || body["file_version"] != "original" {
		t.Errorf("body = %v", body)
	}
	if _, ok := body["slug"]; ok {
		t.Errorf("body has slug %v, want it omitted", body["slug"])
	}
}

func TestShareLinkCreateRequiresDocument(t *testing.T) {
	client := NewClient("http://unused", "unused")
	result := callTool(t, handleShareLinkCreate(client), map[string]any{})
	assertIsError(t, result)
}

func TestShareLinkDelete(t *testing.T) {
	rh := newRouteHandler(t)
	rh.Handle("DELETE", "/api/share_links/1/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	client := testClientAndServer(t, rh)
	result := callTool(t, handleDeleteByID(client, "/api/share_links/%d/"), map[string]any{"id": float64(1)})
	assertNotError(t, result)
}

// versionsRoute serves the version lookup of document id with the given status and body.
func versionsRoute(t *testing.T, rh *routeHandler, id string, status int, body string) {
	t.Helper()
	rh.Handle("GET", "/api/documents/"+id+"/", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("fields"); got != "id,versions" {
			t.Errorf("fields = %q, want id,versions", got)
		}
		statusRoute(status, body)(w, r)
	})
}

// sharePost records the body of the share link POST.
func sharePost(t *testing.T, rh *routeHandler, got *map[string]any) {
	t.Helper()
	rh.Handle("POST", "/api/share_links/", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		jsonHandler(t, 201, map[string]any{"id": 1, "slug": "abc"})(w, r)
	})
}

func TestShareLinkCreatePinsLatestVersion(t *testing.T) {
	const newer = `{"id":5,"versions":[{"id":9,"is_root":false},{"id":5,"is_root":true}]}`
	tests := []struct {
		name     string
		versions string
		extra    map[string]any
		want     float64 // the document posted
	}{
		{"default", newer, nil, 9},
		{"true", newer, map[string]any{"latest_version": true}, 9},
		{"true string", newer, map[string]any{"latest_version": "true"}, 9},
		{"padded blank", newer, map[string]any{"latest_version": ""}, 9},
		{"padded null", newer, map[string]any{"latest_version": "null"}, 9},
		// Merged in from an older document: newest, with a smaller id than the root.
		{"merged older document", `{"id":5,"versions":[{"id":2},{"id":5,"is_root":true}]}`, nil, 2},
		{"no other versions", `{"id":5,"versions":[{"id":5,"is_root":true}]}`, nil, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			rh := newRouteHandler(t)
			versionsRoute(t, rh, "5", 200, tt.versions)
			sharePost(t, rh, &body)
			args := map[string]any{"document": float64(5), "expiration": "2025-12-31", "use_archive_version": false}
			for k, v := range tt.extra {
				args[k] = v
			}
			result := callThroughMiddleware(t, testClientAndServer(t, rh), "share_link_create", args)
			assertNotError(t, result)

			want := map[string]any{"document": tt.want, "expiration": "2025-12-31", "file_version": "original"}
			if !reflect.DeepEqual(body, want) {
				t.Errorf("body = %v, want %v", body, want)
			}
			blocks := textBlocks(result)
			var link map[string]any
			if err := json.Unmarshal([]byte(blocks[0]), &link); err != nil || link["slug"] != "abc" {
				t.Errorf("first block = %q, want the link's JSON", blocks[0])
			}
			if mapped := tt.want != 5; mapped != (len(blocks) == 2) {
				t.Fatalf("text blocks = %q, want a mapping note: %v", blocks, mapped)
			} else if mapped && !strings.Contains(blocks[1], fmt.Sprintf("version %v,", tt.want)) {
				t.Errorf("note = %q, want it to name version %v", blocks[1], tt.want)
			}
		})
	}
}

// An explicit version id is shared as given, and latest_version: false shares any id as given with no lookup.
func TestShareLinkCreateAsGiven(t *testing.T) {
	t.Run("version id", func(t *testing.T) {
		var body map[string]any
		rh := newRouteHandler(t)
		versionsRoute(t, rh, "9", 404, `{"detail":"Not found."}`)
		rootRoute(rh, "9", 5)
		sharePost(t, rh, &body)
		result := callTool(t, handleShareLinkCreate(testClientAndServer(t, rh)), map[string]any{"document": float64(9)})
		assertNotError(t, result)
		if want := map[string]any{"document": float64(9)}; !reflect.DeepEqual(body, want) {
			t.Errorf("body = %v, want %v", body, want)
		}
		if blocks := textBlocks(result); len(blocks) != 1 {
			t.Errorf("text blocks = %q, want only the link", blocks)
		}
	})
	for _, in := range []any{false, "false"} {
		var body map[string]any
		rh := newRouteHandler(t) // no GET route: a lookup would fail the test
		sharePost(t, rh, &body)
		result := callTool(t, handleShareLinkCreate(testClientAndServer(t, rh)), map[string]any{"document": float64(5), "latest_version": in})
		assertNotError(t, result)
		if want := map[string]any{"document": float64(5)}; !reflect.DeepEqual(body, want) {
			t.Errorf("latest_version %#v: body = %v, want %v", in, body, want)
		}
	}
}

func TestShareLinkCreateLookupFailures(t *testing.T) {
	const notFound = `{"detail":"Not found."}`
	tests := []struct {
		name     string
		status   int
		versions string
		// rootStatus is 0 when /root/ must not be asked.
		rootStatus int
		root       string
		want       string
	}{
		{"forbidden", 403, `{"detail":"no"}`, 0, "", `"status_code": 403`},
		{"server error", 500, `boom`, 0, "", `"status_code": 500`},
		{"trashed or hidden root", 404, notFound, 200, `{"root_id":5}`, `"status_code": 404`},
		{"missing", 404, notFound, 404, notFound, "/api/documents/5/root/"},
		{"root lookup fails", 404, notFound, 500, `boom`, `"status_code": 500`},
		{"zero root", 404, notFound, 200, `{"root_id":0}`, `"status_code": 404`},
		{"negative root", 404, notFound, 200, `{"root_id":-1}`, `"status_code": 404`},
		{"no root_id", 404, notFound, 200, `{}`, "unexpected response"},
		{"not JSON", 200, `<html>`, 0, "", "unexpected response"},
		{"no versions field", 200, `{"id":5}`, 0, "", "unexpected response"},
		{"null versions", 200, `{"id":5,"versions":null}`, 0, "", "unexpected response"},
		{"empty versions", 200, `{"id":5,"versions":[]}`, 0, "", "unexpected response"},
		{"versions not a list", 200, `{"id":5,"versions":{}}`, 0, "", "unexpected response"},
		{"latest without id", 200, `{"id":5,"versions":[{},{"id":5}]}`, 0, "", "unexpected response"},
		{"root not listed", 200, `{"id":5,"versions":[{"id":9}]}`, 0, "", "unexpected response"},
		{"other document", 200, `{"id":6,"versions":[{"id":9},{"id":5}]}`, 0, "", "unexpected response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rh := newRouteHandler(t) // no POST route: creating a link would fail the test
			versionsRoute(t, rh, "5", tt.status, tt.versions)
			if tt.rootStatus != 0 {
				rh.Handle("GET", "/api/documents/5/root/", statusRoute(tt.rootStatus, tt.root))
			}
			result := callTool(t, handleShareLinkCreate(testClientAndServer(t, rh)), map[string]any{"document": float64(5)})
			assertErrorContains(t, result, tt.want)
			// A malformed version lookup's body isn't repeated back.
			if tt.status == 200 && strings.Contains(resultText(t, result), tt.versions) {
				t.Errorf("error = %q, want it without the response body", resultText(t, result))
			}
			// The error mustn't suggest latest_version: false, which would publish an older file.
			const note = "No share link was created: the version to share couldn't be verified."
			if blocks := textBlocks(result); len(blocks) != 2 || blocks[1] != note {
				t.Errorf("text blocks = %q, want the error and %q", blocks, note)
			}
		})
	}
}

func TestShareLinkCreateChecksOptionsFirst(t *testing.T) {
	client := testClientAndServer(t, newRouteHandler(t)) // no routes: any request fails the test
	for name, want := range map[string]string{
		"latest_version":       "latest_version must be true or false",
		"use_archive_version":  "use_archive_version must be true or false",
		"file_version_archive": "file_version_archive was renamed",
	} {
		assertErrorContains(t, callTool(t, handleShareLinkCreate(client), map[string]any{"document": float64(5), name: "maybe"}), want)
	}
}

func TestShareLinkCreatePostFailsAfterMapping(t *testing.T) {
	rh := newRouteHandler(t)
	versionsRoute(t, rh, "5", 200, `{"id":5,"versions":[{"id":9},{"id":5}]}`)
	rh.Handle("POST", "/api/share_links/", statusRoute(403, `{"detail":"Insufficient permissions"}`))
	result := callTool(t, handleShareLinkCreate(testClientAndServer(t, rh)), map[string]any{"document": float64(5)})
	assertErrorContains(t, result, "Insufficient permissions")
	if blocks := textBlocks(result); len(blocks) != 1 {
		t.Errorf("text blocks = %q, want only the API error", blocks)
	}
}

func TestShareLinkCreateSchema(t *testing.T) {
	tool := NewServer(NewClient("http://unused", "unused"), nil).GetTool("share_link_create")
	if tool == nil {
		t.Fatal("no share_link_create tool")
	}
	prop, _ := tool.Tool.InputSchema.Properties["latest_version"].(map[string]any)
	if prop["type"] != "boolean" {
		t.Errorf("latest_version schema = %v, want a boolean", prop)
	}
	if !slices.Equal(tool.Tool.InputSchema.Required, []string{"document"}) {
		t.Errorf("required = %v, want only document", tool.Tool.InputSchema.Required)
	}
}
