// Copyright 2026 Hanzo AI, Inc.
// SPDX-License-Identifier: MIT OR Apache-2.0

package zip_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"

	"zap-proto.io/zip"
)

type frameGenIn struct {
	Prompt string     `json:"prompt"`
	Style  frameStyle `json:"style"`
}

type frameStyle struct {
	Palette string `json:"palette"`
}

type frameGenOut struct {
	URL string `json:"url"`
}

type chatIn struct {
	Message string `json:"message"`
}

type chatOut struct {
	Reply string `json:"reply"`
}

func newDiscoverApp(t *testing.T) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{AppName: "discover", DisableStartupMessage: true})
	app.Post("/v1/frame/generations", func(_ context.Context, in *frameGenIn) (*frameGenOut, error) {
		return &frameGenOut{URL: "https://cdn.hanzo.ai/f.png"}, nil
	}, zip.WithSummary("Generate layered frame"), zip.WithTags("frame"))
	app.Post("/v1/frame/edits", func(_ context.Context, in *frameGenIn) (*frameGenOut, error) {
		return &frameGenOut{URL: "https://cdn.hanzo.ai/e.png"}, nil
	}, zip.WithSummary("Edit layered frame"), zip.WithTags("frame"))
	app.Post("/v1/chat/completions", func(_ context.Context, in *chatIn) (*chatOut, error) {
		return &chatOut{Reply: "hi"}, nil
	}, zip.WithSummary("Chat completion"), zip.WithTags("chat"))
	// Existing GET route must never be shadowed by auto subtree discovery.
	app.Get("/v1/health", func(_ context.Context, _ *struct{}) (*chatOut, error) {
		return &chatOut{Reply: "ok"}, nil
	}, zip.WithSummary("Health check"), zip.WithTags("system"))
	return app
}

func TestOpenAPISlicingByPathTagOperation(t *testing.T) {
	app := newDiscoverApp(t)

	// 1. Slice by path prefix: only /v1/frame/* paths + transitive schemas (frameGenIn, frameStyle, frameGenOut).
	res, doc := answered(t, app, "GET", "/.well-known/openapi.json?path=/v1/frame")
	if res.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	paths := doc["paths"].(map[string]any)
	if len(paths) != 2 {
		t.Fatalf("paths count = %d, want 2: %v", len(paths), paths)
	}
	if _, ok := paths["/v1/frame/generations"]; !ok {
		t.Errorf("missing /v1/frame/generations")
	}
	if _, ok := paths["/v1/chat/completions"]; ok {
		t.Errorf("unexpected /v1/chat/completions in /v1/frame slice")
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	if _, ok := schemas["frameStyle"]; !ok {
		t.Errorf("transitive schema frameStyle missing from slice: %v", schemas)
	}
	if _, ok := schemas["chatIn"]; ok {
		t.Errorf("unreferenced schema chatIn leaked into /v1/frame slice")
	}

	// 2. Slice by capability (alias for tag).
	res, doc = answered(t, app, "GET", "/.well-known/openapi.json?capability=chat")
	if res.StatusCode != 200 {
		t.Fatalf("capability slice status = %d, want 200", res.StatusCode)
	}
	paths = doc["paths"].(map[string]any)
	if len(paths) != 1 || paths["/v1/chat/completions"] == nil {
		t.Fatalf("capability=chat paths = %v", paths)
	}

	// 3. Slice by operationId.
	res, doc = answered(t, app, "GET", "/.well-known/openapi.json?operation=post_frame_edits")
	if res.StatusCode != 200 {
		t.Fatalf("operation slice status = %d, want 200", res.StatusCode)
	}
	paths = doc["paths"].(map[string]any)
	if len(paths) != 1 || paths["/v1/frame/edits"] == nil {
		t.Fatalf("operation slice paths = %v", paths)
	}

	// 4. Unmatched filter returns 404 Problem Details listing available prefixes & tags.
	res, body := answered(t, app, "GET", "/.well-known/openapi.json?path=/v1/nonexistent")
	if res.StatusCode != 404 {
		t.Fatalf("unmatched slice status = %d, want 404", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	if body["available_prefixes"] == nil || body["available_tags"] == nil {
		t.Errorf("404 slice should advertise available_prefixes and available_tags: %v", body)
	}
}

func TestAutoSubtreeIndexAndActionable404And405(t *testing.T) {
	app := newDiscoverApp(t)

	// 1. GET /v1/frame returns auto subtree discovery index (no manual handler registered).
	res, body := answered(t, app, "GET", "/v1/frame")
	if res.StatusCode != 200 {
		t.Fatalf("GET /v1/frame status = %d, want 200: %v", res.StatusCode, body)
	}
	if body["name"] != "frame" || body["prefix"] != "/v1/frame" {
		t.Errorf("unexpected subtree header: %v", body)
	}
	ops := body["operations"].([]any)
	if len(ops) != 2 {
		t.Fatalf("expected 2 operations under /v1/frame, got %d: %v", len(ops), ops)
	}
	links := body["_links"].(map[string]any)
	if links["describedby"] != "/.well-known/openapi.json?path=%2Fv1%2Fframe" {
		t.Errorf("describedby = %v", links["describedby"])
	}

	// 2. Real GET route is never shadowed.
	res, body = answered(t, app, "GET", "/v1/health")
	if res.StatusCode != 200 || body["reply"] != "ok" {
		t.Fatalf("real GET /v1/health was shadowed: status=%d body=%v", res.StatusCode, body)
	}

	// 3. Wrong method on a real typed op returns 405 + Allow + operations + describedby.
	res, body = answered(t, app, "GET", "/v1/frame/generations")
	if res.StatusCode != 405 {
		t.Fatalf("GET /v1/frame/generations status = %d, want 405", res.StatusCode)
	}
	if res.Header.Get("Allow") != "POST" {
		t.Errorf("Allow = %q, want POST", res.Header.Get("Allow"))
	}
	if body["operations"] == nil || body["describedby"] == nil {
		t.Errorf("405 missing operations/describedby hints: %v", body)
	}

	// 4. Unmatched child under /v1/frame/* returns 404 with /v1/frame operations hint.
	res, body = answered(t, app, "GET", "/v1/frame/unknown")
	if res.StatusCode != 404 {
		t.Fatalf("GET /v1/frame/unknown status = %d, want 404", res.StatusCode)
	}
	hintOps, ok := body["operations"].([]any)
	if !ok || len(hintOps) != 2 {
		t.Errorf("404 under /v1/frame/unknown missing 2 sibling operations: %v", body)
	}

	// 5. Subtree index is a control route and never leaks into Declaration().Routes.
	for _, r := range app.Routes() {
		if r.Pattern == "/v1/frame" {
			t.Errorf("auto subtree index leaked into Declaration().Routes: %+v", r)
		}
	}

	// 6. When a real route exists at /v1/frame (e.g. POST /v1/frame), auto GET index
	// is NOT installed so GET /v1/frame still returns 405 with Allow: POST.
	app2 := zip.New(zip.Config{AppName: "occupied", DisableStartupMessage: true})
	app2.Post("/v1/frame", func(_ context.Context, _ *frameGenIn) (*frameGenOut, error) {
		return &frameGenOut{URL: "ok"}, nil
	})
	app2.Post("/v1/frame/edits", func(_ context.Context, _ *frameGenIn) (*frameGenOut, error) {
		return &frameGenOut{URL: "ok"}, nil
	})
	req := httptest.NewRequest("GET", "/v1/frame", nil)
	res2, err := app2.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(res2.Body)
	var b2 map[string]any
	_ = json.Unmarshal(raw, &b2)
	if res2.StatusCode != 405 {
		t.Fatalf("GET /v1/frame with POST /v1/frame registered = %d, want 405: %s", res2.StatusCode, raw)
	}
	if res2.Header.Get("Allow") != "POST" {
		t.Errorf("Allow = %q, want POST", res2.Header.Get("Allow"))
	}
	if b2["operations"] == nil {
		t.Errorf("expected operations hint in 405 body: %s", raw)
	}
}

func TestAutoSubtreeIndexNeverShadowsParameterizedRoute(t *testing.T) {
	type idIn struct {
		ID string `param:"id"`
	}
	app := zip.New(zip.Config{AppName: "param-shadow", DisableStartupMessage: true})
	app.Get("/v1/provider/:id", func(_ context.Context, in *idIn) (*chatOut, error) {
		return &chatOut{Reply: "provider:" + in.ID}, nil
	})
	app.Post("/v1/provider/slack/join", func(_ context.Context, _ *chatIn) (*chatOut, error) {
		return &chatOut{Reply: "joined"}, nil
	})

	// GET /v1/provider/slack MUST reach GET /v1/provider/:id rather than being
	// shadowed by an unauthenticated static subtree index at /v1/provider/slack.
	res, body := answered(t, app, "GET", "/v1/provider/slack")
	if res.StatusCode != 200 || body["reply"] != "provider:slack" {
		t.Fatalf("GET /v1/provider/slack shadowed :id handler: status=%d body=%v", res.StatusCode, body)
	}
}
