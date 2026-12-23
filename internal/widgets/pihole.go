package widgets

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/galq/blackflame/internal/config"
)

const piholeLogoutTimeout = 5 * time.Second

// logoutPiHole releases a Pi-hole v6 API session. Pi-hole only allows a small
// number of concurrent sessions, so cleanup must run even when the widget
// refresh context has been canceled or its deadline exceeded.
func logoutPiHole(ctx context.Context, client *http.Client, base, sid string) {
	if sid == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), piholeLogoutTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cleanupCtx, http.MethodDelete, base+"/api/auth", nil)
	if err != nil {
		return
	}
	req.Header.Set("X-FTL-SID", sid)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 2048))
}

// isPiHoleV6Response reports whether the answer to a v6 login request came, or
// may have come, from a v6 server. A v5 web server knows nothing about /api/auth
// and answers with an HTML page. Server errors are inconclusive, so they count
// as v6 to keep the password out of the v5 URL.
func isPiHoleV6Response(statusCode int, body []byte) bool {
	switch {
	case statusCode == http.StatusBadRequest,
		statusCode == http.StatusUnauthorized,
		statusCode == http.StatusTooManyRequests,
		statusCode >= http.StatusInternalServerError:
		return true
	}
	var object map[string]json.RawMessage
	return json.Unmarshal(body, &object) == nil
}

type PiHoleData struct {
	Queries        int64   `json:"queries"`
	Blocked        int64   `json:"blocked"`
	PercentBlocked float64 `json:"percentBlocked"`
	DomainsBlocked int64   `json:"domainsBlocked"`
	Status         string  `json:"status,omitempty"`
}

func fetchPiHole(ctx context.Context, cfg *config.PiHoleWidget) (any, error) {
	base := strings.TrimRight(cfg.URL, "/")
	secret, err := cfg.Secret.Resolve()
	if err != nil {
		return nil, err
	}
	client := newHTTPClient(cfg.InsecureSkipVerify)

	// Pi-hole v6 uses a session id. If the instance has no password, summary
	// may be readable without authentication.
	sid := ""
	var authErr error
	// The v5 API takes its token in the URL, where proxies and access logs
	// record it. Only send the secret there when the login attempt showed that
	// this is not a v6 server, so a v6 password never ends up in a URL.
	mayBeV5 := secret == ""
	if secret != "" {
		var auth struct {
			Session struct {
				SID string `json:"sid"`
			} `json:"session"`
		}
		body, _ := json.Marshal(map[string]string{"password": secret})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/auth", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			authErr = fmt.Errorf("v6 login request failed: %w", err)
		} else {
			payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			// A response that was cut off proves nothing about the server.
			mayBeV5 = readErr == nil && !isPiHoleV6Response(resp.StatusCode, payload)
			if resp.StatusCode == http.StatusOK {
				if err := json.Unmarshal(payload, &auth); err != nil {
					authErr = fmt.Errorf("decode v6 login response: %w", err)
				} else if auth.Session.SID == "" {
					authErr = fmt.Errorf("v6 login returned no session id")
				} else {
					sid = auth.Session.SID
				}
			} else {
				authErr = fmt.Errorf("v6 login returned %d", resp.StatusCode)
			}
		}
	}

	var v6 struct {
		Queries struct {
			Total          int64   `json:"total"`
			Blocked        int64   `json:"blocked"`
			PercentBlocked float64 `json:"percent_blocked"`
		} `json:"queries"`
		Gravity struct {
			DomainsBeingBlocked int64 `json:"domains_being_blocked"`
		} `json:"gravity"`
		Status string `json:"status"`
	}
	headers := map[string]string{}
	if sid != "" {
		headers["X-FTL-SID"] = sid
	}
	summaryErr := getJSON(ctx, client, base+"/api/stats/summary", headers, &v6)
	logoutPiHole(ctx, client, base, sid)
	if summaryErr == nil {
		return PiHoleData{
			Queries:        v6.Queries.Total,
			Blocked:        v6.Queries.Blocked,
			PercentBlocked: v6.Queries.PercentBlocked,
			DomainsBlocked: v6.Gravity.DomainsBeingBlocked,
			Status:         v6.Status,
		}, nil
	}

	if !mayBeV5 {
		if authErr != nil {
			return nil, fmt.Errorf("Pi-hole API is not reachable (%s): %w", authErr, summaryErr)
		}
		return nil, fmt.Errorf("Pi-hole API is not reachable: %w", summaryErr)
	}

	// Pi-hole v5 API.
	query := url.Values{}
	query.Set("summaryRaw", "")
	if secret != "" {
		query.Set("auth", secret)
	}
	var v5 struct {
		DNSQueriesToday     int64   `json:"dns_queries_today"`
		AdsBlockedToday     int64   `json:"ads_blocked_today"`
		AdsPercentageToday  float64 `json:"ads_percentage_today"`
		DomainsBeingBlocked int64   `json:"domains_being_blocked"`
		Status              string  `json:"status"`
	}
	endpoint := base + "/admin/api.php?" + query.Encode()
	if err := getJSON(ctx, client, endpoint, nil, &v5); err != nil {
		if authErr != nil {
			return nil, fmt.Errorf("Pi-hole API is not reachable (%s): %w", authErr, err)
		}
		return nil, fmt.Errorf("Pi-hole API is not reachable: %w", err)
	}
	return PiHoleData{
		Queries:        v5.DNSQueriesToday,
		Blocked:        v5.AdsBlockedToday,
		PercentBlocked: v5.AdsPercentageToday,
		DomainsBlocked: v5.DomainsBeingBlocked,
		Status:         v5.Status,
	}, nil
}
