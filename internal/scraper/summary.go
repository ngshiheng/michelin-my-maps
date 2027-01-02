package scraper

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/gocolly/colly/v2"
)

var listingTotalPattern = regexp.MustCompile(`(?i)\bof\s+([0-9,]+)\s+restaurants$`)

// The listing and detail collectors run synchronously.
type scrapeSummary struct {
	expectedBySeed map[string]int
	scraped        int
	notFound       int
	failed         int
	skippedNoPrice int
}

func (s *scrapeSummary) trackSeedTotals(collector *colly.Collector, seedURLs []string) {
	collector.OnXML("//h1", func(e *colly.XMLElement) {
		url := e.Request.URL.String()
		if !slices.Contains(seedURLs, url) {
			return
		}
		match := listingTotalPattern.FindStringSubmatch(strings.Join(strings.Fields(e.Text), " "))
		if match != nil {
			if total, err := strconv.Atoi(strings.ReplaceAll(match[1], ",", "")); err == nil {
				s.expectedBySeed[url] = total
			}
		}
	})
}

func (s *scrapeSummary) log(ctx context.Context, resuming bool, seedCount int) {
	fields := []slog.Attr{
		slog.Int("scraped", s.scraped),
		slog.Int("not_found", s.notFound),
		slog.Int("errors", s.failed),
		slog.Int("skipped_no_price", s.skippedNoPrice),
	}
	if resuming {
		slog.LogAttrs(ctx, slog.LevelInfo, "completed scraping", append(fields,
			slog.String("validation", "unavailable"),
			slog.String("reason", "resumed scrape; counts cover this invocation only"),
		)...)
		return
	}
	if len(s.expectedBySeed) != seedCount {
		slog.LogAttrs(ctx, slog.LevelWarn, "completed scraping", append(fields,
			slog.String("validation", "unavailable"),
			slog.Int("seed_totals_found", len(s.expectedBySeed)),
			slog.Int("seed_totals_needed", seedCount),
		)...)
		return
	}

	expected := 0
	for _, total := range s.expectedBySeed {
		expected += total
	}
	gap := expected - s.scraped - s.notFound - s.failed - s.skippedNoPrice
	level, validation := slog.LevelInfo, "complete"
	if gap != 0 || s.failed > 0 || s.skippedNoPrice > 0 {
		level, validation = slog.LevelWarn, "incomplete"
	}
	fields = append(fields,
		slog.Int("expected", expected),
		slog.Int("missing", max(0, gap)),
		slog.String("validation", validation),
	)
	if gap < 0 {
		fields = append(fields, slog.Int("extra", -gap))
	}
	slog.LogAttrs(ctx, level, "completed scraping", fields...)
}
