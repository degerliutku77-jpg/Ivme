package engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// When the API is rate limited, the newest release is found from the
// /latest redirect and its files from their names.
func TestLatestReleaseWithoutAPI(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 1234)
	mux := http.NewServeMux()
	mux.HandleFunc("/rel/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/rel/tag/b4242", http.StatusFound)
	})
	mux.HandleFunc("/rel/download/b4242/llama-b4242-bin-win-cpu-x64.zip", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.zip", time.Time{}, bytes.NewReader(body))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rel, err := LatestRelease(context.Background(), srv.Client(), srv.URL+"/rel", "windows", "amd64", "vulkan")
	if err != nil {
		t.Fatal(err)
	}
	if rel.Tag != "b4242" || len(rel.Assets) != 1 || rel.Assets[0].Size != 1234 {
		t.Fatalf("release: %+v", rel)
	}
	// No Vulkan build on this fake: Pick falls back to the CPU one.
	_, assets, err := Pick([]Release{rel}, "windows", "amd64", "vulkan")
	if err != nil || assets[0].Name != "llama-b4242-bin-win-cpu-x64.zip" {
		t.Fatalf("pick: %v %+v", err, assets)
	}
	if _, err := LatestRelease(context.Background(), srv.Client(), srv.URL+"/rel", "linux", "amd64", "cpu"); err == nil {
		t.Fatal("expected an error when no file exists")
	}
}

func TestGuessedNamesMatchPick(t *testing.T) {
	for _, c := range [][3]string{
		{"windows", "amd64", "vulkan"}, {"windows", "amd64", "cuda"}, {"windows", "amd64", "cpu"}, {"windows", "arm64", "vulkan"},
		{"linux", "amd64", "vulkan"}, {"linux", "arm64", "cpu"}, {"darwin", "arm64", "metal"},
	} {
		rel := Release{Tag: "b1", Published: time.Now()}
		for _, n := range guessAssets("b1", c[0], c[1], c[2]) {
			rel.Assets = append(rel.Assets, Asset{Name: n, URL: "u/" + n, Size: 1})
		}
		if _, assets, err := Pick([]Release{rel}, c[0], c[1], c[2]); err != nil || len(assets) == 0 {
			t.Errorf("%v: %v", c, err)
		}
	}
}
