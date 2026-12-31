package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// The GitHub API allows 60 requests an hour without signing in, shared by
// everyone behind the same address (a school, an office, a mobile carrier).
// When it refuses, the newest release can still be found from the web page
// redirect, and its files from their well-known names.

// DefaultReleases is the web page that redirects to the newest release.
const DefaultReleases = "https://github.com/ggml-org/llama.cpp/releases"

// LatestRelease finds the newest release without the API and builds the
// asset list from the file names llama.cpp publishes. Only files that exist
// are returned; their sizes come from the server.
func LatestRelease(ctx context.Context, client *http.Client, releases, goos, goarch, backend string) (Release, error) {
	if releases == "" {
		releases = DefaultReleases
	}
	rel, err := LatestNamed(ctx, client, releases, func(tag string) []string { return guessAssets(tag, goos, goarch, backend) })
	if errors.Is(err, errNoAssets) {
		err = fmt.Errorf("llama.cpp %s has no build for %s/%s (%s)", rel.Tag, goos, goarch, backend)
	}
	return rel, err
}

var errNoAssets = errors.New("github: the newest release has no file for this computer")

// LatestNamed finds the newest release from the web page redirect and keeps
// the files of names(tag) that exist.
func LatestNamed(ctx context.Context, client *http.Client, releases string, names func(tag string) []string) (Release, error) {
	tag, err := LatestTag(ctx, client, releases)
	if err != nil {
		return Release{}, err
	}
	rel := Release{Tag: tag, Published: time.Now()}
	for _, name := range names(tag) {
		u := releases + "/download/" + tag + "/" + name
		size, err := headSize(ctx, client, u)
		if err != nil {
			continue
		}
		rel.Assets = append(rel.Assets, Asset{Name: name, URL: u, Size: size})
	}
	if len(rel.Assets) == 0 {
		return rel, errNoAssets
	}
	return rel, nil
}

// LatestTag reads the newest release's tag from the web page redirect.
func LatestTag(ctx context.Context, client *http.Client, releases string) (string, error) {
	noFollow := *client
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, "HEAD", releases+"/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "ivme")
	resp, err := noFollow.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	i := strings.LastIndex(loc, "/tag/")
	if i < 0 {
		return "", fmt.Errorf("github: no latest release (%s)", resp.Status)
	}
	tag := loc[i+len("/tag/"):]
	if tag == "" || strings.ContainsAny(tag, "/?#") {
		return "", fmt.Errorf("github: unexpected release address %q", loc)
	}
	return tag, nil
}

// guessAssets lists the files Pick could want, in its order of preference.
func guessAssets(tag, goos, goarch, backend string) []string {
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[goarch]
	if arch == "" {
		arch = goarch
	}
	var names []string
	switch goos {
	case "windows":
		switch backend {
		case "cuda":
			for _, v := range []string{"12.4", "12.8", "12.6", "12.2"} {
				names = append(names, "llama-"+tag+"-bin-win-cuda-"+v+"-"+arch+".zip", "cudart-llama-bin-win-cuda-"+v+"-"+arch+".zip")
			}
		case "cpu":
			names = []string{"llama-" + tag + "-bin-win-cpu-" + arch + ".zip"}
		default:
			names = []string{"llama-" + tag + "-bin-win-vulkan-" + arch + ".zip", "llama-" + tag + "-bin-win-cpu-" + arch + ".zip"}
		}
	case "linux":
		if backend == "vulkan" {
			names = append(names, "llama-"+tag+"-bin-ubuntu-vulkan-"+arch+".tar.gz")
		}
		names = append(names, "llama-"+tag+"-bin-ubuntu-"+arch+".tar.gz")
	case "darwin":
		names = []string{"llama-" + tag + "-bin-macos-" + arch + ".tar.gz"}
	}
	return names
}

func headSize(ctx context.Context, client *http.Client, u string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "HEAD", u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "ivme")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("%s: %s", u, resp.Status)
	}
	if resp.ContentLength <= 0 {
		return 0, errors.New("size unknown")
	}
	return resp.ContentLength, nil
}
