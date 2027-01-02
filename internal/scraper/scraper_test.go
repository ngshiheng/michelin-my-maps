package scraper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ngshiheng/michelin-my-maps/v4/internal/client"
	"github.com/ngshiheng/michelin-my-maps/v4/internal/storage"
)

func TestRunAllValidatesCompletenessFromCacheWithFreshDatabases(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/en/restaurants/the-plate-michelin":
			io.WriteString(w, `<h1>Selected Restaurants :
				1-3 of 3 Restaurants</h1>
				<div class="card__menu selection-card"><a href="/en/city/restaurant/one">One</a></div>
				<div class="card__menu selection-card"><a href="/en/city/restaurant/two">Two</a></div>
				<div class="card__menu selection-card"><a href="/en/city/restaurant/gone">Gone</a></div>`)
		case "/en/city/restaurant/one", "/en/city/restaurant/two":
			io.WriteString(w, `<h1 class="data-sheet__title">Restaurant</h1>
				<div class="data-sheet__block--text">Address</div>
				<div class="data-sheet__block--text">$$ · French</div>
				<div id="map" data-center-lat="48.85" data-center-lng="2.35"></div>
				<script type="application/ld+json">
				{"@type":"Restaurant","starRating":"One Star: High quality cooking","review":{"datePublished":"2025-07-24T07:04"}}
				</script>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	dir := t.TempDir()
	seedURLs := []string{server.URL + "/en/restaurants/the-plate-michelin"}
	previousLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	for _, run := range []string{"first", "cached"} {
		t.Run(run, func(t *testing.T) {
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			s := newRetryTestScraper(t, filepath.Join(dir, run+"-colly.db"))
			repo, err := storage.NewSQLiteRepository(filepath.Join(dir, run+"-michelin.db"))
			if err != nil {
				t.Fatal(err)
			}
			s.repository = repo
			if err := s.runAll(ctx, seedURLs); err != nil {
				t.Fatal(err)
			}

			restaurants, err := repo.ListRestaurants(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(restaurants) != 2 {
				t.Fatalf("saved %d restaurants, want 2:\n%s", len(restaurants), logs.String())
			}
			if got := requests.Load(); got != 4 {
				t.Errorf("total HTTP requests = %d, want 4 across both runs", got)
			}
			for _, line := range strings.Split(logs.String(), "\n") {
				if !strings.Contains(line, `msg="completed scraping"`) {
					continue
				}
				for _, field := range []string{
					"scraped=2", "not_found=1", "errors=0", "skipped_no_price=0",
					"expected=3", "missing=0", "validation=complete",
				} {
					if !strings.Contains(line, " "+field) {
						t.Errorf("summary missing %q: %s", field, line)
					}
				}
				return
			}
			t.Fatalf("no completion summary:\n%s", logs.String())
		})
	}
}

func TestListingEnqueuesRestaurantDetailLink(t *testing.T) {
	const detailPath = "/en/grand-est/reims/restaurant/assiette-champenoise"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `
			<div class="card__menu selection-card">
				<a class="link" href="/en/restaurants?id=assiette-champenoise">Book</a>
				<a class="image-wrapper pl-image" href="`+detailPath+`">Assiette Champenoise</a>
				<div class="card__menu-footer--score pl-text">Reims, France</div>
			</div>
			<div class="card__menu selection-card">
				<a class="link" href="/en/restaurants?id=another-restaurant">Book</a>
			</div>`)
	}))
	defer server.Close()

	cl, err := client.New(&client.Config{
		StoragePath: filepath.Join(t.TempDir(), "colly.db"),
		ThreadCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Storage.Close()
	defer cl.Database.Close()

	s := &Scraper{client: cl}
	s.setupHandlers(context.Background(), cl.Collector)
	if err := cl.Collector.Visit(server.URL + "/en/restaurants"); err != nil {
		t.Fatal(err)
	}

	size, err := cl.Queue.Size()
	if err != nil {
		t.Fatal(err)
	}
	if size != 1 {
		t.Fatalf("queued %d requests, want 1", size)
	}
	data, err := cl.Storage.GetRequest()
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		URL string
		Ctx map[string]string
	}
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	if want := server.URL + detailPath; request.URL != want {
		t.Errorf("queued URL = %q, want %q", request.URL, want)
	}
	if got := request.Ctx["location"]; got != "Reims, France" {
		t.Errorf("queued location = %q, want Reims, France", got)
	}
}

func TestRunAllResumesAfterSessionExpiry(t *testing.T) {
	ctx := context.Background()
	if path := os.Getenv("MICHELIN_TEST_RETRY_STORAGE"); path != "" {
		s := newRetryTestScraper(t, path)
		if err := s.RunAll(ctx); err != nil {
			t.Fatal(err)
		}
		t.Fatal("expected the first scrape to exit with an expired session")
	}

	for _, phase := range []string{"detail", "listing"} {
		t.Run(phase, func(t *testing.T) {
			const retryPath = "/retry"
			const completedPath = "/completed"
			const pendingPath = "/pending"
			var expired atomic.Bool
			expired.Store(true)
			requests := make(chan string, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.URL.Path
				w.Header().Set("Content-Type", "text/html")
				if r.URL.Path == retryPath && expired.Load() {
					w.WriteHeader(http.StatusAccepted)
				}
				io.WriteString(w, "<html></html>")
			}))
			defer server.Close()

			path := filepath.Join(t.TempDir(), "colly.db")
			before := newRetryTestScraper(t, path)
			if err := before.client.Collector.Visit(server.URL + completedPath); err != nil {
				t.Fatal(err)
			}
			if err := before.client.ClearCache(server.URL + completedPath); err != nil {
				t.Fatal(err)
			}
			retryURL := server.URL + retryPath
			if phase == "listing" {
				if _, err := before.listingQueueURLs(); err != nil {
					t.Fatal(err)
				}
				if _, err := before.client.Database.Exec("INSERT INTO listing_queue (url) VALUES (?)", retryURL); err != nil {
					t.Fatal(err)
				}
			} else if err := before.client.EnqueueURLWithContext(retryURL, "Palma, Spain"); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(os.Args[0], "-test.run=^TestRunAllResumesAfterSessionExpiry$")
			cmd.Env = append(os.Environ(), "MICHELIN_TEST_RETRY_STORAGE="+path)
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
				t.Fatalf("first scrape: expected exit code 2, got %v\n%s", err, output)
			}

			expired.Store(false)
			after := newRetryTestScraper(t, path)
			for _, requestPath := range []string{completedPath, pendingPath} {
				if err := after.client.EnqueueURLWithContext(server.URL+requestPath, ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := after.RunAll(ctx); err != nil {
				t.Fatal(err)
			}

			var got []string
			for len(requests) > 0 {
				got = append(got, <-requests)
			}
			want := []string{completedPath, retryPath, retryPath, pendingPath}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("HTTP requests = %v, want %v", got, want)
			}
		})
	}
}

func newRetryTestScraper(t *testing.T, path string) *Scraper {
	t.Helper()
	cfg := &client.Config{
		StoragePath: path,
		CachePath:   filepath.Join(filepath.Dir(path), "cache"),
		ThreadCount: 1,
	}
	cl, err := client.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cl.Database.Close()
		cl.Storage.Close()
	})
	return &Scraper{client: cl, config: cfg}
}
