package scraper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gocolly/colly/v2"
	"github.com/ngshiheng/michelin-my-maps/v4/internal/client"
	"github.com/ngshiheng/michelin-my-maps/v4/internal/handlers"
	"github.com/ngshiheng/michelin-my-maps/v4/internal/storage"
	"github.com/ngshiheng/michelin-my-maps/v4/internal/utils"
	"github.com/velebak/colly-sqlite3-storage/colly/sqlite3"
)

const (
	xPathRestaurantCard         = "//div[contains(@class, 'card__menu selection-card')]"
	xPathRestaurantCardLink     = ".//a[contains(@href, '/restaurant/')]"
	xPathRestaurantCardLocation = "//div[@class='card__menu-footer--score pl-text']"
	xPathPaginationArrow        = "//li[@class='arrow']/a[@class='btn btn-outline-secondary btn-sm']"
	xPathDetailRoot             = "html"
)

const (
	requestTypeDetail  = "restaurant detail"
	requestTypeListing = "restaurant listing page"
	retryContextKey    = "retry"
)

var michelinGuideURLs = []string{
	"https://guide.michelin.com/en/restaurants/3-stars-michelin",
	"https://guide.michelin.com/en/restaurants/2-stars-michelin",
	"https://guide.michelin.com/en/restaurants/1-star-michelin",
	"https://guide.michelin.com/en/restaurants/bib-gourmand",
	"https://guide.michelin.com/en/restaurants/the-plate-michelin",
}

func defaultConfig() *client.Config {
	return &client.Config{
		AllowedDomains: []string{"guide.michelin.com"},
		CachePath:      client.DefaultCacheScrape,
		DatabasePath:   client.DefaultDataPath,
		StoragePath:    client.DefaultStoragePath,
		Delay:          2 * time.Second,
		MaxRetry:       3,
		RandomDelay:    3 * time.Second, // 2–5 s jitter
		ThreadCount:    10,
	}
}

// Scraper orchestrates the scraping process
type Scraper struct {
	client     *client.Colly
	config     *client.Config
	repository storage.RestaurantRepository
}

// New returns a new Scraper with default settings
func New(ignoreCache bool) (*Scraper, error) {
	cfg := defaultConfig()

	repo, err := storage.NewSQLiteRepository(cfg.DatabasePath)
	if err != nil {
		return nil, fmt.Errorf("failed to create repository: %w", err)
	}

	clientCfg := &client.Config{
		AllowedDomains: cfg.AllowedDomains,
		CachePath:      cfg.CachePath,
		Delay:          cfg.Delay,
		MaxRetry:       cfg.MaxRetry,
		RandomDelay:    cfg.RandomDelay,
		StoragePath:    cfg.StoragePath,
		ThreadCount:    cfg.ThreadCount,
	}
	if ignoreCache {
		slog.Debug("running with no cache")
		clientCfg.CachePath = ""
	}

	cl, err := client.New(clientCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}

	s := &Scraper{
		client:     cl,
		config:     cfg,
		repository: repo,
	}
	return s, nil
}

// InitCookies persists Michelin Guide session cookies to the cookie storage.
// Existing cookie rows are cleared first since the sqlite3 backend uses plain
// INSERT (not upsert). Queue and visited tables are preserved.
func (s *Scraper) InitCookies(cookies []*http.Cookie) error {
	url := &url.URL{Host: "guide.michelin.com"}

	store := &sqlite3.Storage{Filename: s.config.StoragePath}
	defer store.Close()

	if err := store.Init(); err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}

	if err := s.client.ClearCookies(url.Host); err != nil {
		return fmt.Errorf("failed to clear cookies: %w", err)
	}

	lines := make([]string, len(cookies))

	for i, c := range cookies {
		lines[i] = c.String()
	}

	store.SetCookies(url, strings.Join(lines, "\n"))
	return nil
}

// RunAll crawls Michelin Guide restaurant information from the configured URLs.
func (s *Scraper) RunAll(ctx context.Context) error {
	return s.runAll(ctx, michelinGuideURLs)
}

func (s *Scraper) runAll(ctx context.Context, seedURLs []string) error {
	collector := s.client.Collector
	detailCollector := s.client.Collector.Clone()
	summary := scrapeSummary{expectedBySeed: make(map[string]int, len(seedURLs))}

	s.setupHandlers(ctx, collector)
	s.setupDetailHandlers(ctx, detailCollector, &summary)

	listingURLs, err := s.listingQueueURLs()
	if err != nil {
		return fmt.Errorf("failed to load listing queue urls: %w", err)
	}

	detailQueueSize, err := s.client.Queue.Size()
	if err != nil {
		return fmt.Errorf("failed to check detail queue: %w", err)
	}
	resuming := len(listingURLs) > 0 || detailQueueSize > 0
	if len(listingURLs) > 0 {
		slog.Info("non-empty listing queue detected, resuming listing scrape", "listing_queue_size", len(listingURLs))
		for _, listingURL := range listingURLs {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Retry bypasses the visited check for this URL while pagination stays deduped.
			if err := retryURL(collector, listingURL); err != nil {
				slog.Error("failed to resume listing url", "url", listingURL, "error", err)
			}
		}
	} else if !resuming {
		if err := s.client.ClearVisited(); err != nil {
			return fmt.Errorf("failed to clear visited table: %w", err)
		}

		summary.trackSeedTotals(collector, seedURLs)
		for _, url := range seedURLs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := collector.Visit(url); err != nil {
				slog.Error("failed to visit seed url", "url", url, "error", err)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	pendingListingURLs, err := s.listingQueueURLs()
	if err != nil {
		return fmt.Errorf("failed to load listing queue urls after phase 1: %w", err)
	}
	if len(pendingListingURLs) > 0 {
		return fmt.Errorf("listing phase incomplete: %d listing urls still pending", len(pendingListingURLs))
	}

	slog.Info("starting detail scrape, draining queue")
	if err := s.drainDetailQueue(ctx, detailCollector); err != nil {
		return err
	}

	summary.log(ctx, resuming, len(seedURLs))
	return nil
}

// Run scrapes a single restaurant URL for its details.
func (s *Scraper) Run(ctx context.Context, url string) error {
	slog.Debug("running scrape for restaurant", "url", url)

	detailCollector := s.client.GetDetailCollector()
	s.setupDetailHandlers(ctx, detailCollector, &scrapeSummary{})

	err := detailCollector.Visit(url)
	if err != nil {
		slog.Error("failed to visit restaurant URL", "error", err, "url", url)
		return err
	}

	slog.Debug("completed scraping for one restaurant", "url", url)
	return nil
}

func (s *Scraper) setupHandlers(ctx context.Context, collector *colly.Collector) {
	collector.OnError(s.createErrorHandler(ctx, nil))

	collector.OnRequest(func(r *colly.Request) {
		_, cacheHit := s.client.IsCached(r.URL.String())
		attempt, aborted := client.PrepareRequest(ctx, r, cacheHit)
		if aborted {
			return
		}

		r.Ctx.Put("request_url", r.URL.String())
		if _, err := s.client.Database.Exec(`
			CREATE TABLE IF NOT EXISTS listing_queue (
				url TEXT PRIMARY KEY
			)
		`); err != nil {
			slog.Warn("failed to initialize listing queue", "error", err, "url", r.URL)
			return
		}
		if _, err := s.client.Database.Exec("INSERT OR IGNORE INTO listing_queue(url) VALUES (?)", r.URL.String()); err != nil {
			slog.Warn("failed to enqueue listing url", "error", err, "url", r.URL)
		}

		slog.Info("requesting restaurant listing page", "attempt", attempt, "cache_hit", cacheHit, "url", r.URL)
	})

	collector.OnResponse(func(r *colly.Response) {
		if r.StatusCode == http.StatusAccepted {
			s.retryAccepted(r, requestTypeListing)
			return
		}

		if _, err := s.client.Database.Exec("DELETE FROM listing_queue WHERE url = ?", r.Ctx.Get("request_url")); err != nil {
			slog.Warn("failed to dequeue listing url", "error", err, "url", r.Request.URL)
		}

		slog.Debug("fetched listing page, enqueuing restaurant details", "cache_hit", r.Ctx.GetAny("cache_hit"), "url", r.Request.URL, "status_code", r.StatusCode)
	})

	collector.OnXML(xPathRestaurantCard, func(e *colly.XMLElement) {
		if ctx.Err() != nil {
			return
		}

		href := e.ChildAttr(xPathRestaurantCardLink, "href")
		if href == "" {
			return
		}
		url := e.Request.AbsoluteURL(href)
		location := e.ChildText(xPathRestaurantCardLocation)

		// Preserve location context for phase 2 processing.
		if err := s.client.EnqueueURLWithContext(url, location); err != nil {
			slog.Warn("failed to enqueue detail url", "error", err, "url", url)
		}
	})

	collector.OnXML(xPathPaginationArrow, func(e *colly.XMLElement) {
		if ctx.Err() != nil {
			return
		}

		// XPath matches both prev and next; visited dedup prevents backtracking loops.
		nextURL := e.Request.AbsoluteURL(e.Attr("href"))
		slog.Debug("visiting next page", "url", nextURL)
		e.Request.Visit(nextURL)
	})
}

func (s *Scraper) retryAccepted(r *colly.Response, requestType string) {
	fields := map[string]any{
		"request_type": requestType,
		"status_code":  r.StatusCode,
		"url":          r.Request.URL,
	}

	requestURL := r.Ctx.Get("request_url")
	if err := s.client.ClearCache(requestURL); err != nil {
		slog.Error("failed to clear accepted response from cache", append(utils.FieldsToArgs(fields), "error", err)...)
		os.Exit(1)
	}
	if requestType == requestTypeDetail {
		if err := s.enqueueDetailRetry(r.Request); err != nil {
			slog.Error("failed to enqueue accepted detail request for retry", append(utils.FieldsToArgs(fields), "error", err)...)
			os.Exit(1)
		}
		slog.Info("re-enqueued accepted request for retry", utils.FieldsToArgs(fields)...)
	}

	slog.Error("session expired", utils.FieldsToArgs(fields)...)
	os.Exit(2)
}

func (s *Scraper) enqueueDetailRetry(r *colly.Request) error {
	requestContext := colly.NewContext()
	requestContext.Put("location", r.Ctx.Get("location"))
	requestContext.Put(retryContextKey, "true")
	req := &colly.Request{URL: r.URL, Method: "GET", Ctx: requestContext}
	data, err := req.Marshal()
	if err != nil {
		return err
	}
	return s.client.Storage.AddRequest(data)
}

func (s *Scraper) drainDetailQueue(ctx context.Context, detailCollector *colly.Collector) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		size, err := s.client.Queue.Size()
		if err != nil {
			return err
		}
		if size == 0 {
			return nil
		}

		data, err := s.client.Storage.GetRequest()
		if err != nil {
			return err
		}

		req, err := detailCollector.UnmarshalRequest(data)
		if err != nil {
			slog.Warn("failed to unmarshal queued detail request", "error", err)
			continue
		}

		if req.Ctx.Get(retryContextKey) == "true" {
			if err := req.Retry(); err != nil {
				slog.Warn("failed to retry detail request", "url", req.URL, "error", err)
			}
			continue
		}

		if err := req.Do(); err != nil {
			var alreadyVisited *colly.AlreadyVisitedError
			if !errors.As(err, &alreadyVisited) {
				slog.Debug("detail request failed", "url", req.URL, "error", err)
			}
		}
	}
}

func retryURL(collector *colly.Collector, rawURL string) error {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	data, err := (&colly.Request{URL: parsedURL, Method: "GET"}).Marshal()
	if err != nil {
		return err
	}
	req, err := collector.UnmarshalRequest(data)
	if err != nil {
		return err
	}
	return req.Retry()
}

func (s *Scraper) setupDetailHandlers(ctx context.Context, detailCollector *colly.Collector, summary *scrapeSummary) {
	detailCollector.OnError(s.createErrorHandler(ctx, summary))

	detailCollector.OnRequest(func(r *colly.Request) {
		_, cacheHit := s.client.IsCached(r.URL.String())
		attempt, aborted := client.PrepareRequest(ctx, r, cacheHit)
		if aborted {
			return
		}

		r.Ctx.Put("request_url", r.URL.String())
		slog.Info("requesting restaurant details", "attempt", attempt, "cache_hit", cacheHit, "url", r.URL)
	})

	detailCollector.OnResponse(func(r *colly.Response) {
		if r.StatusCode == http.StatusAccepted {
			s.retryAccepted(r, requestTypeDetail)
		}
	})

	detailCollector.OnXML(xPathDetailRoot, func(e *colly.XMLElement) {
		if ctx.Err() != nil {
			return
		}

		if e.Response.StatusCode == http.StatusAccepted {
			// 202 retries are handled in OnResponse; ignore this response body.
			return
		}

		saved, err := handlers.Handle(ctx, e, s.repository)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				slog.Debug("restaurant extraction canceled", "error", err, "url", e.Request.URL)
				return
			}
			summary.failed++
			slog.Error("failed to handle restaurant extraction", "error", err, "url", e.Request.URL)
			return
		}
		if saved {
			summary.scraped++
		} else {
			summary.skippedNoPrice++
		}
	})
}

func (s *Scraper) listingQueueURLs() ([]string, error) {
	if s.client.Database == nil {
		return nil, nil
	}
	if _, err := s.client.Database.Exec(`
		CREATE TABLE IF NOT EXISTS listing_queue (
			url TEXT PRIMARY KEY
		)
	`); err != nil {
		return nil, err
	}
	rows, err := s.client.Database.Query("SELECT url FROM listing_queue")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	urls := make([]string, 0)
	for rows.Next() {
		var rawURL string
		if err := rows.Scan(&rawURL); err != nil {
			return nil, err
		}
		urls = append(urls, rawURL)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return urls, nil
}

func (s *Scraper) createErrorHandler(ctx context.Context, summary *scrapeSummary) func(*colly.Response, error) {
	return func(r *colly.Response, err error) {
		attempt := 1
		if v := r.Ctx.GetAny("attempt"); v != nil {
			if a, ok := v.(int); ok {
				attempt = a
			}
		}

		cookies := s.client.GetCookies(r.Request.URL.String())
		fields := map[string]any{
			"attempt":      attempt,
			"cookie_count": len(cookies),
			"status_code":  r.StatusCode,
			"url":          r.Request.URL,
		}

		if strings.Contains(err.Error(), "already visited") {
			slog.Debug("already visited, skip retry", append(utils.FieldsToArgs(fields), "error", err)...)
			return
		}

		// status 0 means no HTTP response was received (transport-level failure).
		// context.Canceled means the program is shutting down — retrying is pointless
		// and delays shutdown by burning through all MaxRetry attempts.
		if errors.Is(err, context.Canceled) {
			slog.Debug("context canceled, skip retry", append(utils.FieldsToArgs(fields), "error", err)...)
			return
		}

		switch r.StatusCode {
		case http.StatusTooManyRequests:
			if summary != nil {
				summary.failed++
			}
			slog.Warn("request rate limited, skip retry", append(utils.FieldsToArgs(fields), "error", err)...)
			return
		case http.StatusNotFound:
			if summary != nil {
				summary.notFound++
				slog.Warn("restaurant detail not found", utils.FieldsToArgs(fields)...)
				return
			}
			slog.Debug("request not found, skip retry", append(utils.FieldsToArgs(fields), "error", err)...)
			return
		}

		shouldRetry := attempt < s.config.MaxRetry
		if shouldRetry {
			if ctx.Err() != nil {
				slog.Debug("context canceled, skip retry", utils.FieldsToArgs(fields)...)
				return
			}

			if err := s.client.ClearCache(r.Request.URL.String()); err != nil {
				slog.Error("failed to clear cache", append(utils.FieldsToArgs(fields), "error", err, "request_headers", utils.FlattenHeaders(r.Request.Headers))...)
			}

			backoff := time.Duration(attempt) * s.config.Delay
			slog.Debug("failed request, retrying", append(utils.FieldsToArgs(fields), "backoff", backoff)...)
			select {
			case <-ctx.Done():
				slog.Debug("context canceled during backoff, skip retry", utils.FieldsToArgs(fields)...)
				return
			case <-time.After(backoff):
			}

			if ctx.Err() != nil {
				slog.Debug("context canceled before retry, skip retry", utils.FieldsToArgs(fields)...)
				return
			}

			r.Ctx.Put("attempt", attempt+1)
			r.Request.Retry()
		} else {
			if summary != nil {
				summary.failed++
			}
			slog.Error("failed request, max retries reached", append(utils.FieldsToArgs(fields), "error", err, "request_headers", utils.FlattenHeaders(r.Request.Headers))...)
		}
	}
}
