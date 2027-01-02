package icons

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/galq/blackflame/internal/config"
)

const maxIconBytes = 1 << 20 // 1 MiB

var iconNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

type Content struct {
	Name        string
	ContentType string
	Bytes       []byte
	ETag        string
}

type Service struct {
	db      *sql.DB
	client  *http.Client
	baseURL string
	logger  *slog.Logger

	mu      sync.Mutex
	allowed func(string) bool
	missing map[string]time.Time
}

const missingIconTTL = 5 * time.Minute
const maxMissingIcons = 4096

func New(db *sql.DB, baseURL string, logger *slog.Logger) *Service {
	return &Service{
		db:      db,
		client:  &http.Client{Timeout: 10 * time.Second},
		baseURL: strings.TrimRight(baseURL, "/"),
		logger:  logger,
		missing: map[string]time.Time{},
	}
}

// SetBaseURL updates the icon source when configuration is reloaded.
func (s *Service) SetBaseURL(baseURL string) {
	s.mu.Lock()
	s.baseURL = strings.TrimRight(baseURL, "/")
	s.missing = map[string]time.Time{}
	s.mu.Unlock()
}

func (s *Service) currentBaseURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baseURL
}

// SetAllowed restricts on-demand upstream fetches to icons that are actually
// referenced by content (or present in the curated list). This prevents
// unauthenticated clients from using /icons/{name} as an arbitrary upstream
// fetcher and unbounded cache-filling primitive. It is the default predicate
// for Get and ServeHTTP; server requests use GetFor/ServeHTTPFor with
// per-request visibility.
func (s *Service) SetAllowed(allowed func(string) bool) {
	s.mu.Lock()
	s.allowed = allowed
	s.mu.Unlock()
}

func (s *Service) allowedCallback() func(string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowed
}

func isAllowedBy(name string, allowed func(string) bool) bool {
	if name == "" {
		return false
	}
	if _, ok := curatedSet()[name]; ok {
		return true
	}
	if allowed == nil {
		return false
	}
	return allowed(name)
}

// Access describes which icons a request may resolve. Config should contain
// only the content visible to the requester (for anonymous requests, a public
// snapshot); curated icons and icons referenced by Config are available.
// Admin requests may additionally read already-cached or uploaded icons that
// are not currently referenced, while upstream fetches remain restricted to
// referenced icons.
type Access struct {
	Config *config.Config
	Admin  bool
}

func (s *Service) recentlyMissing(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry, ok := s.missing[name]
	if !ok {
		return false
	}
	if time.Now().After(expiry) {
		delete(s.missing, name)
		return false
	}
	return true
}

func (s *Service) markMissing(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.missing) >= maxMissingIcons {
		now := time.Now()
		for key, expiry := range s.missing {
			if now.After(expiry) {
				delete(s.missing, key)
			}
		}
		if len(s.missing) >= maxMissingIcons {
			return
		}
	}
	s.missing[name] = time.Now().Add(missingIconTTL)
}

func (s *Service) clearMissing(name string) {
	s.mu.Lock()
	delete(s.missing, name)
	s.mu.Unlock()
}

// Referenced reports whether an icon name is used by content. Branding logos
// and item icons are included; the curated picker list is handled separately.
func Referenced(cfg *config.Config, name string) bool {
	name = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(name), ".svg"), ".png")
	if cfg == nil {
		return false
	}
	if strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(cfg.Branding.Logo), ".svg"), ".png") == name {
		return true
	}
	for _, board := range cfg.Boards {
		for _, section := range board.Sections {
			for _, item := range section.Items {
				if strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(item.Icon), ".svg"), ".png") == name {
					return true
				}
			}
		}
	}
	return false
}

func (s *Service) Get(ctx context.Context, name string) (Content, error) {
	return s.get(ctx, name, s.allowedCallback(), false)
}

// GetFor resolves an icon for a request with the given visibility. Cached and
// custom database icons are only served when they are curated or referenced
// by the visible config, unless the caller is an authenticated administrator.
func (s *Service) GetFor(ctx context.Context, name string, access Access) (Content, error) {
	var allowed func(string) bool
	if access.Config != nil {
		allowed = func(name string) bool { return Referenced(access.Config, name) }
	}
	return s.get(ctx, name, allowed, access.Admin)
}

func (s *Service) get(ctx context.Context, name string, allowed func(string) bool, trusted bool) (Content, error) {
	name = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(name), ".svg"), ".png")
	if !iconNameRE.MatchString(name) {
		return Content{}, fmt.Errorf("invalid icon name")
	}
	permitted := isAllowedBy(name, allowed)
	if !permitted && !trusted {
		return Content{}, sql.ErrNoRows
	}
	if content, err := s.fromDB(ctx, name); err == nil {
		return content, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Content{}, err
	}
	if strings.HasPrefix(name, "custom-") {
		return Content{}, sql.ErrNoRows
	}
	// Admins browse the whole catalog in the picker. Anonymous visitors still
	// reach upstream only for curated icons and icons used by visible content.
	if !permitted && trusted {
		_, permitted = catalogSet()[name]
	}
	if !permitted || s.recentlyMissing(name) {
		return Content{}, sql.ErrNoRows
	}

	for _, url := range sourceURLs(s.currentBaseURL(), name) {
		content, err := s.fetch(ctx, name, url)
		if err == nil {
			s.clearMissing(name)
			return content, nil
		}
		if !errors.Is(err, errNotFound) {
			s.logger.Debug("icon fetch failed", "name", name, "url", url, "error", err)
		}
	}
	if ctx.Err() == nil {
		s.markMissing(name)
	}
	return Content{}, sql.ErrNoRows
}

func (s *Service) Upload(ctx context.Context, filename string, r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxIconBytes+1))
	if err != nil {
		return "", fmt.Errorf("read icon: %w", err)
	}
	if len(data) == 0 {
		return "", fmt.Errorf("icon is empty")
	}
	if len(data) > maxIconBytes {
		return "", fmt.Errorf("icon exceeds %d bytes", maxIconBytes)
	}
	contentType := http.DetectContentType(data)
	extension := strings.ToLower(filepathExt(filename))
	if declared := mime.TypeByExtension(extension); declared != "" {
		contentType = strings.TrimSpace(strings.Split(declared, ";")[0])
	}
	if extension == ".svg" && (contentType == "text/xml" || contentType == "application/xml" || contentType == "text/plain") {
		contentType = "image/svg+xml"
	}
	switch contentType {
	case "image/png", "image/jpeg", "image/webp", "image/svg+xml":
	default:
		return "", fmt.Errorf("unsupported icon type %q", contentType)
	}
	if contentType == "image/svg+xml" {
		data, err = sanitizeSVG(data)
		if err != nil {
			return "", err
		}
	}

	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return "", fmt.Errorf("generate icon name: %w", err)
	}
	name := "custom-" + hex.EncodeToString(suffix)
	if err := s.store(ctx, name, contentType, data, "", ""); err != nil {
		return "", err
	}
	return name, nil
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serveHTTP(w, r, func(ctx context.Context, name string) (Content, error) {
		return s.Get(ctx, name)
	})
}

// ServeHTTPFor serves /icons/{name} with the visibility of the requesting
// viewer.
func (s *Service) ServeHTTPFor(w http.ResponseWriter, r *http.Request, access Access) {
	s.serveHTTP(w, r, func(ctx context.Context, name string) (Content, error) {
		return s.GetFor(ctx, name, access)
	})
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request, get func(context.Context, string) (Content, error)) {
	name := r.PathValue("name")
	content, err := get(r.Context(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", content.ContentType)
	// Visibility depends on the viewer, so shared caches must not store icons:
	// they could serve an icon of a private item to anonymous visitors.
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("ETag", content.ETag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	if match := r.Header.Get("If-None-Match"); match != "" && match == content.ETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(content.Bytes)
}

func (s *Service) fromDB(ctx context.Context, name string) (Content, error) {
	var content Content
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT content_type, bytes FROM icons WHERE name = ?`, name).Scan(&content.ContentType, &data)
	if err != nil {
		return Content{}, err
	}
	if content.ContentType == "image/svg+xml" {
		sanitized, err := sanitizeSVG(data)
		if err != nil {
			return Content{}, err
		}
		data = sanitized
	}
	content.Name = name
	content.Bytes = data
	content.ETag = etag(data)
	return content, nil
}

// sourceURLs lists where an icon may live, in order of preference.
// dashboard-icons keeps each format in its own directory, and about a fifth of
// its icons have no SVG. The PNG also covers SVGs that the sanitizer rejects,
// and the WebP covers PNGs over the size limit.
func sourceURLs(baseURL, name string) []string {
	urls := []string{baseURL + "/" + name + ".svg", baseURL + "/" + name + ".png"}
	if root, ok := strings.CutSuffix(baseURL, "/svg"); ok {
		urls = append(urls, root+"/png/"+name+".png", root+"/webp/"+name+".webp")
	}
	return urls
}

var errNotFound = errors.New("icon not found")

func (s *Service) fetch(ctx context.Context, name, rawURL string) (Content, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Content{}, err
	}
	req.Header.Set("User-Agent", "Blackflame/0.1")
	resp, err := s.client.Do(req)
	if err != nil {
		return Content{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Content{}, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return Content{}, fmt.Errorf("icon server returned %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxIconBytes+1))
	if err != nil {
		return Content{}, err
	}
	if len(data) > maxIconBytes {
		return Content{}, fmt.Errorf("icon exceeds %d bytes", maxIconBytes)
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	contentType = strings.TrimSpace(strings.Split(contentType, ";")[0])
	// Some upstream .svg files are really PNGs.
	if contentType == "image/svg+xml" && http.DetectContentType(data) == "image/png" {
		contentType = "image/png"
	}
	switch contentType {
	case "image/svg+xml":
		data, err = sanitizeSVG(data)
		if err != nil {
			return Content{}, err
		}
	case "image/png", "image/webp":
	default:
		return Content{}, fmt.Errorf("unsupported icon type %q", contentType)
	}
	if err := s.store(ctx, name, contentType, data, rawURL, resp.Header.Get("ETag")); err != nil {
		return Content{}, err
	}
	return Content{Name: name, ContentType: contentType, Bytes: data, ETag: etag(data)}, nil
}

func (s *Service) store(ctx context.Context, name, contentType string, data []byte, sourceURL, sourceETag string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO icons(name, content_type, bytes, source_url, etag, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			content_type = excluded.content_type,
			bytes = excluded.bytes,
			source_url = excluded.source_url,
			etag = excluded.etag,
			fetched_at = excluded.fetched_at`,
		name, contentType, data, nullString(sourceURL), nullString(sourceETag), time.Now().UTC().Format(time.RFC3339),
	)
	if err != nil {
		return fmt.Errorf("store icon: %w", err)
	}
	return nil
}

func sanitizeSVG(data []byte) ([]byte, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	sawRoot := false
	styleDepth := 0
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid SVG: %w", err)
		}
		switch value := token.(type) {
		case xml.StartElement:
			local := strings.ToLower(value.Name.Local)
			if !sawRoot {
				if local != "svg" {
					return nil, fmt.Errorf("unsafe SVG: root element must be svg")
				}
				sawRoot = true
			}
			switch local {
			case "script", "foreignobject", "iframe", "embed", "object", "handler", "listener":
				return nil, fmt.Errorf("unsafe SVG: %s is not allowed", local)
			case "style":
				styleDepth++
			}
			for _, attr := range value.Attr {
				name := strings.ToLower(attr.Name.Local)
				if strings.HasPrefix(name, "on") {
					return nil, fmt.Errorf("unsafe SVG: event attribute %s", name)
				}
				if name == "base" {
					return nil, fmt.Errorf("unsafe SVG: xml:base is not allowed")
				}
				attrValue := strings.ToLower(strings.TrimSpace(attr.Value))
				if name == "href" || name == "src" {
					if strings.HasPrefix(attrValue, "javascript:") ||
						strings.HasPrefix(attrValue, "vbscript:") ||
						strings.HasPrefix(attrValue, "data:") ||
						strings.HasPrefix(attrValue, "http://") ||
						strings.HasPrefix(attrValue, "https://") ||
						strings.HasPrefix(attrValue, "//") {
						return nil, fmt.Errorf("unsafe SVG: dangerous %s value", name)
					}
				}
				if dangerousCSS(attrValue) {
					return nil, fmt.Errorf("unsafe SVG: dangerous attribute value")
				}
			}
		case xml.EndElement:
			if strings.EqualFold(value.Name.Local, "style") && styleDepth > 0 {
				styleDepth--
			}
		case xml.CharData:
			if styleDepth > 0 && dangerousCSS(strings.ToLower(string(value))) {
				return nil, fmt.Errorf("unsafe SVG: dangerous stylesheet")
			}
		case xml.ProcInst:
			if strings.Contains(strings.ToLower(value.Target), "stylesheet") {
				return nil, fmt.Errorf("unsafe SVG: stylesheet processing instruction")
			}
		case xml.Directive:
			if bytes.Contains(bytes.ToLower(value), []byte("<!entity")) {
				return nil, fmt.Errorf("unsafe SVG: entity declarations are not allowed")
			}
		}
	}
	if !sawRoot {
		return nil, fmt.Errorf("unsafe SVG: missing svg element")
	}
	return data, nil
}

func dangerousCSS(value string) bool {
	compact := strings.ToLower(value)
	compact = strings.NewReplacer(" ", "", "\t", "", "\n", "", "\r", "", "'", "", "\"", "").Replace(compact)
	for _, marker := range []string{
		"javascript:", "vbscript:", "expression(", "@import", "-moz-binding",
		"behavior:", "url(http", "url(https", "url(//", "url(data:text/html",
	} {
		if strings.Contains(compact, marker) {
			return true
		}
	}
	return false
}

func etag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func filepathExt(name string) string {
	index := strings.LastIndexByte(name, '.')
	if index < 0 {
		return ""
	}
	return name[index:]
}

// Curated names for the icon picker. Arbitrary dashboard-icons slugs are also
// accepted by Get when content references them.
func Curated() []string {
	return curatedNames()
}

// names.txt lists every icon in the pinned dashboard-icons revision. Regenerate
// it with scripts/update-icon-names.sh when that revision changes.
//
//go:embed names.txt
var catalogText string

var catalogNames = sync.OnceValue(func() []string { return strings.Fields(catalogText) })

var catalogSet = sync.OnceValue(func() map[string]struct{} {
	set := make(map[string]struct{}, len(catalogNames()))
	for _, name := range catalogNames() {
		set[name] = struct{}{}
	}
	return set
})

// Catalog returns the names of all icons the picker can search.
func Catalog() []string {
	return catalogNames()
}

// Uploads returns the names of custom icons, newest first.
func (s *Service) Uploads(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM icons WHERE name LIKE 'custom-%' ORDER BY fetched_at DESC, name`)
	if err != nil {
		return nil, fmt.Errorf("list uploaded icons: %w", err)
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("list uploaded icons: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list uploaded icons: %w", err)
	}
	return names, nil
}

var curatedCache = sync.OnceValue(func() map[string]struct{} {
	set := make(map[string]struct{}, len(curatedNames()))
	for _, name := range curatedNames() {
		set[name] = struct{}{}
	}
	return set
})

func curatedSet() map[string]struct{} {
	return curatedCache()
}

func curatedNames() []string {
	return []string{
		"adguard-home", "audiobookshelf", "authentik", "caddy", "calibre-web",
		"cloudflare", "deluge", "docker", "duplicati", "gitea",
		"grafana", "heimdall", "home-assistant", "immich", "jellyfin",
		"jellyseerr", "kanboard", "kavita", "kubernetes", "lidarr", "mariadb",
		"mealie", "minio", "mongodb", "navidrome", "nextcloud", "nginx",
		"node-red", "openmediavault", "paperless-ngx", "photoprism",
		"pi-hole", "plex", "portainer", "postgresql", "prometheus", "proxmox",
		"qbittorrent", "radarr", "redis", "sonarr", "syncthing", "traefik",
		"trilium", "truenas", "unraid", "uptime-kuma", "vaultwarden", "zigbee2mqtt",
	}
}
