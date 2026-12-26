package plex

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const defaultWatchlistURL = "https://discover.provider.plex.tv/library/sections/watchlist/all"

// WatchlistItem is one item from the account-level Plex Universal Watchlist.
// TMDBID is the stable identity UDL uses; items without one are reported but
// cannot be added automatically.
type WatchlistItem struct {
	Type   string
	Title  string
	Year   int
	TMDBID int
	IMDBID string
}

// WatchlistResult is one conditional read of the Universal Watchlist.
type WatchlistResult struct {
	Items       []WatchlistItem
	ETag        string
	NotModified bool
}

type watchlistContainer struct {
	TotalSize   int                `xml:"totalSize,attr"`
	Videos      []watchlistXMLItem `xml:"Video"`
	Directories []watchlistXMLItem `xml:"Directory"`
}

type watchlistXMLItem struct {
	Type  string             `xml:"type,attr"`
	Title string             `xml:"title,attr"`
	Year  int                `xml:"year,attr"`
	GUIDs []watchlistXMLGUID `xml:"Guid"`
}

type watchlistXMLGUID struct {
	ID string `xml:"id,attr"`
}

// Watchlist reads the account-level Plex Universal Watchlist. Plex does not
// emit a webhook for watchlist changes, so callers should retain ETag and use
// the conditional request; an unchanged list is a small HTTP 304 response.
func (c *Client) Watchlist(ctx context.Context, etag string) (WatchlistResult, error) {
	if c.token == "" {
		return WatchlistResult{}, fmt.Errorf("plex: watchlist requires a token")
	}
	base := c.watchlistURL
	if base == "" {
		base = defaultWatchlistURL
	}

	var result WatchlistResult
	start := 0
	for {
		u, err := url.Parse(base)
		if err != nil {
			return WatchlistResult{}, fmt.Errorf("plex: watchlist URL: %w", err)
		}
		q := u.Query()
		q.Set("includeGuids", "1")
		q.Set("X-Plex-Token", c.token)
		if start > 0 {
			q.Set("X-Plex-Container-Start", strconv.Itoa(start))
		}
		u.RawQuery = q.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return WatchlistResult{}, fmt.Errorf("plex: watchlist request: %w", err)
		}
		req.Header.Set("User-Agent", "UDL/1.0")
		if start == 0 && etag != "" {
			req.Header.Set("If-None-Match", etag)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			// The Plex token is a query parameter for this endpoint. net/http
			// includes request URLs in transport errors, so redact before the
			// error reaches logs.
			return WatchlistResult{}, fmt.Errorf("plex: watchlist: %s", strings.ReplaceAll(err.Error(), c.token, "REDACTED"))
		}
		if resp.StatusCode == http.StatusNotModified && start == 0 {
			resp.Body.Close()
			return WatchlistResult{ETag: etag, NotModified: true}, nil
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
			return WatchlistResult{}, fmt.Errorf("plex: watchlist status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if start == 0 {
			result.ETag = resp.Header.Get("ETag")
		}
		var page watchlistContainer
		if err := xml.NewDecoder(resp.Body).Decode(&page); err != nil {
			resp.Body.Close()
			return WatchlistResult{}, fmt.Errorf("plex: decode watchlist: %w", err)
		}
		resp.Body.Close()

		for _, item := range append(page.Videos, page.Directories...) {
			result.Items = append(result.Items, parseWatchlistItem(item))
		}
		if page.TotalSize == 0 || len(result.Items) >= page.TotalSize || len(page.Videos)+len(page.Directories) == 0 {
			break
		}
		start = len(result.Items)
	}
	return result, nil
}

func parseWatchlistItem(item watchlistXMLItem) WatchlistItem {
	out := WatchlistItem{Type: item.Type, Title: item.Title, Year: item.Year}
	for _, guid := range item.GUIDs {
		switch {
		case strings.HasPrefix(guid.ID, "tmdb://"):
			out.TMDBID, _ = strconv.Atoi(strings.TrimPrefix(guid.ID, "tmdb://"))
		case strings.HasPrefix(guid.ID, "imdb://"):
			out.IMDBID = strings.TrimPrefix(guid.ID, "imdb://")
		}
	}
	return out
}
