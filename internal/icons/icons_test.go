package icons

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/galq/blackflame/internal/config"
	"github.com/galq/blackflame/internal/store"
)

func TestSanitizeSVGAllowsPlainSVG(t *testing.T) {
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><path d="M0 0h10v10z" fill="#fff"/></svg>`
	out, err := sanitizeSVG([]byte(svg))
	if err != nil {
		t.Fatalf("plain SVG rejected: %v", err)
	}
	if string(out) != svg {
		t.Fatal("sanitizer changed safe SVG bytes")
	}
}

func TestSanitizeSVGRejectsDangerousContent(t *testing.T) {
	cases := map[string]string{
		"script":        `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`,
		"event attr":    `<svg xmlns="http://www.w3.org/2000/svg"><rect onload="alert(1)"/></svg>`,
		"foreignObject": `<svg xmlns="http://www.w3.org/2000/svg"><foreignObject><body xmlns="http://www.w3.org/1999/xhtml">x</body></foreignObject></svg>`,
		"entity href":   `<svg xmlns="http://www.w3.org/2000/svg"><a href="&#x6a;avascript:alert(1)"><text>x</text></a></svg>`,
		"style import":  `<svg xmlns="http://www.w3.org/2000/svg"><style>@import url(https://evil.example/x.css);</style></svg>`,
		"no svg root":   `<html><body>not an icon</body></html>`,
	}
	for name, svg := range cases {
		if _, err := sanitizeSVG([]byte(svg)); err == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}
}

func TestReferenced(t *testing.T) {
	cfg := config.Default()
	cfg.Branding.Logo = "brand.svg"
	cfg.Boards = []config.Board{{
		Slug: "home", Name: "Home",
		Sections: []config.Section{{
			Name:  "Apps",
			Items: []config.Item{{Kind: "app", Name: "A", URL: "https://a.example", Icon: "immich"}},
		}},
	}}
	if !Referenced(cfg, "brand") || !Referenced(cfg, "immich") {
		t.Fatal("expected referenced icons to be allowed")
	}
	if Referenced(cfg, "unreferenced") {
		t.Fatal("unreferenced icon was allowed")
	}
	if _, ok := curatedSet()["immich"]; !ok {
		t.Fatal("curated set is missing a known icon")
	}
}

func TestSanitizeSVGRejectsCaseVariants(t *testing.T) {
	for _, svg := range []string{
		strings.ReplaceAll(`<svg xmlns="http://www.w3.org/2000/svg"><SCRIPT>alert(1)</SCRIPT></svg>`, "<SCRIPT>", "<script>"),
		`<svg xmlns="http://www.w3.org/2000/svg"><SCRIPT>alert(1)</SCRIPT></svg>`,
	} {
		if _, err := sanitizeSVG([]byte(svg)); err == nil {
			t.Fatalf("expected uppercase script to be rejected: %s", svg)
		}
	}
}

func TestGetOnlyFetchesAllowedIcons(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h1v1z"/></svg>`)
	}))
	defer upstream.Close()

	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "icons.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	service := New(db, upstream.URL, logger)
	service.SetAllowed(func(name string) bool { return name == "allowed" })

	if _, err := service.Get(context.Background(), "unreferenced"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unreferenced icon returned %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("unreferenced icon triggered an upstream request")
	}

	content, err := service.Get(context.Background(), "allowed")
	if err != nil {
		t.Fatal(err)
	}
	if content.ContentType != "image/svg+xml" || requests.Load() != 1 {
		t.Fatalf("unexpected icon result: %+v requests=%d", content, requests.Load())
	}
	if _, err := service.Get(context.Background(), "allowed"); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("cached icon triggered another upstream request")
	}
}

func TestGetForRespectsVisibleConfigEvenWithCachedIcons(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h1v1z"/></svg>`)
	}))
	defer upstream.Close()

	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "icons.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	service := New(db, upstream.URL, logger)
	ctx := context.Background()
	const svg = `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h1v1z"/></svg>`
	if err := service.store(ctx, "cached-secret", "image/svg+xml", []byte(svg), "", ""); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Boards = []config.Board{
		{
			Slug: "public", Name: "Public",
			Sections: []config.Section{{Name: "Apps", Items: []config.Item{
				{Kind: "app", Name: "Public", URL: "https://public.example", Icon: "public-icon"},
				{Kind: "app", Name: "Private", URL: "https://private.example", Icon: "private-icon", Public: config.Bool(false)},
			}}},
		},
		{Slug: "secret", Name: "Secret", Public: config.Bool(false), Sections: []config.Section{{Name: "Apps", Items: []config.Item{
			{Kind: "app", Name: "Secret", URL: "https://secret.example", Icon: "board-secret-icon"},
		}}}},
	}
	anonymous := Access{Config: cfg.PublicSnapshot()}

	if _, err := service.GetFor(ctx, "private-icon", anonymous); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("anonymous private icon returned %v", err)
	}
	if _, err := service.GetFor(ctx, "board-secret-icon", anonymous); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("anonymous private-board icon returned %v", err)
	}
	if _, err := service.GetFor(ctx, "cached-secret", anonymous); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("anonymous cached secret icon returned %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("anonymous requests reached upstream %d times", requests.Load())
	}

	if _, err := service.GetFor(ctx, "public-icon", anonymous); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("public icon was not fetched once: %d", requests.Load())
	}

	if _, err := service.GetFor(ctx, "private-icon", Access{Config: cfg, Admin: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetFor(ctx, "cached-secret", anonymous); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("anonymous read newly cached private icon: %v", err)
	}
	if _, err := service.GetFor(ctx, "cached-secret", Access{Config: cfg, Admin: true}); err != nil {
		t.Fatal(err)
	}
}
