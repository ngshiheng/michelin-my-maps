package scraper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ngshiheng/michelin-my-maps/v4/internal/client"
)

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
