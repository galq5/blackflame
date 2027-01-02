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

func testService(t *testing.T, baseURL string) *Service {
	t.Helper()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "icons.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return New(db, baseURL, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestCatalogIsSortedValidAndCoversCuratedIcons(t *testing.T) {
	names := Catalog()
	if len(names) < 4000 {
		t.Fatalf("catalog has only %d names", len(names))
	}
	for i, name := range names {
		if !iconNameRE.MatchString(name) {
			t.Errorf("catalog name %q cannot be requested", name)
		}
		if strings.HasPrefix(name, "custom-") {
			t.Errorf("catalog name %q collides with uploads", name)
		}
		if i > 0 && names[i-1] >= name {
			t.Errorf("catalog is not sorted and unique at %q", name)
		}
	}
	for _, name := range Curated() {
		if _, ok := catalogSet()[name]; !ok {
			t.Errorf("curated icon %q is not in the catalog", name)
		}
	}
}

func TestGetFallsBackToOtherFormats(t *testing.T) {
	const png = "\x89PNG\r\n\x1a\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/svg/unsafe.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
		case "/svg/mislabelled.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, png)
		case "/png/png-only.png", "/png/unsafe.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, png)
		case "/png/huge.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, png+strings.Repeat("x", maxIconBytes))
		case "/webp/huge.webp":
			w.Header().Set("Content-Type", "image/webp")
			_, _ = io.WriteString(w, "webp")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	service := testService(t, upstream.URL+"/svg")
	service.SetAllowed(func(string) bool { return true })

	for _, name := range []string{"png-only", "unsafe", "mislabelled"} {
		content, err := service.Get(context.Background(), name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if content.ContentType != "image/png" || string(content.Bytes) != png {
			t.Fatalf("%s: unexpected content %+v", name, content)
		}
	}
	if content, err := service.Get(context.Background(), "huge"); err != nil || content.ContentType != "image/webp" {
		t.Fatalf("oversized PNG did not fall back to WebP: %q %v", content.ContentType, err)
	}
	if _, err := service.Get(context.Background(), "absent"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("absent icon returned %v", err)
	}
}

func TestOnlyAdminsFetchFromTheCatalog(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h1v1z"/></svg>`)
	}))
	defer upstream.Close()
	service := testService(t, upstream.URL)
	ctx := context.Background()
	cfg := config.Default()

	if _, err := service.GetFor(ctx, "mailhog", Access{Config: cfg}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("anonymous catalog icon returned %v", err)
	}
	if _, err := service.GetFor(ctx, "not-in-the-catalog", Access{Config: cfg, Admin: true}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown icon returned %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("blocked icons reached upstream %d times", requests.Load())
	}
	if _, err := service.GetFor(ctx, "mailhog", Access{Config: cfg, Admin: true}); err != nil {
		t.Fatalf("admin catalog icon: %v", err)
	}
	if _, err := service.GetFor(ctx, "mailhog", Access{Config: cfg}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("anonymous read a cached catalog icon: %v", err)
	}
}
