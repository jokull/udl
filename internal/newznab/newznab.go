package newznab

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jokull/udl/internal/backoff"
	"github.com/jokull/udl/internal/httpclient"
	"golang.org/x/text/encoding/charmap"
)

// maxResponseSize limits indexer response bodies to 10MB.
const maxResponseSize = 10 * 1024 * 1024

// DefaultUserAgent is sent on every indexer request unless overridden via
// per-indexer Headers. Some indexers (e.g. NZBFinder) reject Go's default
// "Go-http-client/1.1" user agent with HTTP 403, making a valid API key look
// dead — including on the NZB download endpoint, which is fetched outside this
// package.
const DefaultUserAgent = httpclient.UserAgent

// Client talks to a single Newznab-compatible indexer.
type Client struct {
	Name    string
	URL     string // base URL like "https://api.nzbgeek.info"
	APIKey  string
	Headers map[string]string // extra HTTP headers sent on every request
	http    *http.Client

	gate    backoff.Gate // pauses searches while the indexer refuses them
	limited atomic.Bool  // whether the current pause is a rate limit
}

// A spent quota comes back in hours, anything else usually in minutes. The cap
// on a quota pause is short because some indexers free up one request at a time.
var (
	limitBackoff   = backoff.Policy{Base: 15 * time.Minute, Max: 2 * time.Hour}
	failureBackoff = backoff.Policy{Base: time.Minute, Max: time.Hour}
)

// maxRetryAfter bounds how long an indexer's own Retry-After is believed.
const maxRetryAfter = 24 * time.Hour

// SearchPause returns when searches resume (zero if they are not paused) and
// whether a rate limit caused the pause.
func (c *Client) SearchPause() (until time.Time, limited bool) {
	return c.gate.Until(), c.limited.Load()
}

// SanitizeURL removes the apikey parameter from a URL for safe logging.
func SanitizeURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	if q.Has("apikey") {
		q.Set("apikey", "***")
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// New creates a new Newznab client.
func New(name, baseURL, apiKey string) *Client {
	return &Client{
		Name:    name,
		URL:     strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Headers: map[string]string{"User-Agent": DefaultUserAgent},
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

// SetHeaders merges extra HTTP headers onto the client, overriding the
// default User-Agent when a "User-Agent" key is present.
func (c *Client) SetHeaders(h map[string]string) {
	for k, v := range h {
		c.Headers[k] = v
	}
}

// Release represents a single result from a Newznab search.
type Release struct {
	Title    string
	GUID     string
	Link     string `json:"-"` // NZB download URL, with the API key
	Size     int64
	PubDate  string
	Category int
	TVDBID   int
	IMDBID   string
	Season   string
	Episode  string
}

// SearchTV searches for TV episodes by TVDB ID, season, and episode.
func (c *Client) SearchTV(tvdbID, season, episode int) ([]Release, error) {
	return c.SearchTVContext(context.Background(), tvdbID, season, episode)
}

// SearchTVContext searches for TV episodes by TVDB ID, season, and episode.
func (c *Client) SearchTVContext(ctx context.Context, tvdbID, season, episode int) ([]Release, error) {
	params := url.Values{
		"t":      {"tvsearch"},
		"tvdbid": {strconv.Itoa(tvdbID)},
		"season": {strconv.Itoa(season)},
		"ep":     {strconv.Itoa(episode)},
	}
	return c.query(ctx, params)
}

// SearchMovie searches for movies by IMDB ID.
func (c *Client) SearchMovie(imdbID string) ([]Release, error) {
	return c.SearchMovieContext(context.Background(), imdbID)
}

// SearchMovieContext searches for movies by IMDB ID.
func (c *Client) SearchMovieContext(ctx context.Context, imdbID string) ([]Release, error) {
	params := url.Values{
		"t":      {"movie"},
		"imdbid": {imdbID},
	}
	return c.query(ctx, params)
}

// Search performs a general text search.
func (c *Client) Search(query string) ([]Release, error) {
	return c.SearchContext(context.Background(), query)
}

// SearchContext performs a general text search.
func (c *Client) SearchContext(ctx context.Context, query string) ([]Release, error) {
	params := url.Values{
		"t": {"search"},
		"q": {query},
	}
	return c.query(ctx, params)
}

// SearchWithCatContext performs a text search filtered by Newznab category.
// Category is a Newznab category code like "3010" (music/MP3) or "2000" (movies).
// If cat is empty, no category filter is applied.
func (c *Client) SearchWithCatContext(ctx context.Context, query, cat string) ([]Release, error) {
	params := url.Values{
		"t": {"search"},
		"q": {query},
	}
	if cat != "" {
		params.Set("cat", cat)
	}
	return c.query(ctx, params)
}

// SearchMovieText searches for movies by text query within movie categories.
func (c *Client) SearchMovieText(query string) ([]Release, error) {
	return c.SearchMovieTextContext(context.Background(), query)
}

// SearchMovieTextContext searches for movies by text query within movie categories.
func (c *Client) SearchMovieTextContext(ctx context.Context, query string) ([]Release, error) {
	params := url.Values{
		"t":   {"search"},
		"q":   {query},
		"cat": {"2000"},
	}
	return c.query(ctx, params)
}

// Caps checks the indexer's capabilities endpoint (?t=caps).
// Returns nil if the indexer is reachable and the API key is valid.
func (c *Client) Caps() error {
	return c.CapsContext(context.Background())
}

// CapsContext checks the indexer's capabilities endpoint (?t=caps).
func (c *Client) CapsContext(ctx context.Context) error {
	params := url.Values{
		"t":      {"caps"},
		"apikey": {c.APIKey},
	}
	reqURL := c.URL + "/api?" + params.Encode()

	// Bounded by context: c.http is shared with searches and NZB downloads.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := c.doGet(ctx, c.http, reqURL)
	if err != nil {
		return classifyTransportError("caps", reqURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return classifyStatusError("caps", reqURL, resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	return apiError("caps", body)
}

// DownloadNZB downloads the NZB file for a release.
func (c *Client) DownloadNZB(release Release) ([]byte, error) {
	return c.DownloadNZBContext(context.Background(), release)
}

// DownloadNZBContext downloads the NZB file for a release.
func (c *Client) DownloadNZBContext(ctx context.Context, release Release) ([]byte, error) {
	dlURL := release.Link
	if dlURL == "" {
		return nil, WrapInvalid("download_nzb", fmt.Errorf("release %q has no download link", release.Title))
	}

	// Append API key if not already present.
	if !strings.Contains(dlURL, "apikey=") {
		u, err := url.Parse(dlURL)
		if err != nil {
			return nil, WrapInvalid("download_nzb", fmt.Errorf("invalid download URL %q: %w", SanitizeURL(dlURL), err))
		}
		q := u.Query()
		q.Set("apikey", c.APIKey)
		u.RawQuery = q.Encode()
		dlURL = u.String()
	}

	return c.FetchNZB(ctx, dlURL, maxResponseSize)
}

// FetchNZB downloads an NZB by URL through this client's single request choke
// point, so the default User-Agent and any per-indexer header overrides apply.
// Callers outside this package must use it rather than a bare HTTP request:
// indexers such as NZBFinder answer Go's default user agent with HTTP 403, and
// a hand-rolled request silently loses the headers configured here.
//
// maxBytes caps the response; values <= 0 use the package default.
func (c *Client) FetchNZB(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	if rawURL == "" {
		return nil, WrapInvalid("download_nzb", fmt.Errorf("empty NZB URL"))
	}
	if maxBytes <= 0 {
		maxBytes = maxResponseSize
	}
	resp, err := c.doGet(ctx, c.http, rawURL)
	if err != nil {
		return nil, classifyTransportError("download_nzb", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, classifyStatusError("download_nzb", rawURL, resp)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, WrapRetryable("download_nzb", fmt.Errorf("read body: %w", err))
	}
	// Refusals arrive as 200 with an error document. Passed on as an NZB, one
	// would look like a corrupt release and get it blocklisted for good.
	if err := apiError("download_nzb", data); err != nil {
		return nil, err
	}
	return data, nil
}

// query runs a search unless the indexer is backing off, and paces the next
// one by how this one went.
func (c *Client) query(ctx context.Context, params url.Values) ([]Release, error) {
	if until := c.gate.Until(); !until.IsZero() {
		return nil, WrapRetryable("query", fmt.Errorf("%w until %s", ErrPaused, until.Format("15:04")))
	}
	releases, err := c.search(ctx, params)
	switch {
	case err == nil:
		c.gate.Succeed()
	case errors.Is(err, context.Canceled), errors.Is(err, errBadRequest):
		// Our doing: says nothing about the indexer.
	default:
		limited := errors.Is(err, ErrRateLimited)
		policy := failureBackoff
		if limited {
			policy = limitBackoff
		}
		var ne *Error
		var asked time.Duration
		if errors.As(err, &ne) {
			asked = ne.RetryAfter
		}
		c.limited.Store(limited)
		c.gate.Fail(policy, asked)
	}
	return releases, err
}

// search builds the API URL, performs the request, and parses the response.
func (c *Client) search(ctx context.Context, params url.Values) ([]Release, error) {
	params.Set("apikey", c.APIKey)

	reqURL := c.URL + "/api?" + params.Encode()

	resp, err := c.doGet(ctx, c.http, reqURL)
	if err != nil {
		return nil, classifyTransportError("query", reqURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, classifyStatusError("query", reqURL, resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, WrapRetryable("query", fmt.Errorf("read response: %w", err))
	}

	releases, parseErr := parseRSS(body)
	if parseErr != nil {
		return nil, WrapPermanent("query", parseErr)
	}
	return releases, nil
}

func (c *Client) doGet(ctx context.Context, client *http.Client, reqURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, WrapInvalid("build_request", fmt.Errorf("invalid URL %q: %w", SanitizeURL(reqURL), err))
	}
	for k, v := range c.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func classifyTransportError(op, reqURL string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return WrapRetryable(op, fmt.Errorf("%s: %w", SanitizeURL(reqURL), err))
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return WrapRetryable(op, fmt.Errorf("%s: %w", SanitizeURL(reqURL), err))
	}
	return WrapRetryable(op, fmt.Errorf("%s: %w", SanitizeURL(reqURL), err))
}

// errBadRequest marks a refusal of one particular request, not of us.
var errBadRequest = errors.New("bad request")

func classifyStatusError(op, reqURL string, resp *http.Response) error {
	status := resp.StatusCode
	err := fmt.Errorf("%s: status %d", SanitizeURL(reqURL), status)
	switch {
	case status == http.StatusTooManyRequests:
		return &Error{Kind: Retryable, Op: op, Err: fmt.Errorf("%w: %w", ErrRateLimited, err), RetryAfter: retryAfter(resp)}
	case status == http.StatusRequestTimeout, status >= 500:
		return &Error{Kind: Retryable, Op: op, Err: err, RetryAfter: retryAfter(resp)}
	case status == http.StatusBadRequest:
		return WrapInvalid(op, fmt.Errorf("%w: %w", errBadRequest, err))
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return WrapInvalid(op, err)
	default:
		return WrapPermanent(op, err)
	}
}

// retryAfter reads the Retry-After header, given in seconds or as a date.
func retryAfter(resp *http.Response) time.Duration {
	v := resp.Header.Get("Retry-After")
	var d time.Duration
	if secs, err := strconv.Atoi(v); err == nil {
		d = time.Duration(min(secs, int(maxRetryAfter/time.Second))) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = time.Until(t)
	}
	return max(0, min(d, maxRetryAfter))
}

// apiError returns the error a Newznab error document describes, or nil if body
// is something else.
func apiError(op string, body []byte) error {
	var doc nzbError
	if decodeXML(body, &doc) != nil || doc.Code == 0 {
		return nil
	}
	err := fmt.Errorf("newznab: api error %d: %s", doc.Code, doc.Description)
	switch {
	// 500 and 501 are the documented request and download limits, but omgwtf
	// reports its daily limit as 102, so the wording counts too.
	case doc.Code == 500, doc.Code == 501, strings.Contains(strings.ToLower(doc.Description), "limit reached"):
		return WrapRetryable(op, fmt.Errorf("%w: %w", ErrRateLimited, err))
	case doc.Code < 200:
		return WrapInvalid(op, err) // credentials
	case doc.Code < 400:
		return WrapPermanent(op, fmt.Errorf("%w: %w", errBadRequest, err))
	default:
		return WrapPermanent(op, err)
	}
}

// --- XML structures for Newznab RSS 2.0 responses ---

type rssResponse struct {
	XMLName xml.Name   `xml:"rss"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Items []rssItem `xml:"item"`
}

type rssItem struct {
	Title     string       `xml:"title"`
	GUID      string       `xml:"guid"`
	Link      string       `xml:"link"`
	PubDate   string       `xml:"pubDate"`
	Enclosure rssEnclosure `xml:"enclosure"`
	Attrs     []nzbAttr    `xml:"http://www.newznab.com/DTD/2010/feeds/attributes/ attr"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type nzbAttr struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

// nzbError represents a Newznab API error response like <error code="101" description="..."/>.
type nzbError struct {
	XMLName     xml.Name `xml:"error"`
	Code        int      `xml:"code,attr"`
	Description string   `xml:"description,attr"`
}

// parseRSS parses a Newznab RSS XML response into a slice of Release.
func parseRSS(data []byte) ([]Release, error) {
	// Check for error response first.
	if err := apiError("query", data); err != nil {
		return nil, err
	}

	var rss rssResponse
	if err := decodeXML(data, &rss); err != nil {
		return nil, fmt.Errorf("newznab: parse xml: %w", err)
	}

	releases := make([]Release, 0, len(rss.Channel.Items))
	for _, item := range rss.Channel.Items {
		r := Release{
			Title:   item.Title,
			GUID:    item.GUID,
			Link:    item.Enclosure.URL,
			Size:    item.Enclosure.Length,
			PubDate: item.PubDate,
		}

		// If enclosure URL is empty, fall back to the item link.
		if r.Link == "" {
			r.Link = item.Link
		}

		// Extract newznab:attr values.
		for _, attr := range item.Attrs {
			switch attr.Name {
			case "size":
				if v, err := strconv.ParseInt(attr.Value, 10, 64); err == nil {
					r.Size = v
				}
			case "tvdbid":
				if v, err := strconv.Atoi(attr.Value); err == nil {
					r.TVDBID = v
				}
			case "imdb":
				r.IMDBID = attr.Value
			case "season":
				r.Season = attr.Value
			case "episode":
				r.Episode = attr.Value
			case "category":
				if v, err := strconv.Atoi(attr.Value); err == nil {
					r.Category = v
				}
			}
		}

		releases = append(releases, r)
	}

	return releases, nil
}

// decodeXML unmarshals XML data with support for iso-8859-1 charset.
func decodeXML(data []byte, v interface{}) error {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "iso-8859-1", "latin1":
			return charmap.ISO8859_1.NewDecoder().Reader(input), nil
		default:
			return nil, fmt.Errorf("unsupported charset: %s", charset)
		}
	}
	return dec.Decode(v)
}
